package resolvers

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/knovate211/api-gateway/middleware"
	"github.com/knovate211/pkg/ids"
	assessmentv1 "github.com/knovate211/proto/assessment/v1"
)

// RecruiterHandler serves /api/recruiter/* for test authoring, candidate
// invitations, results and shortlisting.
//
// REST rather than GraphQL to match the existing admin surface, and because
// this side of the product deals in spreadsheet uploads and CSV downloads.
//
// Authorization is two-layered: the role must be recruiter or admin, and every
// route that names a resource re-checks company membership through the
// assessment service. A company id in the request body is never trusted.
type RecruiterHandler struct {
	AssessmentSvc assessmentv1.AssessmentServiceClient
	Log           *zap.Logger
	// Pool creates recruiter accounts and writes the audit trail. nil (no
	// DATABASE_URL) turns the add-recruiter route off and skips auditing.
	Pool *pgxpool.Pool
	// Mailer tells a new recruiter how to sign in; nil sends nothing.
	Mailer *userMailer
}

func (h *RecruiterHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	role := middleware.RoleFromContext(r.Context())
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		writeErr(w, http.StatusUnauthorized, "authentication required")
		return
	}
	if !requireRole(w, role, "recruiter access required", "admin", "recruiter") {
		return
	}

	path := strings.TrimRight(strings.TrimPrefix(r.URL.Path, "/api/recruiter"), "/")
	seg := strings.Split(strings.TrimPrefix(path, "/"), "/")

	if !validPathIDs(seg) {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}

	switch {
	// ── Companies ─────────────────────────────────────────────────────────────
	case path == "/companies" && r.Method == http.MethodGet:
		h.listCompanies(w, r, role, userID)
	case path == "/companies" && r.Method == http.MethodPost:
		h.adminOnly(w, r, role, h.createCompany)
	case len(seg) == 2 && seg[0] == "companies" && r.Method == http.MethodPatch:
		h.adminOnly(w, r, role, func(w http.ResponseWriter, r *http.Request) { h.updateCompany(w, r, seg[1]) })
	case len(seg) == 3 && seg[0] == "companies" && seg[2] == "members" && r.Method == http.MethodGet:
		h.listCompanyMembers(w, r, role, userID, seg[1])
	case len(seg) == 3 && seg[0] == "companies" && seg[2] == "members" && r.Method == http.MethodPost:
		h.adminOnly(w, r, role, func(w http.ResponseWriter, r *http.Request) { h.addCompanyMember(w, r, seg[1]) })
	case len(seg) == 4 && seg[0] == "companies" && seg[2] == "members" && r.Method == http.MethodDelete:
		h.adminOnly(w, r, role, func(w http.ResponseWriter, r *http.Request) { h.removeCompanyMember(w, r, seg[1], seg[3]) })
	case len(seg) == 3 && seg[0] == "companies" && seg[2] == "recruiters" && r.Method == http.MethodPost:
		h.adminOnly(w, r, role, func(w http.ResponseWriter, r *http.Request) { h.addRecruiter(w, r, seg[1]) })

	// ── MCQ bank ──────────────────────────────────────────────────────────────
	// A recruiter works inside one company's bank: reads see that company's
	// questions plus the shared platform bank, writes touch only its own.
	case path == "/mcq-bank" && r.Method == http.MethodGet:
		h.listMcq(w, r, role, userID)
	case path == "/mcq-bank" && r.Method == http.MethodPost:
		h.upsertMcq(w, r, role, userID)
	case path == "/mcq-bank/import" && r.Method == http.MethodPost:
		h.importMcq(w, r, role, userID)
	case len(seg) == 2 && seg[0] == "mcq-bank" && r.Method == http.MethodDelete:
		h.deleteMcq(w, r, role, userID, seg[1])

	// ── Assessments ───────────────────────────────────────────────────────────
	case path == "/assessments" && r.Method == http.MethodGet:
		h.listAssessments(w, r, role, userID)
	case path == "/assessments" && r.Method == http.MethodPost:
		h.createAssessment(w, r, role, userID)
	case len(seg) == 2 && seg[0] == "assessments" && r.Method == http.MethodGet:
		h.guard(w, r, role, userID, seg[1], func() { h.getAssessment(w, r, seg[1]) })
	case len(seg) == 2 && seg[0] == "assessments" && r.Method == http.MethodPatch:
		h.guard(w, r, role, userID, seg[1], func() { h.updateAssessment(w, r, seg[1], userID) })
	case len(seg) == 2 && seg[0] == "assessments" && r.Method == http.MethodDelete:
		h.guard(w, r, role, userID, seg[1], func() { h.deleteAssessment(w, r, seg[1], userID) })
	case len(seg) == 3 && seg[0] == "assessments" && seg[2] == "publish" && r.Method == http.MethodPost:
		h.guard(w, r, role, userID, seg[1], func() { h.publishAssessment(w, r, seg[1], userID) })
	case len(seg) == 3 && seg[0] == "assessments" && seg[2] == "sections" && r.Method == http.MethodPost:
		h.guard(w, r, role, userID, seg[1], func() { h.upsertSection(w, r, seg[1], userID) })
	case len(seg) == 4 && seg[0] == "assessments" && seg[2] == "sections" && r.Method == http.MethodDelete:
		h.guard(w, r, role, userID, seg[1], func() { h.deleteSection(w, r, seg[1], seg[3], userID) })
	case len(seg) == 5 && seg[0] == "assessments" && seg[2] == "sections" && seg[4] == "questions" && r.Method == http.MethodPut:
		h.guard(w, r, role, userID, seg[1], func() { h.setSectionQuestions(w, r, seg[1], seg[3], userID, role) })

	// ── Invitations ───────────────────────────────────────────────────────────
	case len(seg) == 3 && seg[0] == "assessments" && seg[2] == "invite" && r.Method == http.MethodPost:
		h.guard(w, r, role, userID, seg[1], func() { h.invite(w, r, seg[1], userID) })
	case len(seg) == 3 && seg[0] == "assessments" && seg[2] == "invites" && r.Method == http.MethodGet:
		h.guard(w, r, role, userID, seg[1], func() { h.listInvites(w, r, seg[1]) })

	// ── Results ───────────────────────────────────────────────────────────────
	case len(seg) == 3 && seg[0] == "assessments" && seg[2] == "attempts" && r.Method == http.MethodGet:
		h.guard(w, r, role, userID, seg[1], func() { h.listAttempts(w, r, seg[1]) })
	case len(seg) == 3 && seg[0] == "assessments" && seg[2] == "export.csv" && r.Method == http.MethodGet:
		h.guard(w, r, role, userID, seg[1], func() { h.exportResults(w, r, seg[1]) })
	case len(seg) == 3 && seg[0] == "attempts" && seg[2] == "report" && r.Method == http.MethodGet:
		h.guardAttempt(w, r, role, userID, seg[1], func() { h.attemptReport(w, r, seg[1]) })
	case len(seg) == 4 && seg[0] == "attempts" && seg[2] == "questions" && r.Method == http.MethodPatch:
		h.guardAttempt(w, r, role, userID, seg[1], func() { h.gradeDescriptive(w, r, seg[1], seg[3], userID) })

	// ── Shortlisting ──────────────────────────────────────────────────────────
	case len(seg) == 3 && seg[0] == "assessments" && seg[2] == "shortlist" && r.Method == http.MethodPost:
		h.guard(w, r, role, userID, seg[1], func() { h.computeShortlist(w, r, seg[1], userID) })
	case len(seg) == 3 && seg[0] == "assessments" && seg[2] == "shortlists" && r.Method == http.MethodGet:
		h.guard(w, r, role, userID, seg[1], func() { h.listShortlists(w, r, seg[1]) })
	case len(seg) == 2 && seg[0] == "shortlists" && r.Method == http.MethodGet:
		h.guardShortlist(w, r, role, userID, seg[1], func() { h.getShortlist(w, r, seg[1]) })
	case len(seg) == 4 && seg[0] == "shortlists" && seg[2] == "entries" && r.Method == http.MethodPatch:
		h.guardShortlist(w, r, role, userID, seg[1], func() { h.setDecision(w, r, seg[1], seg[3], userID) })

	default:
		writeErr(w, http.StatusNotFound, "unknown recruiter endpoint")
	}
}

