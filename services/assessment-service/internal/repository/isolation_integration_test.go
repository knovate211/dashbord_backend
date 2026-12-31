//go:build integration

package repository

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	assessmentv1 "github.com/knovate211/proto/assessment/v1"
)

// These need a throwaway database with every service's migrations applied, in
// the order docker-compose.yml runs them. Never point them at real data.
//
// Run with: ASSESSMENT_DSN=postgres://... go test -tags integration ./internal/repository/

type fixture struct {
	*testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	repo *Repo
}

func newFixture(t *testing.T) *fixture {
	dsn := os.Getenv("ASSESSMENT_DSN")
	if dsn == "" {
		t.Skip("ASSESSMENT_DSN not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &fixture{T: t, ctx: context.Background(), pool: pool, repo: New(pool)}
}

// one runs a query that returns a single text value.
func (f *fixture) one(sql string, args ...any) string {
	f.Helper()
	var v string
	if err := f.pool.QueryRow(f.ctx, sql, args...).Scan(&v); err != nil {
		f.Fatalf("%s: %v", sql, err)
	}
	return v
}

func (f *fixture) user(name, role string) string {
	f.Helper()
	id := f.one(`INSERT INTO users (email, name, password, role)
		VALUES (gen_random_uuid()::text || '@it.test', $1, 'x', $2) RETURNING id::text`, name, role)
	f.Cleanup(func() { _, _ = f.pool.Exec(f.ctx, `DELETE FROM users WHERE id = $1`, id) })
	return id
}

func (f *fixture) company(name string) *assessmentv1.Company {
	f.Helper()
	c, err := f.repo.CreateCompany(f.ctx, &assessmentv1.CreateCompanyRequest{Name: name, Website: "https://it.test"})
	if err != nil {
		f.Fatalf("create company %q: %v", name, err)
	}
	f.Cleanup(func() { _, _ = f.pool.Exec(f.ctx, `DELETE FROM companies WHERE id = $1`, c.Id) })
	return c
}

func (f *fixture) unique(prefix string) string {
	return prefix + " " + f.one(`SELECT gen_random_uuid()::text`)
}

func (f *fixture) test(companyID, actor string) string {
	f.Helper()
	id, err := f.repo.CreateAssessment(f.ctx, &assessmentv1.CreateAssessmentRequest{ActorId: actor, Assessment: &assessmentv1.Assessment{
		CompanyId: companyID, Title: "Drive", Purpose: "hiring", DurationMinutes: 60, PassingMarks: 14}})
	if err != nil {
		f.Fatal(err)
	}
	return id
}

func (f *fixture) section(testID, title, kind string, order int32) string {
	f.Helper()
	id, err := f.repo.UpsertSection(f.ctx, &assessmentv1.UpsertSectionRequest{Section: &assessmentv1.Section{
		AssessmentId: testID, Title: title, Kind: kind, OrderIndex: order}})
	if err != nil {
		f.Fatal(err)
	}
	return id
}

func (f *fixture) problem(private bool, owner string) string {
	f.Helper()
	id := f.one(`INSERT INTO problems (slug, title, difficulty, topic, statement, is_private, owner_company_id)
		VALUES (gen_random_uuid()::text, 'P', 'Easy', 'Arrays', 's', $1, NULLIF($2, '')::uuid) RETURNING id::text`, private, owner)
	f.Cleanup(func() { _, _ = f.pool.Exec(f.ctx, `DELETE FROM problems WHERE id = $1`, id) })
	return id
}

// attempt adds a finished attempt that took the given seconds.
func (f *fixture) attempt(testID, userID, status string, score float64, secs int, scores string) string {
	f.Helper()
	return f.one(`INSERT INTO attempts (assessment_id, user_id, status, seed, started_at, expires_at, submitted_at, score, max_score, section_scores)
		VALUES ($1, $2, $3, 1, '2026-01-01T10:00:00Z', '2026-01-01T11:00:00Z',
		        CASE WHEN $3 = 'in_progress' THEN NULL ELSE timestamptz '2026-01-01T10:00:00Z' + make_interval(secs => $5) END,
		        $4, 25, $6::jsonb) RETURNING id::text`, testID, userID, status, score, secs, scores)
}

func TestCompaniesFlow(t *testing.T) {
	f := newFixture(t)
	name := f.unique("Acme")
	a := f.company(name)
	b := f.company(strings.Replace(name, " ", " & ", 1)) // different name, same slug base
	if a.Slug == "" || b.Slug != a.Slug+"-2" {
		t.Fatalf("slugs %q and %q", a.Slug, b.Slug)
	}
	x, y := f.company(f.unique("x")[:1]+"न"+f.one(`SELECT translate(gen_random_uuid()::text, '0123456789abcdef-', 'अआइईउऊएऐओऔकखगघचछज')`)),
		f.company(f.one(`SELECT translate(gen_random_uuid()::text, '0123456789abcdef-', 'अआइईउऊएऐओऔकखगघचछज')`))
	if x.Slug == "" || !strings.HasPrefix(y.Slug, "company") {
		t.Fatalf("non-Latin slugs %q and %q", x.Slug, y.Slug)
	}

	if _, err := f.repo.CreateCompany(f.ctx, &assessmentv1.CreateCompanyRequest{Name: " "}); !errors.Is(err, ErrInvalid) {
		t.Errorf("empty name: %v", err)
	}
	if _, err := f.repo.CreateCompany(f.ctx, &assessmentv1.CreateCompanyRequest{Name: strings.ToUpper(name)}); !errors.Is(err, ErrConflict) {
		t.Errorf("same name in capitals: %v", err)
	}

	renamed, none := name+" Renamed", ""
	got, err := f.repo.UpdateCompany(f.ctx, &assessmentv1.UpdateCompanyRequest{Id: a.Id, Name: &renamed})
	if err != nil || got.Name != renamed || got.Slug != a.Slug || got.Website != "https://it.test" {
		t.Errorf("rename: %+v, %v", got, err)
	}
	upper := strings.ToUpper(renamed) // its own name in another case is not a clash
	if _, err := f.repo.UpdateCompany(f.ctx, &assessmentv1.UpdateCompanyRequest{Id: a.Id, Name: &upper}); err != nil {
		t.Errorf("recase own name: %v", err)
	}
	if got, err := f.repo.UpdateCompany(f.ctx, &assessmentv1.UpdateCompanyRequest{Id: a.Id, Website: &none}); err != nil || got.Website != "" {
		t.Errorf("clear website: %+v, %v", got, err)
	}
	if _, err := f.repo.UpdateCompany(f.ctx, &assessmentv1.UpdateCompanyRequest{Id: a.Id, Name: &b.Name}); !errors.Is(err, ErrConflict) {
		t.Errorf("rename onto another company: %v", err)
	}
	if _, err := f.repo.UpdateCompany(f.ctx, &assessmentv1.UpdateCompanyRequest{Id: "nope"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("malformed id: %v", err)
	}
}

func TestMembership(t *testing.T) {
	f := newFixture(t)
	c := f.company(f.unique("Members"))
	rec, student := f.user("R", "recruiter"), f.user("S", "student")
	testID := f.test(c.Id, rec)

	add := func(company, user, role string) error {
		return f.repo.AddCompanyMember(f.ctx, &assessmentv1.AddCompanyMemberRequest{CompanyId: company, UserId: user, Role: role})
	}
	if err := add(c.Id, student, "recruiter"); !errors.Is(err, ErrConflict) {
		t.Errorf("student as member: %v", err)
	}
	if err := add(c.Id, "00000000-0000-0000-0000-000000000001", "recruiter"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown user: %v", err)
	}
	if err := add("00000000-0000-0000-0000-000000000001", rec, "recruiter"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown company: %v", err)
	}
	if err := add(c.Id, rec, "boss"); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad role: %v", err)
	}
	if err := add(c.Id, rec, "owner"); err != nil {
		t.Fatal(err)
	}

	allowed := func() bool {
		r, err := f.repo.Authorize(f.ctx, &assessmentv1.AuthorizeRequest{UserId: rec, Role: "recruiter", AssessmentId: testID})
		if err != nil {
			t.Fatal(err)
		}
		return r.Allowed
	}
	list := func() int32 {
		r, err := f.repo.ListAssessments(f.ctx, &assessmentv1.ListAssessmentsRequest{MemberId: rec})
		if err != nil {
			t.Fatal(err)
		}
		return r.Total
	}
	if !allowed() || list() != 1 {
		t.Fatal("a member must reach the company's test")
	}
	remove := &assessmentv1.RemoveCompanyMemberRequest{CompanyId: c.Id, UserId: rec}
	if err := f.repo.RemoveCompanyMember(f.ctx, remove); err != nil {
		t.Fatal(err)
	}
	if allowed() || list() != 0 {
		t.Error("the same user id must be refused right after removal")
	}
	if err := f.repo.RemoveCompanyMember(f.ctx, remove); !errors.Is(err, ErrNotFound) {
		t.Errorf("second removal: %v", err)
	}
}

func TestSectionsStayInsideTheirTest(t *testing.T) {
	f := newFixture(t)
	actor := f.user("R", "recruiter")
	a, b := f.company(f.unique("A")), f.company(f.unique("B"))
	testA, testB := f.test(a.Id, actor), f.test(b.Id, actor)
	secA, secB := f.section(testA, "Code A", "coding", 0), f.section(testB, "Code B", "coding", 0)

	public, own, foreign, unowned := f.problem(false, ""), f.problem(true, a.Id), f.problem(true, b.Id), f.problem(true, "")
	set := func(test, section, role string, ids ...string) error {
		req := &assessmentv1.SetSectionQuestionsRequest{AssessmentId: test, SectionId: section, ActorRole: role}
		for _, id := range ids {
			req.Questions = append(req.Questions, &assessmentv1.SectionQuestion{ProblemId: id, Marks: 5})
		}
		return f.repo.SetSectionQuestions(f.ctx, req)
	}
	if err := set(testB, secB, "admin", foreign); err != nil {
		t.Fatal(err)
	}
	snapshot := func() string {
		return f.one(`SELECT s.title || '|' || COALESCE(string_agg(q.problem_id::text, ','), '')
			FROM assessment_sections s LEFT JOIN section_questions q ON q.section_id = s.id WHERE s.id = $1 GROUP BY s.title`, secB)
	}
	before := snapshot()

	// Company B's section, reached through company A's test.
	_, err := f.repo.UpsertSection(f.ctx, &assessmentv1.UpsertSectionRequest{Section: &assessmentv1.Section{
		Id: secB, AssessmentId: testA, Title: "Stolen", Kind: "coding"}})
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("save: %v", err)
	}
	if err := f.repo.DeleteSection(f.ctx, testA, secB); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete: %v", err)
	}
	if err := set(testA, secB, "recruiter", public); !errors.Is(err, ErrNotFound) {
		t.Errorf("set questions: %v", err)
	}
	if after := snapshot(); after != before {
		t.Errorf("company B's section changed: %q -> %q", before, after)
	}

	// Private problems.
	if err := set(testA, secA, "recruiter", public, own); err != nil {
		t.Errorf("public and own problems: %v", err)
	}
	for name, id := range map[string]string{"foreign": foreign, "unowned": unowned, "unknown": "00000000-0000-0000-0000-000000000001"} {
		if err := set(testA, secA, "recruiter", public, id); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s problem: %v", name, err)
		}
	}
	if err := set(testA, secA, "", unowned); !errors.Is(err, ErrInvalid) {
		t.Errorf("no role must not count as admin: %v", err)
	}
	if err := set(testA, secA, "admin", unowned, foreign); err != nil {
		t.Errorf("admin: %v", err)
	}
	if err := set(testA, secA, "recruiter", foreign, unowned, public); err != nil {
		t.Errorf("re-saving admin-attached problems: %v", err)
	}
	// Moving one to another section of the same test is still the same test.
	if err := set(testA, f.section(testA, "More", "coding", 1), "recruiter", unowned); err != nil {
		t.Errorf("same test, other section: %v", err)
	}

	// Another company's bank question.
	mcq := f.one(`INSERT INTO mcq_questions (company_id, body) VALUES ($1, 'q') RETURNING id::text`, b.Id)
	quiz := f.section(testA, "Quiz", "mcq", 2)
	err = f.repo.SetSectionQuestions(f.ctx, &assessmentv1.SetSectionQuestionsRequest{AssessmentId: testA, SectionId: quiz,
		ActorRole: "recruiter", Questions: []*assessmentv1.SectionQuestion{{McqQuestionId: mcq}}})
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("another company's MCQ: %v", err)
	}
	if err := f.repo.DeleteSection(f.ctx, testA, secA); err != nil {
		t.Errorf("deleting an own section: %v", err)
	}
}

