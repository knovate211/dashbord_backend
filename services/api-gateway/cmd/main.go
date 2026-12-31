package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	gqlhandler "github.com/graphql-go/handler"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	pkgauth "github.com/knovate211/pkg/auth"
	pkgconfig "github.com/knovate211/pkg/config"
	pkgdb "github.com/knovate211/pkg/database"
	pkglog "github.com/knovate211/pkg/logger"
	assessmentv1 "github.com/knovate211/proto/assessment/v1"
	"github.com/knovate211/proto/codec"
	executionv1 "github.com/knovate211/proto/execution/v1"
	problemv1 "github.com/knovate211/proto/problem/v1"
	progressv1 "github.com/knovate211/proto/progress/v1"
	submissionv1 "github.com/knovate211/proto/submission/v1"
	userv1 "github.com/knovate211/proto/user/v1"

	"github.com/knovate211/api-gateway/graph/generated"
	"github.com/knovate211/api-gateway/graph/resolvers"
	"github.com/knovate211/api-gateway/middleware"
)

func main() {
	codec.Register()
	cfg := loadConfig()
	log := pkglog.New(cfg.logLevel)
	defer log.Sync() //nolint:errcheck
	if err := cfg.checkProduction(); err != nil {
		log.Fatal("refusing to start with an unsafe production config", zap.Error(err))
	}

	// ── Admin DB Pool (shared DATABASE_URL with user-service) ─────────────────
	var adminPool *pgxpool.Pool
	if cfg.databaseURL != "" {
		// About a dozen handlers share this pool. pgxpool's default cap is the
		// CPU count (4 on a small server), which queued requests under load and
		// skipped the startup ping. The cap stays well under the services' own
		// pools, since all of them share the database's connection limit.
		pool, err := pkgdb.NewPostgresPoolWithMax(context.Background(), cfg.databaseURL, int32(pkgconfig.EnvInt("GATEWAY_DB_MAX_CONNS", 10)))
		if err != nil {
			log.Warn("admin pool init failed — admin endpoints disabled", zap.Error(err))
		} else {
			adminPool = pool
			defer adminPool.Close()
			log.Info("admin DB pool connected")
		}
	}

	// ── User Service gRPC Connection ──────────────────────────────────────────
	dialOpts := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	userConn := mustDial(cfg.userServiceAddr, dialOpts, log)
	defer userConn.Close()
	userSvcClient := userv1.NewUserServiceClient(userConn)

	// ── Auth validator ────────────────────────────────────────────────────────
	var jwtValidator *pkgauth.Validator
	if cfg.jwtPublicKey != "" {
		v, err := pkgauth.NewRS256Validator(cfg.jwtPublicKey)
		if err != nil {
			log.Fatal("init RS256 validator", zap.Error(err))
		}
		jwtValidator = v
	} else {
		jwtValidator = pkgauth.NewHMACValidator(cfg.jwtSecret)
	}

	// ── gRPC connections ──────────────────────────────────────────────────────

	probConn := mustDial(cfg.problemServiceAddr, dialOpts, log)
	defer probConn.Close()

	subConn := mustDial(cfg.submissionServiceAddr, dialOpts, log)
	defer subConn.Close()

	execConn := mustDial(cfg.executionServiceAddr, dialOpts, log)
	defer execConn.Close()

	progConn := mustDial(cfg.progressServiceAddr, dialOpts, log)
	defer progConn.Close()

	assessConn := mustDial(cfg.assessmentServiceAddr, dialOpts, log)
	defer assessConn.Close()
	assessmentSvcClient := assessmentv1.NewAssessmentServiceClient(assessConn)

	// ── Build GraphQL schema ──────────────────────────────────────────────────
	clients := &generated.Clients{
		Problems: &resolvers.ProblemClients{
			ProblemSvc:    problemv1.NewProblemServiceClient(probConn),
			UserSvc:       userSvcClient,
			AssessmentSvc: assessmentSvcClient,
			Log:           log,
		},
		Submissions: &resolvers.SubmissionClients{
			SubmissionSvc: submissionv1.NewSubmissionServiceClient(subConn),
			ExecutionSvc:  executionv1.NewExecutionServiceClient(execConn),
			ProblemSvc:    problemv1.NewProblemServiceClient(probConn),
			Log:           log,
		},
		Progress: &resolvers.ProgressClients{
			ProgressSvc: progressv1.NewProgressServiceClient(progConn),
			Log:         log,
		},
		User: &resolvers.UserClients{
			UserSvc: userSvcClient,
			Log:     log,
			Pool:    adminPool,
		},
		Jobs: resolvers.NewJobClients(log),
		Assessments: &resolvers.AssessmentClients{
			AssessmentSvc: assessmentSvcClient,
			Log:           log,
		},
	}

	schema, err := generated.BuildSchema(clients)
	if err != nil {
		log.Fatal("build graphql schema", zap.Error(err))
	}

	// ── HTTP routes ───────────────────────────────────────────────────────────
	gqlHandler := gqlhandler.New(&gqlhandler.Config{
		Schema:     &schema,
		Pretty:     cfg.devMode,
		GraphiQL:   cfg.devMode, // enable playground in dev
		Playground: cfg.devMode,
	})

	mux := http.NewServeMux()

	// GraphQL endpoint
	mux.Handle("/api/graphql", gqlHandler)

	// REST Login endpoint
	mux.HandleFunc("/api/login", handleLogin(userSvcClient, cfg.jwtSecret, log))

	// REST Profile endpoints
	mux.HandleFunc("/api/profile", handleProfile(userSvcClient, log))

	// Sends new accounts their sign-in details; shared by the admin screens,
	// online enrolment and the recruiter team screen.
	accountMailer := resolvers.NewUserMailer(cfg.appBaseURL, cfg.adminBaseURL, log)

	// Admin panel endpoints — require role=admin in JWT
	if adminPool != nil {
		adminHandler := &resolvers.AdminHandler{
			Pool:   adminPool,
			Log:    log,
			Mailer: accountMailer,
			Exec:   executionv1.NewExecutionServiceClient(execConn),
			// Saving or deleting a problem drops problem-service's cached copies.
			Problems: problemv1.NewProblemServiceClient(probConn),
		}
		mux.Handle("/api/admin/", adminHandler)
		log.Info("admin REST endpoints registered at /api/admin/")

		// Enquiry capture. The POST side is public (see publicPaths below) —
		// visitors filling in a contact form have no account; the admin list
		// side lives under /api/admin/ and stays behind the role guard.
		inquiryHandler, err := resolvers.NewInquiryHandler(context.Background(), adminPool, log)
		if err != nil {
			log.Error("inquiry handler init failed — enquiry capture disabled", zap.Error(err))
		} else {
			mux.Handle("/api/inquiries", inquiryHandler)
			adminHandler.Inquiries = inquiryHandler
			log.Info("enquiry capture registered at /api/inquiries")
		}

		// Scholarship funnel. The apply/claim/config side is public (see
		// publicPaths below) — an applicant has no account yet, which is the
		// whole point of the flow. The application and programme screens live
		// under /api/admin/ and stay behind the role guard.
		//
		// Eligibility is not granted here: apply writes an assessment_invites
		// row, and assessment-service decides on that row alone whether a paper
		// may be started.
		scholarshipHandler, err := resolvers.NewScholarshipHandler(
			context.Background(), adminPool, log, cfg.jwtSecret, cfg.appBaseURL)
		if err != nil {
			log.Error("scholarship handler init failed — scholarship funnel disabled", zap.Error(err))
		} else {
			mux.Handle("/api/scholarship/", scholarshipHandler)
			adminHandler.Scholarships = scholarshipHandler
			// Retires links that lapsed without ever being used, so the admin
			// list distinguishes a candidate about to sit the test from one who
			// walked away weeks ago.
			scholarshipHandler.StartExpirySweeper(context.Background(),
				time.Duration(pkgconfig.EnvInt("SCHOLARSHIP_SWEEP_MIN", 15))*time.Minute)
			log.Info("scholarship funnel registered at /api/scholarship/",
				zap.String("app_base_url", cfg.appBaseURL))
		}

		// Hiring candidates: the hiring team adds candidates to a company test and
		// each one is emailed a personal link that signs them into it. Only
		// /api/hiring/claim is public (see publicPaths below); the rest checks
		// company membership itself.
		hiringHandler, err := resolvers.NewHiringHandler(
			context.Background(), adminPool, log, cfg.jwtSecret, cfg.appBaseURL)
		if err != nil {
			log.Error("hiring handler init failed — candidate invitations disabled", zap.Error(err))
		} else {
			mux.Handle("/api/hiring/", hiringHandler)
			log.Info("hiring candidates registered at /api/hiring/")
		}

		// Integrity: device sessions, code playback snapshots and the reviewer
		// report (similar code, shared wrong answers, AI signals). Every route
		// needs a session; candidates may only write to their own live attempt
		// and reviewers only read their own company's tests.
		integrityHandler, err := resolvers.NewIntegrityHandler(context.Background(), adminPool, assessmentSvcClient, log)
		if err != nil {
			log.Error("integrity handler init failed — integrity report disabled", zap.Error(err))
		} else {
			mux.Handle("/api/integrity/", integrityHandler)
			// Webcam photos and screen frames are deleted after this many days;
			// the consent screen tells candidates the same number.
			integrityHandler.StartCaptureSweeper(context.Background(),
				time.Duration(pkgconfig.EnvInt("PROCTOR_CAPTURE_RETENTION_DAYS", 30))*24*time.Hour)
			// The AI-code signal compares answers with Gemini's own solution.
			if aiRef := resolvers.NewAIMentorHandler(log); aiRef.Enabled() {
				integrityHandler.AI = aiRef.Complete
			}
			log.Info("integrity endpoints registered at /api/integrity/")
		}

		// Live classes and attendance. Every route needs a signed-in user; the
		// handler checks course enrolment itself, and the schedule screens sit
		// under /api/admin/ behind the role guard.
		attendanceHandler, err := resolvers.NewAttendanceHandler(context.Background(), adminPool, log)
		if err != nil {
			log.Error("attendance handler init failed — attendance disabled", zap.Error(err))
		} else {
			mux.Handle("/api/attendance/", attendanceHandler)
			adminHandler.Attendance = attendanceHandler
			log.Info("attendance registered at /api/attendance/")
		}

		// How far each learner has read through each course, so progress
		// follows them across devices instead of living in one browser.
		courseProgressHandler, err := resolvers.NewCourseProgressHandler(context.Background(), adminPool, log)
		if err != nil {
			log.Error("course progress handler init failed — course progress disabled", zap.Error(err))
		} else {
			mux.Handle("/api/course-progress", courseProgressHandler)
			mux.Handle("/api/course-progress/", courseProgressHandler)
			log.Info("course progress registered at /api/course-progress")
		}

		// Profile photo and resume, kept per user.
		userFilesHandler, err := resolvers.NewUserFilesHandler(context.Background(), adminPool, log)
		if err != nil {
			log.Error("user files handler init failed — uploads disabled", zap.Error(err))
		} else {
			mux.Handle("/api/files/", userFilesHandler)
			log.Info("user files registered at /api/files/")
		}

		// College view: a placement cell sees its own linked students, read
		// only; students link and unlink themselves. Attendance is computed by
		// the attendance handler, so it is shared rather than re-implemented.
		collegeHandler, err := resolvers.NewCollegeHandler(context.Background(), adminPool, log, attendanceHandler)
		if err != nil {
			log.Error("college handler init failed — college view disabled", zap.Error(err))
		} else {
			mux.Handle("/api/college/", collegeHandler)
			log.Info("college view registered at /api/college/")
		}

		// The course pages' AI mentor chat. The Gemini key stays on the server.
		aiMentorHandler := resolvers.NewAIMentorHandler(log)
		mux.Handle("/api/ai-mentor/", aiMentorHandler)
		if aiMentorHandler.Enabled() {
			log.Info("ai mentor registered at /api/ai-mentor/")
		} else {
			log.Warn("GEMINI_API_KEY not set — the AI mentor answers 503")
		}

		// The referral programme. Creating a link and opening one are public —
		// a referrer may have no account and their friend certainly does not.
		referralHandler, err := resolvers.NewReferralHandler(
			context.Background(), adminPool, log, cfg.siteBaseURL, resolvers.NewScholarshipMailer(log))
		if err != nil {
			log.Error("referral handler init failed — referrals disabled", zap.Error(err))
		} else {
			mux.Handle("/api/referral/", referralHandler)
			adminHandler.Referrals = referralHandler
			log.Info("referral programme registered at /api/referral/")
		}

		// Online course purchase through Cashfree. config/order/verify/webhook
		// are public (listed in publicPaths below) — the buyer may not have an
		// account yet; paying is what creates it. The order list lives under
		// /api/admin/ behind the role guard.
		enrollHandler, err := resolvers.NewEnrollHandler(context.Background(), adminPool, log, adminHandler.Mailer)
		if err != nil {
			log.Error("enrolment handler init failed — online enrolment disabled", zap.Error(err))
		} else {
			// Referral codes ride along with a checkout: the handler prices the
			// discount itself and books the reward once the payment clears.
			enrollHandler.Referrals = referralHandler
			mux.Handle("/api/enroll/", enrollHandler)
			adminHandler.Enroll = enrollHandler
		}

		// Certification exams. Registration and payment are public — a candidate
		// buying an exam has no account yet, which is the point of the flow —
		// as is credential verification, which an employer hits with no login.
		// Everything else sits behind a session or the admin role guard.
		certificationHandler, err := resolvers.NewCertificationHandler(
			context.Background(), adminPool, log, cfg.jwtSecret, cfg.appBaseURL, cfg.siteBaseURL,
			resolvers.NewScholarshipMailer(log))
		if err != nil {
			log.Error("certification handler init failed — certification exams disabled", zap.Error(err))
		} else {
			certificationHandler.Referrals = referralHandler
			mux.Handle("/api/certification/", certificationHandler)
			adminHandler.Certifications = certificationHandler
			// Retires exam links that lapsed without ever being used, so the
			// admin list separates a candidate about to sit their exam from one
			// who paid and walked away.
			certificationHandler.StartExpirySweeper(context.Background(),
				time.Duration(pkgconfig.EnvInt("CERTIFICATION_SWEEP_MIN", 15))*time.Minute)
			log.Info("certification exams registered at /api/certification/",
				zap.String("site_base_url", cfg.siteBaseURL))
		}

		// Self-service password reset. Public for the same reason as the
		// enquiry form: someone locked out of their account cannot authenticate
		// to ask for a way back in. The handler carries its own rate limiting,
		// single-use expiring codes, and identical responses for known and
		// unknown addresses.
		resetHandler, err := resolvers.NewPasswordResetHandler(context.Background(), adminPool, log)
		if err != nil {
			log.Error("password reset handler init failed — password reset disabled", zap.Error(err))
		} else {
			mux.Handle("/api/password-reset/", resetHandler)
			log.Info("password reset registered at /api/password-reset/")
		}
	}

	// Recruiter portal — test authoring, invitations, results and shortlisting.
	// Role and company-membership checks live inside the handler.
	// Without a database pool, adding a recruiter answers 503 and nothing is
	// audited; the rest works through assessment-service.
	recruiterHandler := &resolvers.RecruiterHandler{
		AssessmentSvc: assessmentSvcClient, Log: log, Pool: adminPool, Mailer: accountMailer,
	}
	mux.Handle("/api/recruiter/", recruiterHandler)
	log.Info("recruiter REST endpoints registered at /api/recruiter/")

	// WebSocket proxy to notification-service
	if cfg.notificationServiceURL != "" {
		wsTarget, err := url.Parse(cfg.notificationServiceURL)
		if err == nil {
			proxy := httputil.NewSingleHostReverseProxy(wsTarget)
			mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
				proxy.ServeHTTP(w, r)
			})
		}
	}

	// Health check
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"status":"ok"}`)) //nolint:errcheck
	})

	// ── Apply middleware chain ────────────────────────────────────────────────
	// JWT is parsed for /graphql; resolvers decide per-field auth.
	// /api/inquiries is public: it is the marketing site's contact form.
	// The two password-reset paths are public because someone locked out of
	// their account cannot authenticate to ask for a way back in. They are
	// listed individually rather than by prefix — publicPaths is an exact-match
	// set, and nothing else under that subtree should be reachable unauthenticated.
	// The three scholarship paths are public for the same reason and listed the
	// same way: an applicant has no account until /apply creates one.
	authMW := middleware.Auth(jwtValidator, log,
		"/api/health", "/api/login", "/api/inquiries",
		"/api/password-reset/request", "/api/password-reset/confirm",
		"/api/scholarship/config", "/api/scholarship/apply", "/api/scholarship/claim",
		"/api/hiring/claim",
		"/api/enroll/config", "/api/enroll/order", "/api/enroll/verify", "/api/enroll/webhook",
		// Certification: someone registering and paying for an exam has no
		// account yet, and credential verification is for employers, who never
		// will have one. /outcome is deliberately absent — reading a result
		// needs the candidate's session.
		"/api/certification/config", "/api/certification/order",
		"/api/certification/verify", "/api/certification/webhook",
		"/api/certification/claim", "/api/certification/credential",
		// Referrals: the person asking for a link, and the friend opening one,
		// are both strangers to us at that moment. /status is public too — it
		// needs the code AND the matching email, which only the referrer has.
		"/api/referral/config", "/api/referral/join", "/api/referral/resolve",
		"/api/referral/click", "/api/referral/status")
	corsMW := middleware.CORS(cfg.allowedOrigins)

	handler := corsMW(authMW(mux))

	server := &http.Server{
		Addr:         ":" + cfg.httpPort,
		Handler:      handler,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	log.Info("api-gateway starting",
		zap.String("port", cfg.httpPort),
		zap.Bool("graphiql", cfg.devMode),
	)

	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("http server error", zap.Error(err))
		}
	}()

	// ── Graceful shutdown ─────────────────────────────────────────────────────
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Info("shutting down api-gateway...")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	server.Shutdown(ctx) //nolint:errcheck
	log.Info("api-gateway stopped")
}

func mustDial(addr string, opts []grpc.DialOption, log *zap.Logger) *grpc.ClientConn {
	conn, err := grpc.Dial(addr, opts...)
	if err != nil {
		log.Fatal("dial gRPC service", zap.String("addr", addr), zap.Error(err))
	}
	log.Info("gRPC connection established", zap.String("addr", addr))
	return conn
}

type config struct {
	httpPort               string
	problemServiceAddr     string
	submissionServiceAddr  string
	executionServiceAddr   string
	progressServiceAddr    string
	assessmentServiceAddr  string
	userServiceAddr        string
	notificationServiceURL string
	jwtSecret              string
	jwtPublicKey           string
	allowedOrigins         string
	appBaseURL             string // test portal origin, for scholarship claim links
	siteBaseURL            string // marketing site origin, for credential verification links
	adminBaseURL           string // staff panel origin, for the recruiter welcome email
	databaseURL            string // for admin panel direct DB access
	devMode                bool
	logLevel               string
}

func loadConfig() config {
	return config{
		httpPort:               pkgconfig.Env("HTTP_PORT", "8080"),
		problemServiceAddr:     pkgconfig.Env("PROBLEM_SERVICE_ADDR", "localhost:50051"),
		submissionServiceAddr:  pkgconfig.Env("SUBMISSION_SERVICE_ADDR", "localhost:50053"),
		executionServiceAddr:   pkgconfig.Env("EXECUTION_SERVICE_ADDR", "localhost:50052"),
		progressServiceAddr:    pkgconfig.Env("PROGRESS_SERVICE_ADDR", "localhost:50054"),
		assessmentServiceAddr:  pkgconfig.Env("ASSESSMENT_SERVICE_ADDR", "localhost:50056"),
		userServiceAddr:        pkgconfig.Env("USER_SERVICE_ADDR", "localhost:50055"),
		notificationServiceURL: pkgconfig.Env("NOTIFICATION_SERVICE_URL", "http://localhost:8081"),
		jwtSecret:              pkgconfig.Env("JWT_SECRET", defaultJWTSecret),
		jwtPublicKey:           pkgconfig.Env("JWT_PUBLIC_KEY", ""),
		allowedOrigins:         pkgconfig.Env("ALLOWED_ORIGINS", "*"),
		// Where a scholarship applicant is sent to sit their test. Must be the
		// portal's public origin in production — the claim link is built from
		// it, and a wrong value sends applicants nowhere.
		appBaseURL: pkgconfig.Env("APP_BASE_URL", "http://localhost:5173"),
		// Where a certificate says it can be verified. Must be the marketing
		// site's public origin in production, or every credential on a printed
		// certificate points at a machine nobody can reach.
		siteBaseURL: pkgconfig.Env("SITE_BASE_URL", "http://localhost:3000"),
		// Where recruiters sign in. No default: a wrong address in someone's
		// first email is worse than none, so an unset value is left out.
		adminBaseURL: pkgconfig.Env("ADMIN_BASE_URL", ""),
		databaseURL:  pkgconfig.Env("DATABASE_URL", ""), // shared with user-service
		devMode:      pkgconfig.Env("DEV_MODE", "true") == "true",
		logLevel:     pkgconfig.Env("LOG_LEVEL", "info"),
	}
}

// defaultJWTSecret is the development fallback. Anyone who has read this file
// can sign tokens with it, including admin ones.
const defaultJWTSecret = "dev-secret-change-in-production"

// checkProduction stops a production gateway from coming up on development
// fallbacks. A missing variable would otherwise start it quietly with a
// publicly known signing secret or with CORS open to every site. Development
// (DEV_MODE unset or "true") keeps the fallbacks.
func (c config) checkProduction() error {
	if c.devMode {
		return nil
	}
	var problems []string
	if c.jwtPublicKey == "" && c.jwtSecret == defaultJWTSecret {
		problems = append(problems, "JWT_SECRET is unset or still the development default")
	}
	for _, o := range strings.Split(c.allowedOrigins, ",") {
		if strings.TrimSpace(o) == "*" {
			problems = append(problems, "ALLOWED_ORIGINS is unset or contains *; list the site origins")
			break
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// ─── Login Handler ──────────────────────────────────────────────

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

// ─── Profile Handler ─────────────────────────────────────────────

func handleProfile(userSvc userv1.UserServiceClient, log *zap.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		// OPTIONS (CORS preflight handled by CORS middleware, but handle gracefully)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		// Authenticated user
		userID := middleware.UserIDFromContext(r.Context())
		if userID == "" {
			http.Error(w, `{"error":"authentication required"}`, http.StatusUnauthorized)
			return
		}

		switch r.Method {
		case http.MethodGet:
			resp, err := userSvc.GetProfile(r.Context(), &userv1.GetProfileRequest{UserID: userID})
			if err != nil {
				log.Error("get profile failed", zap.Error(err))
				http.Error(w, `{"error":"failed to get profile"}`, http.StatusInternalServerError)
				return
			}
			json.NewEncoder(w).Encode(resp.Profile) //nolint:errcheck

		case http.MethodPut:
			var p userv1.UserProfile
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
				http.Error(w, `{"error":"invalid request body"}`, http.StatusBadRequest)
				return
			}
			p.UserID = userID // enforce user_id from JWT, never from body
			resp, err := userSvc.UpsertProfile(r.Context(), &userv1.UpsertProfileRequest{Profile: &p})
			if err != nil {
				log.Error("upsert profile failed", zap.Error(err))
				http.Error(w, `{"error":"failed to save profile"}`, http.StatusInternalServerError)
				return
			}
			json.NewEncoder(w).Encode(resp) //nolint:errcheck

		default:
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
		}
	}
}

type loginResponse struct {
	Token string      `json:"token"`
	User  profileInfo `json:"user"`
}

type profileInfo struct {
	ID    string `json:"id"`
	Email string `json:"email"`
	Name  string `json:"name"`
	Role  string `json:"role"`
}

func handleLogin(userSvc userv1.UserServiceClient, jwtSecret string, log *zap.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Handle CORS preflight options
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"Method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}

		var req loginRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"error":"Invalid request body"}`, http.StatusBadRequest)
			return
		}

		resp, err := userSvc.VerifyUser(r.Context(), &userv1.VerifyUserRequest{
			Email:    req.Email,
			Password: req.Password,
		})
		if err != nil {
			if st, ok := status.FromError(err); ok && st.Code() == codes.Unauthenticated {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				w.Write([]byte(`{"error":"Invalid email or password"}`)) //nolint:errcheck
				return
			}
			// A blank email or password is the caller's mistake, not ours.
			// Reporting it as a 500 sends operators hunting a server fault
			// every time somebody submits an empty form.
			if st, ok := status.FromError(err); ok && st.Code() == codes.InvalidArgument {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				w.Write([]byte(`{"error":"Email and password are required"}`)) //nolint:errcheck
				return
			}
			log.Error("login verification failed", zap.Error(err))
			http.Error(w, `{"error":"Internal server error"}`, http.StatusInternalServerError)
			return
		}

		// Generate token
		token, err := pkgauth.GenerateToken(resp.Id, resp.Email, resp.Role, jwtSecret, 24*time.Hour)
		if err != nil {
			log.Error("token generation failed", zap.Error(err))
			http.Error(w, `{"error":"Failed to generate auth token"}`, http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(loginResponse{
			Token: token,
			User: profileInfo{
				ID:    resp.Id,
				Email: resp.Email,
				Name:  resp.Name,
				Role:  resp.Role,
			},
		}) //nolint:errcheck
	}
}
