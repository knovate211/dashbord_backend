//go:build integration

package resolvers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	pkgauth "github.com/knovate211/pkg/auth"
)

// These need a throwaway database with every service's migrations applied, in
// the order docker-compose.yml runs them. Never point them at real data, and
// leave SMTP_HOST unset.
//
// Run with: GATEWAY_DSN=postgres://... go test -tags integration -run 'TestAccounts' ./graph/resolvers/

type accountsDB struct {
	*testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	tag  string // keeps this run's addresses apart from any other's
}

func newAccountsDB(t *testing.T) *accountsDB {
	dsn := os.Getenv("GATEWAY_DSN")
	if dsn == "" {
		t.Skip("GATEWAY_DSN not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	d := &accountsDB{T: t, ctx: context.Background(), pool: pool, tag: fmt.Sprintf("t%d", time.Now().UnixNano())}
	t.Cleanup(func() {
		_, _ = pool.Exec(d.ctx, `DELETE FROM users WHERE lower(email) LIKE '%@' || $1 || '.test'`, d.tag)
		_, _ = pool.Exec(d.ctx, `DELETE FROM companies WHERE slug LIKE $1 || '%'`, d.tag)
		pool.Close()
	})
	return d
}

func (d *accountsDB) email(name string) string { return name + "@" + d.tag + ".test" }

func (d *accountsDB) one(sql string, args ...any) string {
	d.Helper()
	var v string
	if err := d.pool.QueryRow(d.ctx, sql, args...).Scan(&v); err != nil {
		d.Fatalf("%s: %v", sql, err)
	}
	return v
}

func (d *accountsDB) user(name, role string) string {
	d.Helper()
	return d.one(`INSERT INTO users (email, name, password, role) VALUES ($1, 'Old Name', 'old-hash', $2) RETURNING id::text`, d.email(name), role)
}

func (d *accountsDB) company(suffix string) string {
	d.Helper()
	return d.one(`INSERT INTO companies (name, slug) VALUES ($1, $1) RETURNING id::text`, d.tag+suffix)
}

// row is a user as "name|password|role|phone".
func (d *accountsDB) row(id string) string {
	d.Helper()
	return d.one(`SELECT u.name || '|' || u.password || '|' || u.role || '|' || COALESCE(p.phone, '')
		FROM users u LEFT JOIN user_profiles p ON p.user_id = u.id WHERE u.id = $1::uuid`, id)
}

func (d *accountsDB) memberships(id string) string {
	d.Helper()
	return d.one(`SELECT COUNT(*)::text FROM company_members WHERE user_id = $1::uuid`, id)
}

func (d *accountsDB) join(company string, users ...string) {
	d.Helper()
	for _, u := range users {
		if _, err := d.pool.Exec(d.ctx, `INSERT INTO company_members (company_id, user_id) VALUES ($1::uuid, $2::uuid)`, company, u); err != nil {
			d.Fatal(err)
		}
	}
}

func (d *accountsDB) passwordWorks(id, password string) bool {
	d.Helper()
	ok, _ := pkgauth.CheckPassword(d.one(`SELECT password FROM users WHERE id = $1::uuid`, id), password)
	return ok
}

func TestAccountsAddRecruiter(t *testing.T) {
	d := newAccountsDB(t)
	h := &RecruiterHandler{Pool: d.pool, Log: zap.NewNop()}
	admin, company := d.user("boss", "admin"), d.company("")
	add := func(body string) (int, map[string]any) {
		return recruiterCall(h, "POST", "/api/recruiter/companies/"+company+"/recruiters", admin, "admin", body)
	}

	// New account.
	code, body := add(`{"email":"` + d.email("New") + `"}`)
	if code != 400 || body["code"] != "name_required" {
		t.Errorf("no name: %d %v", code, body)
	}
	code, body = add(`{"email":" ` + strings.ToUpper(d.email("new")) + `","name":"Asha","role":"owner"}`)
	password, _ := body["temporary_password"].(string)
	id, _ := body["user_id"].(string)
	if code != 200 || password == "" || body["account_created"] != true || body["role"] != "owner" || body["email"] != d.email("new") || body["emailed"] != false {
		t.Fatalf("new recruiter: %d", code)
	}
	if !d.passwordWorks(id, password) || d.memberships(id) != "1" {
		t.Error("the returned password must work and the membership must exist")
	}
	audit := d.one(`SELECT string_agg(action || detail::text, ';') FROM admin_audit_log WHERE target_id = $1`, id)
	if strings.Count(audit, "company.member_added") != 1 || strings.Contains(audit, password) || !strings.Contains(audit, `"account_created": true`) {
		t.Error("expected one audit row, without the password")
	}
	// Again: only the member role changes, and no password is shown.
	code, body = add(`{"email":"` + d.email("new") + `"}`)
	if code != 200 || body["temporary_password"] != nil || body["account_created"] != false || body["role"] != "recruiter" || !d.passwordWorks(id, password) {
		t.Errorf("second add: %d", code)
	}

	// Student: refused until confirmed; the password stays.
	student := d.user("Student", "student") // stored with a capital
	before := d.row(student)
	code, body = add(`{"email":"` + d.email("student") + `"}`)
	if code != 409 || body["code"] != "role_change_needed" || body["current_role"] != "student" || d.row(student) != before || d.memberships(student) != "0" {
		t.Errorf("unconfirmed student: %d %v", code, body)
	}
	code, body = add(`{"email":"` + d.email("student") + `","confirm_role_change":true}`)
	if code != 200 || body["role_changed"] != true || body["temporary_password"] != nil || d.row(student) != "Old Name|old-hash|recruiter|" || d.memberships(student) != "1" {
		t.Errorf("confirmed student: %d %s", code, d.row(student))
	}

	// Candidate: confirmation also gives a password, and an address that works
	// with the exact-match login.
	cand := d.user("Cand", "candidate")
	code, body = add(`{"email":"` + d.email("cand") + `","confirm_role_change":true}`)
	password, _ = body["temporary_password"].(string)
	if code != 200 || password == "" || !d.passwordWorks(cand, password) || d.one(`SELECT email FROM users WHERE id = $1::uuid`, cand) != d.email("cand") {
		t.Errorf("confirmed candidate: %d", code)
	}

	// An admin joins without losing anything; college staff never do.
	other := d.user("other", "admin")
	before = d.row(other)
	if code, _ = add(`{"email":"` + d.email("other") + `"}`); code != 200 || d.row(other) != before {
		t.Errorf("admin: %d %s", code, d.row(other))
	}
	tpo := d.user("tpo", "tpo")
	code, body = add(`{"email":"` + d.email("tpo") + `","confirm_role_change":true}`)
	if code != 409 || body["code"] != "role_not_allowed" || d.memberships(tpo) != "0" {
		t.Errorf("tpo: %d %v", code, body)
	}

	if code, _ = recruiterCall(h, "POST", "/api/recruiter/companies/"+idA+"/recruiters", admin, "admin", `{"email":"`+d.email("x")+`","name":"X"}`); code != 404 {
		t.Errorf("unknown company: %d", code)
	}

	// The same new address twice at once: one account, both calls succeed.
	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			codes[i], _ = add(`{"email":"` + d.email("race") + `","name":"Race"}`)
		}(i)
	}
	wg.Wait()
	for _, c := range codes {
		if c != http.StatusOK {
			t.Errorf("concurrent adds: %v", codes)
			break
		}
	}
}

