package repository

import (
	"errors"
	"strings"
	"testing"

	assessmentv1 "github.com/knovate211/proto/assessment/v1"
)

func TestClampPage(t *testing.T) {
	for _, tc := range []struct{ page, size, wantPage, wantSize, wantOffset int32 }{
		{1, 50, 1, 50, 0},
		{3, 20, 3, 20, 40},
		{0, 0, 1, 50, 0},
		{-4, -1, 1, 50, 0},
		{1, 200, 1, 200, 0},
		{2, 500, 2, 200, 200}, // capped, not dropped back to 50
	} {
		p, s, o := clampPage(tc.page, tc.size)
		if p != tc.wantPage || s != tc.wantSize || o != tc.wantOffset {
			t.Errorf("clampPage(%d, %d) = %d, %d, %d", tc.page, tc.size, p, s, o)
		}
	}
	if _, _, o := clampPage(2_000_000_000, 200); o < 0 {
		t.Errorf("offset overflowed: %d", o)
	}
}

func TestOrderClauseIsStable(t *testing.T) {
	for _, key := range []string{"", "score", "submitted_at", "integrity", "name", "1; DROP TABLE x"} {
		got := orderClause(key, "asc")
		if !strings.HasSuffix(got, ", at.id") || strings.Contains(got, "DROP") {
			t.Errorf("orderClause(%q) = %q", key, got)
		}
	}
}

func TestCsvSafe(t *testing.T) {
	for in, want := range map[string]string{
		"=HYPERLINK(1)": "'=HYPERLINK(1)", "+1": "'+1", "-2": "'-2", "@x": "'@x", "Asha": "Asha", "": "", "a=b": "a=b",
	} {
		if got := csvSafe(in); got != want {
			t.Errorf("csvSafe(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLikeLiteral(t *testing.T) {
	for in, want := range map[string]string{
		"asha": "asha", "%": `\%`, "a_b@x.com": `a\_b@x.com`, `c:\d`: `c:\\d`,
	} {
		if got := likeLiteral(in); got != want {
			t.Errorf("likeLiteral(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSectionMarks(t *testing.T) {
	s := &assessmentv1.AttemptSummary{
		SectionScores: map[string]float64{"a": -1.5},
		SectionMax:    map[string]float64{"a": 10, "b": 5},
	}
	for id, want := range map[string]string{"a": "-1.50", "b": "0.00", "added-later": ""} {
		if got := sectionMarks(s, id); got != want {
			t.Errorf("sectionMarks(%s) = %q, want %q", id, got, want)
		}
	}
}

func TestValidateCriteria(t *testing.T) {
	good := &assessmentv1.ShortlistCriteria{MinScorePercent: 100, MinIntegrity: 100, TopN: 5,
		SectionCutoffs: map[string]float64{"a": 0}}
	if err := validateCriteria(good); err != nil {
		t.Errorf("valid criteria refused: %v", err)
	}
	for name, c := range map[string]*assessmentv1.ShortlistCriteria{
		"negative score":     {MinScorePercent: -1},
		"score over 100":     {MinScorePercent: 101},
		"negative integrity": {MinIntegrity: -1},
		"integrity over 100": {MinIntegrity: 100.5},
		"negative top n":     {TopN: -1},
		"negative cutoff":    {SectionCutoffs: map[string]float64{"a": -1}},
	} {
		if err := validateCriteria(c); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
}

func TestValidateDecision(t *testing.T) {
	for _, d := range []string{"shortlisted", "on_hold", "rejected", "hired"} {
		if err := validateDecision(d, strings.Repeat("न", maxDecisionNotes)); err != nil {
			t.Errorf("%s refused: %v", d, err)
		}
	}
	for _, d := range []string{"", "Hired", "maybe"} {
		if err := validateDecision(d, ""); !errors.Is(err, ErrInvalid) {
			t.Errorf("decision %q: err = %v, want ErrInvalid", d, err)
		}
	}
	if err := validateDecision("hired", strings.Repeat("a", maxDecisionNotes+1)); !errors.Is(err, ErrInvalid) {
		t.Errorf("long notes: err = %v, want ErrInvalid", err)
	}
}

func TestSectionQuestionIDs(t *testing.T) {
	const id = "9f5eff97-b742-4b81-8c0b-0721ba683018"
	mcq := &assessmentv1.SectionQuestion{McqQuestionId: id}
	problem := &assessmentv1.SectionQuestion{ProblemId: id}
	both := &assessmentv1.SectionQuestion{McqQuestionId: id, ProblemId: id}
	bad := &assessmentv1.SectionQuestion{ProblemId: "two-sum"}
	for _, tc := range []struct {
		kind string
		q    *assessmentv1.SectionQuestion
		ok   bool
	}{
		{"mcq", mcq, true}, {"descriptive", mcq, true}, {"coding", problem, true},
		{"mcq", problem, false}, {"coding", mcq, false}, {"coding", both, false},
		{"mcq", both, false}, {"coding", bad, false}, {"mcq", nil, false},
	} {
		_, _, err := sectionQuestionIDs(tc.kind, []*assessmentv1.SectionQuestion{tc.q})
		if (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("%s with %+v: err = %v", tc.kind, tc.q, err)
		}
	}
}
