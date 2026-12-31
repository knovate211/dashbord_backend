package resolvers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/knovate211/api-gateway/middleware"
	assessmentv1 "github.com/knovate211/proto/assessment/v1"
)

// stubAssessments answers the few calls these tests reach; anything else panics
// on the nil embedded client.
type stubAssessments struct {
	assessmentv1.AssessmentServiceClient
	createErr error
	section   *assessmentv1.SetSectionQuestionsRequest
	list      *assessmentv1.ListAssessmentsRequest
	attempts  *assessmentv1.ListAttemptsRequest
}

func (s *stubAssessments) CreateCompany(context.Context, *assessmentv1.CreateCompanyRequest, ...grpc.CallOption) (*assessmentv1.Company, error) {
	return &assessmentv1.Company{Id: "c"}, s.createErr
}
func (s *stubAssessments) Authorize(context.Context, *assessmentv1.AuthorizeRequest, ...grpc.CallOption) (*assessmentv1.AuthorizeResponse, error) {
	return &assessmentv1.AuthorizeResponse{Allowed: true}, nil
}
func (s *stubAssessments) SetSectionQuestions(_ context.Context, in *assessmentv1.SetSectionQuestionsRequest, _ ...grpc.CallOption) (*assessmentv1.Empty, error) {
	s.section = in
	return &assessmentv1.Empty{}, nil
}
func (s *stubAssessments) ListAssessments(_ context.Context, in *assessmentv1.ListAssessmentsRequest, _ ...grpc.CallOption) (*assessmentv1.ListAssessmentsResponse, error) {
	s.list = in
	return &assessmentv1.ListAssessmentsResponse{}, nil
}

func (s *stubAssessments) ListAttempts(_ context.Context, in *assessmentv1.ListAttemptsRequest, _ ...grpc.CallOption) (*assessmentv1.ListAttemptsResponse, error) {
	s.attempts = in
	return &assessmentv1.ListAttemptsResponse{}, nil
}

const (
	idA = "9f5eff97-b742-4b81-8c0b-0721ba683018"
	idB = "11111111-b742-4b81-8c0b-0721ba683018"
)