func TestAccountsMembershipCleanup(t *testing.T) {
	d := newAccountsDB(t)
	h := &AdminHandler{Pool: d.pool, Log: zap.NewNop()}
	admin, company := d.user("boss", "admin"), d.company("")
	call := func(method, path, body string) (int, map[string]any) {
		return recruiterCall(h, method, "/api/admin"+path, admin, "admin", body)
	}

	single, gone, kept := d.user("single", "recruiter"), d.user("gone", "recruiter"), d.user("kept", "recruiter")
	d.join(company, single, gone, kept)
	if code, _ := call("PATCH", "/users/"+kept, `{"name":"Still here"}`); code != 200 || d.memberships(kept) != "1" {
		t.Errorf("rename must keep the membership: %d", code)
	}
	if code, _ := call("PATCH", "/users/"+single, `{"role":"student"}`); code != 200 || d.memberships(single) != "0" {
		t.Errorf("demote: %d", code)
	}
	if code, _ := call("DELETE", "/users/"+gone, ``); code != 200 || d.memberships(gone) != "0" {
		t.Errorf("delete: %d", code)
	}

	b1, b2, cand := d.user("b1", "recruiter"), d.user("b2", "recruiter"), d.user("cand", "candidate")
	d.join(company, b1, b2, cand)
	bulk := func(action, role string, ids ...string) (int, map[string]any) {
		raw, _ := json.Marshal(map[string]any{"ids": ids, "action": action, "role": role})
		return call("POST", "/users/bulk", string(raw))
	}
	if code, _ := bulk("set_role", "recruiter", b1); code != 200 || d.memberships(b1) != "1" {
		t.Errorf("bulk to recruiter must keep the membership: %d", code)
	}
	if code, body := bulk("set_role", "student", b1, cand); code != 200 || body["affected"] != 1.0 || d.memberships(b1) != "0" || d.memberships(cand) != "1" {
		t.Errorf("bulk demote: %d %v", code, body)
	}
	if code, body := bulk("delete", "", b2, cand); code != 200 || body["affected"] != 1.0 || d.memberships(b2) != "0" || d.memberships(cand) != "1" {
		t.Errorf("bulk delete: %d %v", code, body)
	}
	if d.memberships(kept) != "1" {
		t.Error("an account outside the selection lost its membership")
	}
}