// validPathIDs reports whether every id in a route is a well-formed UUID.
// Postgres raises an error on a malformed one, which would surface as a 500; an
// id that cannot exist is simply not found.
func validPathIDs(seg []string) bool {
	for _, i := range []int{1, 3} {
		if i >= len(seg) || (i == 1 && seg[0] == "mcq-bank" && seg[1] == "import") {
			continue
		}
		if !ids.IsUUID(seg[i]) {
			return false
		}
	}
	return true
}

// ─── Authorization helpers ────────────────────────────────────────────────────

// guard checks that the caller may administer this assessment before running
// the handler.
func (h *RecruiterHandler) guard(w http.ResponseWriter, r *http.Request, role, userID, assessmentID string, next func()) {
	resp, err := h.AssessmentSvc.Authorize(r.Context(), &assessmentv1.AuthorizeRequest{
		UserId: userID, Role: role, AssessmentId: assessmentID,
	})
	if err != nil {
		h.grpcFail(w, err, "authorization check failed")
		return
	}
	if !resp.Allowed {
		writeErr(w, http.StatusForbidden, resp.Reason)
		return
	}
	next()
}

// guardAttempt resolves the attempt's assessment first, so an attempt id alone
// cannot be used to reach another company's data.
func (h *RecruiterHandler) guardAttempt(w http.ResponseWriter, r *http.Request, role, userID, attemptID string, next func()) {
	report, err := h.AssessmentSvc.GetAttemptReport(r.Context(), &assessmentv1.GetAttemptReportRequest{AttemptId: attemptID})
	if err != nil {
		h.grpcFail(w, err, "could not load the attempt")
		return
	}
	h.guard(w, r, role, userID, report.Summary.AssessmentId, next)
}