func TestResultsShortlistsAndExport(t *testing.T) {
	f := newFixture(t)
	actor := f.user("R", "recruiter")
	a, b := f.company(f.unique("A")), f.company(f.unique("B"))
	testA, testB := f.test(a.Id, actor), f.test(b.Id, actor)
	quiz, code := f.section(testA, "Quiz", "mcq", 0), f.section(testA, "=Code", "coding", 1)

	// 60 submitted attempts with many equal scores, plus one still running.
	for i := 0; i < 60; i++ {
		name := fmt.Sprintf("Cand %02d", i)
		if i == 0 {
			name = "=cmd()"
		}
		score := float64(20 - i%4)
		f.attempt(testA, f.user(name, "candidate"), "evaluated", score, 600+i*60,
			fmt.Sprintf(`{"%s": %d, "%s": %v}`, quiz, i%4, code, score))
	}
	f.attempt(testA, f.user("Running", "candidate"), "in_progress", 0, 0, `{}`)

	seen := map[string]bool{}
	var stats assessmentv1.AttemptTimeStats
	for page := int32(1); page <= 4; page++ {
		r, err := f.repo.ListAttempts(f.ctx, &assessmentv1.ListAttemptsRequest{AssessmentId: testA, Page: page, PageSize: 20})
		if err != nil {
			t.Fatal(err)
		}
		if r.Total != 61 {
			t.Fatalf("total %d", r.Total)
		}
		for _, s := range r.Attempts {
			if seen[s.Id] {
				t.Errorf("attempt %s repeated", s.Id)
			}
			seen[s.Id] = true
		}
		stats = *r.TimeStats
	}
	if len(seen) != 61 {
		t.Errorf("paged through %d of 61", len(seen))
	}
	// 600 … 4140 seconds; the limit is 3600, so 3585 and over timed out (i >= 50).
	if want := (assessmentv1.AttemptTimeStats{Count: 60, AvgSeconds: 2370, MinSeconds: 600, MaxSeconds: 4140, TimedOut: 10}); stats != want {
		t.Errorf("time stats %+v, want %+v", stats, want)
	}
	r, err := f.repo.ListAttempts(f.ctx, &assessmentv1.ListAttemptsRequest{AssessmentId: testA, MinScore: 20, Status: "evaluated", Search: "cand"})
	if err != nil || r.Total != 14 || *r.TimeStats != stats {
		t.Errorf("filtered: total %d stats %+v err %v", r.Total, r.TimeStats, err)
	}
	// Wildcards in the search box are ordinary characters.
	for search, want := range map[string]int32{"%": 0, "_": 0, "c_nd": 0, `\`: 0, "=cmd()": 1} {
		if r, err := f.repo.ListAttempts(f.ctx, &assessmentv1.ListAttemptsRequest{AssessmentId: testA, Search: search}); err != nil || r.Total != want {
			t.Errorf("search %q: %+v %v, want %d", search, r, err, want)
		}
	}
	if _, err := f.repo.ListAttempts(f.ctx, &assessmentv1.ListAttemptsRequest{AssessmentId: testA, Search: "\x00"}); !IsUnstorableText(err) {
		t.Errorf("null character in search: %v", err)
	}
	empty, err := f.repo.ListAttempts(f.ctx, &assessmentv1.ListAttemptsRequest{AssessmentId: testB})
	if err != nil || *empty.TimeStats != (assessmentv1.AttemptTimeStats{}) {
		t.Errorf("empty test: %+v %v", empty, err)
	}

	save := func(test, name string, c *assessmentv1.ShortlistCriteria) *assessmentv1.Shortlist {
		s, err := f.repo.ComputeShortlist(f.ctx, &assessmentv1.ComputeShortlistRequest{AssessmentId: test, ActorId: actor, Name: name, Criteria: c, Save: true})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	first := save(testA, "Round 1", &assessmentv1.ShortlistCriteria{TopN: 5})
	second := save(testA, "Round 2", &assessmentv1.ShortlistCriteria{TopN: 3})
	cut := save(testA, "Cut", &assessmentv1.ShortlistCriteria{SectionCutoffs: map[string]float64{quiz: 3}})
	if cut.Total != 15 {
		t.Errorf("section cutoff kept %d, want 15", cut.Total)
	}
	_, _ = f.pool.Exec(f.ctx, `DELETE FROM shortlists WHERE id = $1`, cut.Id)

	top := first.Entries[0].AttemptId
	decide := func(list, attempt, decision string) error {
		return f.repo.SetCandidateDecision(f.ctx, &assessmentv1.SetCandidateDecisionRequest{ShortlistId: list, AttemptId: attempt, Decision: decision, Notes: "n"})
	}
	if err := decide(first.Id, top, "rejected"); err != nil {
		t.Fatal(err)
	}
	if err := decide(second.Id, top, "hired"); err != nil {
		t.Fatal(err)
	}
	if err := decide(first.Id, top, "maybe"); !errors.Is(err, ErrInvalid) {
		t.Errorf("bad decision: %v", err)
	}
	if err := decide(first.Id, "nope", "hired"); !errors.Is(err, ErrNotFound) {
		t.Errorf("bad attempt id: %v", err)
	}
	if s, err := f.repo.AttemptSummary(f.ctx, top); err != nil || s.Decision != "hired" {
		t.Errorf("decision must come from the newest shortlist: %+v %v", s, err)
	}

	export := func(test, list string) ([][]string, error) {
		r, err := f.repo.ExportResults(f.ctx, &assessmentv1.ExportResultsRequest{AssessmentId: test, ShortlistId: list})
		if err != nil {
			return nil, err
		}
		return csv.NewReader(strings.NewReader(r.Csv)).ReadAll()
	}
	rows, err := export(testA, first.Id)
	if err != nil || len(rows) != 6 {
		t.Fatalf("shortlist export: %d rows, %v", len(rows), err)
	}
	if h := rows[0]; len(h) != 15 || h[0] != "Rank" || h[12] != "Time taken (min)" || h[13] != "Quiz (marks)" || h[14] != "'=Code (marks)" {
		t.Errorf("header %q", h)
	}
	for i, e := range first.Entries {
		if rows[i+1][0] != fmt.Sprint(i+1) || rows[i+1][2] != e.UserEmail {
			t.Errorf("row %d is %q, want %s", i+1, rows[i+1], e.UserEmail)
		}
	}
	if rows[1][9] != "rejected" {
		t.Errorf("decision %q, want this shortlist's own", rows[1][9])
	}
	all, err := export(testA, "")
	if err != nil || len(all) != 62 {
		t.Fatalf("full export: %d rows, %v", len(all), err)
	}
	escaped := false
	for _, row := range all {
		escaped = escaped || row[1] == "'=cmd()"
	}
	if !escaped {
		t.Error("a formula-like name was not escaped")
	}

	// Company B's shortlist through company A's test.
	f.attempt(testB, f.user("Secret", "candidate"), "evaluated", 9, 60, `{}`)
	foreign := save(testB, "Theirs", nil)
	for _, id := range []string{foreign.Id, "nope"} {
		if rows, err := export(testA, id); !errors.Is(err, ErrNotFound) || rows != nil {
			t.Errorf("export with shortlist %s: %v", id, err)
		}
	}
}

func TestPassMark(t *testing.T) {
	f := newFixture(t)
	id := f.test("", f.user("A", "admin"))
	update := func(a *assessmentv1.Assessment) error {
		a.Id = id
		return f.repo.UpdateAssessment(f.ctx, &assessmentv1.UpdateAssessmentRequest{Assessment: a})
	}
	state := func() string {
		return f.one(`SELECT title || '|' || duration_minutes || '|' || passing_marks FROM assessments WHERE id = $1`, id)
	}
	if err := update(&assessmentv1.Assessment{Proctoring: &assessmentv1.Proctoring{}}); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != "Drive|60|14" {
		t.Errorf("after a proctoring-only patch: %s", got)
	}
	if err := update(&assessmentv1.Assessment{Title: "Drive", PassingMarks: 0}); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != "Drive|60|0" {
		t.Errorf("after setting 0: %s", got)
	}
	if err := update(&assessmentv1.Assessment{Title: "Drive", PassingMarks: -1}); !errors.Is(err, ErrInvalid) {
		t.Errorf("negative: %v", err)
	}
}

func TestListsAreCompleteAndStable(t *testing.T) {
	f := newFixture(t)
	c := f.company(f.unique("Big"))
	rec := f.user("R", "recruiter")
	for _, sql := range []string{
		`INSERT INTO assessments (company_id, title, created_by, created_at) SELECT $1, 'T' || g, $2, '2026-01-01' FROM generate_series(1, 230) g`,
		`INSERT INTO mcq_questions (company_id, body, created_by, created_at) SELECT $1, 'Q' || g, $2, '2026-01-01' FROM generate_series(1, 230) g`,
		`INSERT INTO company_members (company_id, user_id) VALUES ($1, $2)`,
	} {
		if _, err := f.pool.Exec(f.ctx, sql, c.Id, rec); err != nil {
			t.Fatal(err)
		}
	}
	tests, questions := map[string]bool{}, map[string]bool{}
	for page := int32(1); page <= 2; page++ {
		r, err := f.repo.ListAssessments(f.ctx, &assessmentv1.ListAssessmentsRequest{MemberId: rec, Page: page, PageSize: 500})
		if err != nil || r.Total != 230 {
			t.Fatalf("tests: %v", err)
		}
		for _, a := range r.Assessments {
			tests[a.Id] = true
		}
		q, err := f.repo.ListMcqQuestions(f.ctx, &assessmentv1.ListMcqQuestionsRequest{CompanyId: c.Id, Search: "Q", Page: page, PageSize: 500})
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range q.Questions {
			if m.CompanyId == c.Id {
				questions[m.Id] = true
			}
		}
	}
	if len(tests) != 230 || len(questions) != 230 {
		t.Errorf("saw %d tests and %d questions of 230", len(tests), len(questions))
	}
}