// recruiterCall sends one request as the given user and decodes the answer.
func recruiterCall(h http.Handler, method, path, uid, role, body string) (int, map[string]any) {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	ctx := context.WithValue(r.Context(), middleware.CtxUserID, uid)
	r = r.WithContext(context.WithValue(ctx, middleware.CtxRole, role))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestRecruiterRoutes(t *testing.T) {
	stub := &stubAssessments{}
	h := &RecruiterHandler{AssessmentSvc: stub, Log: zap.NewNop()}

	for _, tc := range []struct {
		name, method, path, uid, role string
		want                          int
	}{
		{"no session", "POST", "/companies", "", "", 401},
		{"student", "POST", "/companies", idA, "student", 403},
		{"recruiter creates company", "POST", "/companies", idA, "recruiter", 403},
		{"recruiter edits company", "PATCH", "/companies/" + idA, idA, "recruiter", 403},
		{"recruiter adds recruiter", "POST", "/companies/" + idA + "/recruiters", idA, "recruiter", 403},
		{"recruiter removes member", "DELETE", "/companies/" + idA + "/members/" + idB, idA, "recruiter", 403},
		{"no pool", "POST", "/companies/" + idA + "/recruiters", idA, "admin", 503},
		{"malformed company", "PATCH", "/companies/nope", idA, "admin", 404},
		{"malformed member", "DELETE", "/companies/" + idA + "/members/nope", idA, "admin", 404},
		{"malformed test", "GET", "/assessments/nope/attempts", idA, "admin", 404},
		{"malformed section", "DELETE", "/assessments/" + idA + "/sections/nope", idA, "admin", 404},
		{"malformed shortlist", "GET", "/shortlists/nope", idA, "admin", 404},
		{"malformed attempt", "PATCH", "/shortlists/" + idA + "/entries/nope", idA, "admin", 404},
		{"malformed filter", "GET", "/assessments?companyId=nope", idA, "admin", 404},
	} {
		if got, _ := recruiterCall(h, tc.method, "/api/recruiter"+tc.path, tc.uid, tc.role, `{}`); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}

	// The id checked by guard and the caller's role both reach the service.
	path := "/api/recruiter/assessments/" + idA + "/sections/" + idB + "/questions"
	if code, _ := recruiterCall(h, "PUT", path, idA, "recruiter", `{"questions":[]}`); code != 200 ||
		stub.section.AssessmentId != idA || stub.section.SectionId != idB || stub.section.ActorRole != "recruiter" {
		t.Errorf("set questions: %d %+v", code, stub.section)
	}
	// A recruiter's list is always limited to their own companies.
	_, _ = recruiterCall(h, "GET", "/api/recruiter/assessments?page=2&pageSize=500", idA, "recruiter", "")
	if stub.list.MemberId != idA || stub.list.Page != 2 || stub.list.PageSize != 500 {
		t.Errorf("recruiter list: %+v", stub.list)
	}
	_, _ = recruiterCall(h, "GET", "/api/recruiter/assessments", idA, "admin", "")
	if stub.list.MemberId != "" {
		t.Errorf("admin list: %+v", stub.list)
	}

	// NaN and Inf parse as floats but cannot be sent on as JSON.
	for in, want := range map[string]float64{"NaN": 0, "Inf": 0, "-Infinity": 0, "1e999": 0, "abc": 0, "12.5": 12.5} {
		if code, _ := recruiterCall(h, "GET", "/api/recruiter/assessments/"+idA+"/attempts?minScore="+in, idA, "admin", ""); code != 200 || stub.attempts.MinScore != want {
			t.Errorf("minScore=%s: %d, sent %v, want %v", in, code, stub.attempts.MinScore, want)
		}
	}

	stub.createErr = status.Error(codes.AlreadyExists, "taken")
	if code, body := recruiterCall(h, "POST", "/api/recruiter/companies", idA, "admin", `{"name":"x"}`); code != 409 || body["code"] != "company_exists" || body["error"] != "taken" {
		t.Errorf("name clash: %d %v", code, body)
	}
	stub.createErr = status.Error(codes.InvalidArgument, "company name is required")
	if code, _ := recruiterCall(h, "POST", "/api/recruiter/companies", idA, "admin", `{}`); code != 400 {
		t.Errorf("invalid name: %d", code)
	}
	stub.createErr = status.Error(codes.Internal, "ERROR: raw text (SQLSTATE XX000)")
	if code, body := recruiterCall(h, "POST", "/api/recruiter/companies", idA, "admin", `{}`); code != 500 || body["error"] != "could not create company" {
		t.Errorf("internal error: %d %v", code, body)
	}
}

// Both checks come before the database, so no pool is needed.
func TestAdminUserBadInput(t *testing.T) {
	h := &AdminHandler{Log: zap.NewNop()}
	for _, tc := range []struct {
		method, id, body string
		want             int
	}{
		{"PATCH", "zz", `{"role":"student"}`, 404},
		{"DELETE", "zz", ``, 404},
		{"PATCH", idB, `{"name":"a\u0000b"}`, 400},
	} {
		if code, _ := recruiterCall(h, tc.method, "/api/admin/users/"+tc.id, idA, "admin", tc.body); code != tc.want {
			t.Errorf("%s %s: %d, want %d", tc.method, tc.id, code, tc.want)
		}
	}
}

func TestAddRecruiterNormalize(t *testing.T) {
	req := addRecruiterRequest{Email: "  Asha@Acme.COM ", Name: " Asha "}
	if err := req.normalize(); err != nil || req.Email != "asha@acme.com" || req.Name != "Asha" || req.Role != "recruiter" {
		t.Errorf("normalize: %+v %v", req, err)
	}
	for _, bad := range []addRecruiterRequest{
		{Email: ""}, {Email: "asha"}, {Email: "a@b.com\r\nBcc: x@y.com"}, {Email: "a@b.com,c@d.com"},
		{Email: "a@b.com", Name: "a\x00b"}, {Email: "a@b.com", Role: "admin"}, {Email: "a@b.com", Name: strings.Repeat("a", maxPersonName+1)},
	} {
		if err := bad.normalize(); err == nil || err.status != http.StatusBadRequest {
			t.Errorf("%+v: %v, want a 400", bad, err)
		}
	}
}

func TestRecruiterMessage(t *testing.T) {
	m := &userMailer{staffURL: "https://staff.test/login", loginURL: "https://students.test/login"}
	msg := string(m.recruiterMessage("Asha", "a@acme.com", "Acme", "s3cret"))
	for _, want := range []string{"Hi Asha,", "Acme", "https://staff.test/login", "Password:    s3cret"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "students.test") {
		t.Error("a recruiter must not be sent to the student portal")
	}
	m.staffURL = ""
	msg = string(m.recruiterMessage("", "a@acme.com", "Acme", ""))
	if strings.Contains(msg, "Login page") || strings.Contains(msg, "Password:") {
		t.Errorf("unset address and password must be left out:\n%s", msg)
	}
	if m.notifyRecruiter("", "a@acme.com", "Acme", "") || (*userMailer)(nil).notifyRecruiter("", "a@acme.com", "Acme", "") {
		t.Error("nothing is queued without SMTP")
	}
}