func (h *RecruiterHandler) guardShortlist(w http.ResponseWriter, r *http.Request, role, userID, shortlistID string, next func()) {
	sl, err := h.AssessmentSvc.GetShortlist(r.Context(), &assessmentv1.GetShortlistRequest{Id: shortlistID})
	if err != nil {
		h.grpcFail(w, err, "could not load the shortlist")
		return
	}
	h.guard(w, r, role, userID, sl.AssessmentId, next)
}

func (h *RecruiterHandler) adminOnly(w http.ResponseWriter, r *http.Request, role string, next func(http.ResponseWriter, *http.Request)) {
	if !requireRole(w, role, "admin access required", "admin") {
		return
	}
	next(w, r)
}

// ─── Companies ────────────────────────────────────────────────────────────────

func (h *RecruiterHandler) listCompanies(w http.ResponseWriter, r *http.Request, role, userID string) {
	req := &assessmentv1.ListCompaniesRequest{}
	if role != "admin" {
		req.UserId = userID // recruiters see only their own companies
	}
	resp, err := h.AssessmentSvc.ListCompanies(r.Context(), req)
	h.respond(w, resp, err, "could not list companies")
}

func (h *RecruiterHandler) createCompany(w http.ResponseWriter, r *http.Request) {
	var req assessmentv1.CreateCompanyRequest
	if !h.decode(w, r, &req) {
		return
	}
	resp, err := h.AssessmentSvc.CreateCompany(r.Context(), &req)
	if err != nil {
		h.companyFail(w, err, "could not create company")
		return
	}
	h.audit(r, "company.created", resp.Id, "", map[string]any{"company_id": resp.Id, "name": resp.Name})
	h.respond(w, resp, nil, "")
}