func TestAccountsImport(t *testing.T) {
	d := newAccountsDB(t)
	h := &AdminHandler{Pool: d.pool, Log: zap.NewNop()}
	in := func(email, role string, courses ...string) importUserRow {
		return importUserRow{Email: email, Name: "New Name", Password: "import-pass", Role: role, Phone: "999", CourseIDs: courses}
	}
	run := func(rows ...importUserRow) []importRowResult { return h.bulkUpsertUsers(d.ctx, rows, true) }

	admin, recruiter, student := d.user("Admin", "admin"), d.user("rec", "recruiter"), d.user("stu", "student")
	applicant := d.user("Applicant", "applicant")
	res := run(
		in(d.email("ADMIN"), "student", "1"),
		in(d.email("rec"), "student"),
		importUserRow{Email: d.email("stu"), CourseIDs: []string{"1", "2"}}, // no name or password needed
		in(d.email("Fresh"), "", "genai"),
		in(d.email("applicant"), "student", "5"),
		in(d.email("weird"), "superuser"),
		importUserRow{Email: d.email("nameless")},
		in(d.email("fresh"), "admin"),
	)
	want := []importRowResult{
		{Email: d.email("admin"), Success: true, Message: importCourses},
		{Email: d.email("rec"), Success: true, Message: importNothing},
		{Email: d.email("stu"), Success: true, Message: importCourses},
		{Email: d.email("fresh"), Success: true, Message: importCreated, IsNewUser: true, PasswordApplied: true},
		{Email: d.email("applicant"), Success: true, Message: importActivated, PasswordApplied: true},
		{Email: d.email("weird"), Message: "role must be student, recruiter or admin"},
		{Email: d.email("nameless"), Message: "name and password are required for a new account"},
		{Email: d.email("fresh"), Success: true, Message: importNothing},
	}
	for i := range want {
		if res[i] != want[i] {
			t.Errorf("row %d: %+v, want %+v", i, res[i], want[i])
		}
	}
	for id, role := range map[string]string{admin: "admin", recruiter: "recruiter", student: "student"} {
		if got := d.row(id); got != "Old Name|old-hash|"+role+"|" {
			t.Errorf("existing %s changed: %s", role, got)
		}
	}
	courses := func(id string) string {
		return d.one(`SELECT COALESCE(string_agg(course_id, ',' ORDER BY course_id), '') FROM user_courses WHERE user_id = $1::uuid`, id)
	}
	if courses(admin) != "1" || courses(student) != "1,2" || courses(applicant) != "5" {
		t.Errorf("courses: %s / %s / %s", courses(admin), courses(student), courses(applicant))
	}
	if !d.passwordWorks(applicant, "import-pass") || !strings.HasSuffix(d.row(applicant), "|student|999") {
		t.Errorf("applicant not activated")
	}
	if d.one(`SELECT string_agg(email || role, ',') FROM users WHERE lower(email) = $1`, d.email("fresh")) != d.email("fresh")+"student" {
		t.Error("the new account must be one lower-case student")
	}

	// A course that cannot be saved is reported and leaves nothing behind.
	if res := run(in(d.email("halfway"), "student", "1", "bad-\xffid")); res[0].Success || res[0].PasswordApplied {
		t.Errorf("failed grant reported as %+v", res[0])
	}
	if d.one(`SELECT COUNT(*)::text FROM users WHERE email = $1`, d.email("halfway")) != "0" {
		t.Error("a failed row left an account behind")
	}

	// Of several spellings, the lower-case account is the one used.
	upper, lower := d.user("TWIN", "student"), d.user("twin", "student")
	run(in(d.email("Twin"), "", "3"))
	if courses(upper) != "" || courses(lower) != "3" {
		t.Errorf("twins: %q %q", courses(upper), courses(lower))
	}
}

func TestAccountsHiringLinkRefusesCollegeStaff(t *testing.T) {
	d := newAccountsDB(t)
	h, err := NewHiringHandler(d.ctx, d.pool, zap.NewNop(), "test-secret-test-secret-test-secret", "http://app.test")
	if err != nil {
		t.Fatal(err)
	}
	rec, company := d.user("rec", "recruiter"), d.company("")
	d.join(company, rec)
	test := d.one(`INSERT INTO assessments (company_id, title, purpose, status, created_by)
		VALUES ($1::uuid, 'Drive', 'hiring', 'published', $2::uuid) RETURNING id::text`, company, rec)
	d.user("tpo", "tpo")

	hiring := &hiringTest{ID: test, CompanyID: company, Status: "published"}
	if _, _, err := h.provision(d.ctx, hiring, rec, "T", d.email("tpo"), "", time.Now().Add(time.Hour)); err == nil || err.Error() != "this email belongs to a staff account" {
		t.Errorf("link for a tpo account: %v", err)
	}

	// Invited as a candidate, made college staff afterwards.
	_, raw, err := h.provision(d.ctx, hiring, rec, "C", d.email("cand"), "", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	claim := func() int {
		code, _ := recruiterCall(h, "POST", "/api/hiring/claim", "", "", `{"token":"`+raw+`"}`)
		return code
	}
	if code := claim(); code != 200 {
		t.Errorf("candidate claim: %d", code)
	}
	if _, err := d.pool.Exec(d.ctx, `UPDATE users SET role = 'tpo' WHERE email = $1`, d.email("cand")); err != nil {
		t.Fatal(err)
	}
	if code := claim(); code != 403 {
		t.Errorf("tpo claim: %d", code)
	}
}