func (h *RecruiterHandler) updateCompany(w http.ResponseWriter, r *http.Request, companyID string) {
	var req assessmentv1.UpdateCompanyRequest
	if !h.decode(w, r, &req) {
		return
	}
	req.Id = companyID
	resp, err := h.AssessmentSvc.UpdateCompany(r.Context(), &req)
	if err != nil {
		h.companyFail(w, err, "could not save the company")
		return
	}
	h.audit(r, "company.updated", resp.Id, "", map[string]any{"company_id": resp.Id, "name": resp.Name})
	h.respond(w, resp, nil, "")
}

// companyFail is grpcFail plus the code the admin panel uses to tell "that name
// is taken" apart from other failures.
func (h *RecruiterHandler) companyFail(w http.ResponseWriter, err error, fallback string) {
	if st, ok := status.FromError(err); ok && st.Code() == codes.AlreadyExists {
		writeErrCode(w, http.StatusConflict, st.Message(), "company_exists", nil)
		return
	}
	h.grpcFail(w, err, fallback)
}

func (h *RecruiterHandler) listCompanyMembers(w http.ResponseWriter, r *http.Request, role, userID, companyID string) {
	auth, err := h.AssessmentSvc.Authorize(r.Context(), &assessmentv1.AuthorizeRequest{
		UserId: userID, Role: role, CompanyId: companyID,
	})
	if err != nil || !auth.Allowed {
		writeErr(w, http.StatusForbidden, "not a member of this company")
		return
	}
	resp, err := h.AssessmentSvc.ListCompanyMembers(r.Context(), &assessmentv1.ListCompanyMembersRequest{CompanyId: companyID})
	h.respond(w, resp, err, "could not list members")
}

func (h *RecruiterHandler) addCompanyMember(w http.ResponseWriter, r *http.Request, companyID string) {
	var req assessmentv1.AddCompanyMemberRequest
	if !h.decode(w, r, &req) {
		return
	}
	req.CompanyId = companyID
	if req.Role == "" {
		req.Role = "recruiter"
	}
	resp, err := h.AssessmentSvc.AddCompanyMember(r.Context(), &req)
	if err != nil {
		h.grpcFail(w, err, "could not add member")
		return
	}
	h.auditMember(r, "company.member_added", companyID, req.UserId, map[string]any{
		"member_role": req.Role, "account_created": false, "role_changed": false,
	})
	h.respond(w, resp, nil, "")
}

func (h *RecruiterHandler) removeCompanyMember(w http.ResponseWriter, r *http.Request, companyID, memberID string) {
	resp, err := h.AssessmentSvc.RemoveCompanyMember(r.Context(), &assessmentv1.RemoveCompanyMemberRequest{
		CompanyId: companyID, UserId: memberID,
	})
	if err != nil {
		h.grpcFail(w, err, "could not remove member")
		return
	}
	h.auditMember(r, "company.member_removed", companyID, memberID, map[string]any{})
	h.respond(w, resp, nil, "")
}

// ─── MCQ bank ─────────────────────────────────────────────────────────────────

// recruiterCompany resolves which company a recruiter is acting for. An
// explicit id must be one of their memberships; without one, a recruiter in
// exactly one company acts for it. Admins get the requested id unchanged
// (empty = unscoped). ok=false means an error response was already written.
func (h *RecruiterHandler) recruiterCompany(w http.ResponseWriter, r *http.Request, role, userID, requested string) (string, bool) {
	if role == "admin" {
		return requested, true
	}
	if requested != "" {
		auth, err := h.AssessmentSvc.Authorize(r.Context(), &assessmentv1.AuthorizeRequest{
			UserId: userID, Role: role, CompanyId: requested,
		})
		if err != nil || !auth.Allowed {
			writeErr(w, http.StatusForbidden, "not a member of this company")
			return "", false
		}
		return requested, true
	}
	companies, err := h.AssessmentSvc.ListCompanies(r.Context(), &assessmentv1.ListCompaniesRequest{UserId: userID})
	if err != nil {
		h.grpcFail(w, err, "could not list companies")
		return "", false
	}
	switch len(companies.Companies) {
	case 0:
		writeErr(w, http.StatusForbidden, "your account is not linked to a company yet")
		return "", false
	case 1:
		return companies.Companies[0].Id, true
	default:
		writeErr(w, http.StatusBadRequest, "choose which company to work in")
		return "", false
	}
}

func (h *RecruiterHandler) listMcq(w http.ResponseWriter, r *http.Request, role, userID string) {
	q := r.URL.Query()
	requested := q.Get("companyId")
	if requested != "" && !ids.IsUUID(requested) {
		writeErr(w, http.StatusNotFound, "company not found")
		return
	}
	companyID, ok := h.recruiterCompany(w, r, role, userID, requested)
	if !ok {
		return
	}
	resp, err := h.AssessmentSvc.ListMcqQuestions(r.Context(), &assessmentv1.ListMcqQuestionsRequest{
		CompanyId:      companyID,
		CourseId:       q.Get("course"),
		IncludeRetired: q.Get("includeRetired") == "true",
		Topic:          q.Get("topic"),
		Difficulty:     q.Get("difficulty"),
		Search:         q.Get("search"),
		Page:           intQuery(q.Get("page"), 1),
		PageSize:       intQuery(q.Get("pageSize"), 50),
	})
	h.respond(w, resp, err, "could not load the question bank")
}

func (h *RecruiterHandler) upsertMcq(w http.ResponseWriter, r *http.Request, role, userID string) {
	var q assessmentv1.McqQuestion
	if !h.decode(w, r, &q) {
		return
	}
	req := &assessmentv1.UpsertMcqQuestionRequest{ActorId: userID, Question: &q}
	if role != "admin" {
		companyID, ok := h.recruiterCompany(w, r, role, userID, q.CompanyId)
		if !ok {
			return
		}
		// New questions land in the recruiter's company; edits only match it.
		q.CompanyId, req.CompanyScope = companyID, companyID
	}
	resp, err := h.AssessmentSvc.UpsertMcqQuestion(r.Context(), req)
	h.respond(w, resp, err, "could not save the question")
}

func (h *RecruiterHandler) importMcq(w http.ResponseWriter, r *http.Request, role, userID string) {
	var req assessmentv1.BulkImportMcqRequest
	if !h.decode(w, r, &req) {
		return
	}
	req.ActorId = userID
	if role != "admin" {
		companyID, ok := h.recruiterCompany(w, r, role, userID, req.CompanyId)
		if !ok {
			return
		}
		// Rows may carry their own company id; for a recruiter every row
		// goes into their company regardless.
		req.CompanyId = companyID
		for _, q := range req.Questions {
			if q != nil {
				q.CompanyId = companyID
			}
		}
	}
	resp, err := h.AssessmentSvc.BulkImportMcq(r.Context(), &req)
	h.respond(w, resp, err, "could not import questions")
}

func (h *RecruiterHandler) deleteMcq(w http.ResponseWriter, r *http.Request, role, userID, id string) {
	req := &assessmentv1.DeleteMcqQuestionRequest{Id: id}
	if role != "admin" {
		companyID, ok := h.recruiterCompany(w, r, role, userID, r.URL.Query().Get("companyId"))
		if !ok {
			return
		}
		req.CompanyScope = companyID
	}
	resp, err := h.AssessmentSvc.DeleteMcqQuestion(r.Context(), req)
	h.respond(w, resp, err, "could not delete the question")
}

// ─── Assessments ──────────────────────────────────────────────────────────────

func (h *RecruiterHandler) listAssessments(w http.ResponseWriter, r *http.Request, role, userID string) {
	q := r.URL.Query()
	companyID := q.Get("companyId")

	if companyID != "" && !ids.IsUUID(companyID) {
		writeErr(w, http.StatusNotFound, "company not found")
		return
	}

	// A recruiter may only list within a company they belong to. Without an
	// explicit company filter, scope the listing to their memberships.
	memberID := ""
	if role != "admin" {
		if companyID != "" {
			auth, err := h.AssessmentSvc.Authorize(r.Context(), &assessmentv1.AuthorizeRequest{
				UserId: userID, Role: role, CompanyId: companyID,
			})
			if err != nil || !auth.Allowed {
				writeErr(w, http.StatusForbidden, "not a member of this company")
				return
			}
		} else {
			memberID = userID
		}
	}

	resp, err := h.AssessmentSvc.ListAssessments(r.Context(), &assessmentv1.ListAssessmentsRequest{
		CompanyId: companyID,
		MemberId:  memberID,
		Purpose:   q.Get("purpose"),
		Status:    q.Get("status"),
		Page:      intQuery(q.Get("page"), 1),
		PageSize:  intQuery(q.Get("pageSize"), 50),
	})
	h.respond(w, resp, err, "could not list assessments")
}

func (h *RecruiterHandler) createAssessment(w http.ResponseWriter, r *http.Request, role, userID string) {
	var a assessmentv1.Assessment
	if !h.decode(w, r, &a) {
		return
	}
	// The owning company must be one the caller belongs to; this is the one
	// place a client-supplied company id is accepted, and it is checked here.
	if a.CompanyId != "" {
		auth, err := h.AssessmentSvc.Authorize(r.Context(), &assessmentv1.AuthorizeRequest{
			UserId: userID, Role: role, CompanyId: a.CompanyId,
		})
		if err != nil || !auth.Allowed {
			writeErr(w, http.StatusForbidden, "not a member of this company")
			return
		}
	} else if role != "admin" {
		writeErr(w, http.StatusForbidden, "a recruiter must create tests under a company")
		return
	}
	// A recruiter's test is always an invite-only hiring test. A "practice"
	// test would be listed to every student on the platform.
	if role != "admin" {
		a.Purpose = "hiring"
		a.CourseIds = nil
	}

	resp, err := h.AssessmentSvc.CreateAssessment(r.Context(), &assessmentv1.CreateAssessmentRequest{
		ActorId: userID, Assessment: &a,
	})
	h.respond(w, resp, err, "could not create the test")
}

func (h *RecruiterHandler) getAssessment(w http.ResponseWriter, r *http.Request, id string) {
	resp, err := h.AssessmentSvc.GetAssessment(r.Context(), &assessmentv1.GetAssessmentRequest{
		Id: id, IncludeAnswerKey: true,
	})
	h.respond(w, resp, err, "could not load the test")
}

func (h *RecruiterHandler) updateAssessment(w http.ResponseWriter, r *http.Request, id, userID string) {
	var a assessmentv1.Assessment
	if !h.decode(w, r, &a) {
		return
	}
	a.Id = id
	resp, err := h.AssessmentSvc.UpdateAssessment(r.Context(), &assessmentv1.UpdateAssessmentRequest{
		ActorId: userID, Assessment: &a,
	})
	h.respond(w, resp, err, "could not save the test")
}

func (h *RecruiterHandler) deleteAssessment(w http.ResponseWriter, r *http.Request, id, userID string) {
	resp, err := h.AssessmentSvc.DeleteAssessment(r.Context(), &assessmentv1.DeleteAssessmentRequest{Id: id, ActorId: userID})
	h.respond(w, resp, err, "could not delete the test")
}

func (h *RecruiterHandler) publishAssessment(w http.ResponseWriter, r *http.Request, id, userID string) {
	var body struct {
		Publish *bool `json:"publish"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	publish := true
	if body.Publish != nil {
		publish = *body.Publish
	}
	resp, err := h.AssessmentSvc.PublishAssessment(r.Context(), &assessmentv1.PublishAssessmentRequest{
		Id: id, ActorId: userID, Publish: publish,
	})
	h.respond(w, resp, err, "could not publish the test")
}

func (h *RecruiterHandler) upsertSection(w http.ResponseWriter, r *http.Request, assessmentID, userID string) {
	var s assessmentv1.Section
	if !h.decode(w, r, &s) {
		return
	}
	s.AssessmentId = assessmentID
	resp, err := h.AssessmentSvc.UpsertSection(r.Context(), &assessmentv1.UpsertSectionRequest{ActorId: userID, Section: &s})
	h.respond(w, resp, err, "could not save the section")
}

func (h *RecruiterHandler) deleteSection(w http.ResponseWriter, r *http.Request, assessmentID, sectionID, userID string) {
	resp, err := h.AssessmentSvc.DeleteSection(r.Context(), &assessmentv1.DeleteSectionRequest{
		Id: sectionID, AssessmentId: assessmentID, ActorId: userID,
	})
	h.respond(w, resp, err, "could not delete the section")
}

func (h *RecruiterHandler) setSectionQuestions(w http.ResponseWriter, r *http.Request, assessmentID, sectionID, userID, role string) {
	var body struct {
		Questions []*assessmentv1.SectionQuestion `json:"questions"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	resp, err := h.AssessmentSvc.SetSectionQuestions(r.Context(), &assessmentv1.SetSectionQuestionsRequest{
		SectionId: sectionID, AssessmentId: assessmentID, ActorId: userID, ActorRole: role,
		Questions: body.Questions,
	})
	h.respond(w, resp, err, "could not save the questions")
}

// ─── Invitations ──────────────────────────────────────────────────────────────

func (h *RecruiterHandler) invite(w http.ResponseWriter, r *http.Request, assessmentID, userID string) {
	var req assessmentv1.InviteCandidatesRequest
	if !h.decode(w, r, &req) {
		return
	}
	req.AssessmentId, req.ActorId = assessmentID, userID
	resp, err := h.AssessmentSvc.InviteCandidates(r.Context(), &req)
	h.respond(w, resp, err, "could not send invitations")
}

func (h *RecruiterHandler) listInvites(w http.ResponseWriter, r *http.Request, assessmentID string) {
	resp, err := h.AssessmentSvc.ListInvites(r.Context(), &assessmentv1.ListInvitesRequest{AssessmentId: assessmentID})
	h.respond(w, resp, err, "could not load invitations")
}

// ─── Results ──────────────────────────────────────────────────────────────────

func (h *RecruiterHandler) listAttempts(w http.ResponseWriter, r *http.Request, assessmentID string) {
	q := r.URL.Query()
	minScore, _ := strconv.ParseFloat(q.Get("minScore"), 64)
	if math.IsNaN(minScore) || math.IsInf(minScore, 0) {
		minScore = 0 // ParseFloat accepts these words, JSON does not; ignored like any non-number
	}
	resp, err := h.AssessmentSvc.ListAttempts(r.Context(), &assessmentv1.ListAttemptsRequest{
		AssessmentId: assessmentID,
		Status:       q.Get("status"),
		MinScore:     minScore,
		Search:       q.Get("search"),
		SortBy:       q.Get("sortBy"),
		SortDir:      q.Get("sortDir"),
		Page:         intQuery(q.Get("page"), 1),
		PageSize:     intQuery(q.Get("pageSize"), 50),
	})
	h.respond(w, resp, err, "could not load candidates")
}

func (h *RecruiterHandler) attemptReport(w http.ResponseWriter, r *http.Request, attemptID string) {
	resp, err := h.AssessmentSvc.GetAttemptReport(r.Context(), &assessmentv1.GetAttemptReportRequest{AttemptId: attemptID})
	h.respond(w, resp, err, "could not load the report")
}

func (h *RecruiterHandler) gradeDescriptive(w http.ResponseWriter, r *http.Request, attemptID, questionID, userID string) {
	var body struct {
		Marks float64 `json:"marks"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	resp, err := h.AssessmentSvc.GradeDescriptive(r.Context(), &assessmentv1.GradeDescriptiveRequest{
		AttemptId: attemptID, QuestionId: questionID, ActorId: userID, Marks: body.Marks,
	})
	h.respond(w, resp, err, "could not save the mark")
}

func (h *RecruiterHandler) exportResults(w http.ResponseWriter, r *http.Request, assessmentID string) {
	shortlistID := r.URL.Query().Get("shortlistId")
	resp, err := h.AssessmentSvc.ExportResults(r.Context(), &assessmentv1.ExportResultsRequest{
		AssessmentId: assessmentID,
		ShortlistId:  shortlistID,
	})
	if err != nil {
		h.grpcFail(w, err, "could not export results")
		return
	}
	h.audit(r, "results.exported", assessmentID, "", map[string]any{
		"assessment_id": assessmentID, "shortlist_id": shortlistID,
	})
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", resp.Filename))
	_, _ = w.Write([]byte(resp.Csv))
}

// ─── Shortlisting ─────────────────────────────────────────────────────────────

func (h *RecruiterHandler) computeShortlist(w http.ResponseWriter, r *http.Request, assessmentID, userID string) {
	var req assessmentv1.ComputeShortlistRequest
	if !h.decode(w, r, &req) {
		return
	}
	req.AssessmentId, req.ActorId = assessmentID, userID
	resp, err := h.AssessmentSvc.ComputeShortlist(r.Context(), &req)
	h.respond(w, resp, err, "could not compute the shortlist")
}

func (h *RecruiterHandler) listShortlists(w http.ResponseWriter, r *http.Request, assessmentID string) {
	resp, err := h.AssessmentSvc.ListShortlists(r.Context(), &assessmentv1.ListShortlistsRequest{AssessmentId: assessmentID})
	h.respond(w, resp, err, "could not load shortlists")
}

func (h *RecruiterHandler) getShortlist(w http.ResponseWriter, r *http.Request, id string) {
	resp, err := h.AssessmentSvc.GetShortlist(r.Context(), &assessmentv1.GetShortlistRequest{Id: id})
	h.respond(w, resp, err, "could not load the shortlist")
}

func (h *RecruiterHandler) setDecision(w http.ResponseWriter, r *http.Request, shortlistID, attemptID, userID string) {
	var body struct {
		Decision string `json:"decision"`
		Notes    string `json:"notes"`
	}
	if !h.decode(w, r, &body) {
		return
	}
	resp, err := h.AssessmentSvc.SetCandidateDecision(r.Context(), &assessmentv1.SetCandidateDecisionRequest{
		ShortlistId: shortlistID, AttemptId: attemptID, ActorId: userID,
		Decision: body.Decision, Notes: body.Notes,
	})
	h.respond(w, resp, err, "could not save the decision")
}

// ─── Plumbing ─────────────────────────────────────────────────────────────────

func (h *RecruiterHandler) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

func (h *RecruiterHandler) respond(w http.ResponseWriter, payload any, err error, fallback string) {
	if err != nil {
		h.grpcFail(w, err, fallback)
		return
	}
	_ = json.NewEncoder(w).Encode(payload)
}

// grpcFail translates a gRPC status into the matching HTTP status, so the UI
// can tell "you may not do that" from "that does not exist" from "we broke".
// Only the last hides the service's own message, which may be raw SQL text.
func (h *RecruiterHandler) grpcFail(w http.ResponseWriter, err error, fallback string) {
	st, ok := status.FromError(err)
	if !ok {
		writeErr(w, http.StatusInternalServerError, fallback)
		return
	}
	code := http.StatusInternalServerError
	switch st.Code().String() {
	case "NotFound":
		code = http.StatusNotFound
	case "PermissionDenied":
		code = http.StatusForbidden
	case "InvalidArgument":
		code = http.StatusBadRequest
	case "FailedPrecondition", "ResourceExhausted", "AlreadyExists":
		code = http.StatusConflict
	}
	if code == http.StatusInternalServerError {
		h.Log.Error("recruiter request failed", zap.Error(err))
		writeErr(w, code, fallback)
		return
	}
	writeErr(w, code, st.Message())
}

func intQuery(v string, fallback int32) int32 {
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return fallback
	}
	return int32(n)
}
