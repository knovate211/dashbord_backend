package resolvers

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

// AI-generated code: two signals for the integrity report.
//
//  1. Similarity to what a model writes. For each coding problem and language
//     we ask Gemini for a solution once, cache it in ai_reference_solutions,
//     and compare every candidate's answer to it with the same winnowing
//     fingerprints the candidate-vs-candidate check uses. Models answer a given
//     problem in a narrow band of ways, so a close match is worth a look.
//  2. Style tells. Habits chat models have and people writing under a timer
//     mostly do not: complexity notes, "Example usage" blocks, step-numbered
//     comments, markdown fences, typographic dashes and arrows.
//
// Neither proves anything alone. A strong candidate can write the textbook
// solution a model also writes; a careful one can comment like a model. So
// both are evidence with reasons attached, weighed with playback (was it typed
// or did it land at once?) and the rest of the report — never a verdict.
//
// Generating references never blocks the report: missing ones are started in
// the background and show up the next time the report is opened.

const (
	aiSimReport = 70 // reported at or above
	aiSimHigh   = 85 // high severity at or above
	// At most this many references are requested per report build, so the
	// first open of a big test does not fire dozens of model calls at once.
	aiMaxRefsPerBuild = 6
	// A failed generation is retried after this long.
	aiRetryAfter = 6 * time.Hour
)

// aiAnswer is one candidate's final code for one coding question.
type aiAnswer struct {
	attempt, question, problem, title, lang, code, starter string
	typedByHand                                            bool
}

// aiInflight dedupes reference generation across concurrent report builds.
var aiInflight sync.Map

func (h *IntegrityHandler) aiCodeSignals(ctx context.Context, answers []aiAnswer, add func(id, sev, text string, pts int)) {
	// ── style tells ──
	for _, a := range answers {
		if strings.TrimSpace(a.code) == "" {
			continue
		}
		tells := aiStyleTells(a.code, a.starter)
		switch {
		case len(tells) >= 3:
			add(a.attempt, "medium", fmt.Sprintf("Answer to “%s” has the style of AI-written code: %s", a.title, strings.Join(tells, ", ")), 20)
		case len(tells) == 2:
			add(a.attempt, "low", fmt.Sprintf("Answer to “%s” has some AI-style habits: %s", a.title, strings.Join(tells, ", ")), 8)
		}
	}

	// ── similarity to the model's own solution ──
	if h.AI == nil {
		return
	}
	need := map[string]bool{}
	for _, a := range answers {
		if strings.TrimSpace(a.code) != "" && a.problem != "" && a.lang != "" {
			need[a.problem+"|"+a.lang] = true
		}
	}
	if len(need) == 0 {
		return
	}
	pids := make([]string, 0, len(need))
	seen := map[string]bool{}
	for k := range need {
		p := strings.SplitN(k, "|", 2)[0]
		if !seen[p] {
			seen[p] = true
			pids = append(pids, p)
		}
	}
	refs := map[string]string{}
	failedAt := map[string]time.Time{}
	rows, err := h.Pool.Query(ctx, `
		SELECT problem_id::text, language, code, created_at
		FROM   ai_reference_solutions WHERE problem_id = ANY($1::uuid[])
	`, pids)
	if err != nil {
		h.Log.Warn("load ai references failed", zap.Error(err))
		return
	}
	for rows.Next() {
		var p, l, code string
		var at time.Time
		if rows.Scan(&p, &l, &code, &at) != nil {
			continue
		}
		if code != "" {
			refs[p+"|"+l] = code
		} else {
			failedAt[p+"|"+l] = at
		}
	}
	rows.Close()

	started := 0
	for k := range need {
		if _, ok := refs[k]; ok {
			continue
		}
		if at, ok := failedAt[k]; ok && time.Since(at) < aiRetryAfter {
			continue
		}
		if started >= aiMaxRefsPerBuild {
			break
		}
		parts := strings.SplitN(k, "|", 2)
		if h.startReference(parts[0], parts[1]) {
			started++
		}
	}

	for _, a := range answers {
		ref, ok := refs[a.problem+"|"+a.lang]
		if !ok || strings.TrimSpace(a.code) == "" {
			continue
		}
		base := simFingerprint(a.starter, a.lang)
		pct, ok := simScore(simFingerprint(a.code, a.lang).without(base), simFingerprint(ref, a.lang).without(base))
		if !ok || pct < aiSimReport {
			continue
		}
		how := ""
		if a.typedByHand {
			// Retyping a chatbot's answer from a phone looks like this too,
			// but so does knowing the standard solution. Say which it was.
			how = " (it was typed step by step, not pasted)"
		}
		if pct >= aiSimHigh {
			add(a.attempt, "high", fmt.Sprintf("Answer to “%s” is %d%% similar to the solution an AI model writes for it%s", a.title, pct, how), 45)
		} else {
			add(a.attempt, "medium", fmt.Sprintf("Answer to “%s” is %d%% similar to the solution an AI model writes for it%s", a.title, pct, how), 25)
		}
	}
}

// startReference generates the model's solution for one problem and language
// in the background. It reports whether a generation was started.
func (h *IntegrityHandler) startReference(problemID, lang string) bool {
	key := problemID + "|" + lang
	if _, busy := aiInflight.LoadOrStore(key, true); busy {
		return false
	}
	go func() {
		defer aiInflight.Delete(key)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()

		var title, statement, starter string
		err := h.Pool.QueryRow(ctx, `
			SELECT p.title, p.statement,
			       COALESCE((SELECT CASE $2
			                   WHEN 'javascript' THEN s.javascript WHEN 'python' THEN s.python
			                   WHEN 'java' THEN s.java WHEN 'cpp' THEN s.cpp WHEN 'go' THEN s.go END
			                 FROM starter_codes s WHERE s.problem_id = p.id), '')
			FROM   problems p WHERE p.id = $1
		`, problemID, lang).Scan(&title, &statement, &starter)
		if err != nil {
			h.Log.Warn("ai reference: load problem failed", zap.String("problem", problemID), zap.Error(err))
			return
		}

		system := fmt.Sprintf(`You are solving a programming exercise in %s.
Start from the starter code if one is given and keep its function signatures and input/output handling.
Reply with only the complete source code. No explanation, no markdown fences.`, langName(lang))
		prompt := "Problem: " + title + "\n\n" + statement
		if strings.TrimSpace(starter) != "" {
			prompt += "\n\nStarter code:\n" + starter
		}
		text, model, err := h.AI(ctx, system, prompt)
		code := stripFences(text)
		errText := ""
		if err != nil {
			errText = clip(err.Error(), 300)
			code = ""
		} else if strings.TrimSpace(code) == "" {
			errText = "empty reply"
		}
		if _, dbErr := h.Pool.Exec(ctx, `
			INSERT INTO ai_reference_solutions (problem_id, language, code, model, error, created_at)
			VALUES ($1::uuid, $2, $3, $4, $5, now())
			ON CONFLICT (problem_id, language) DO UPDATE
				SET code = EXCLUDED.code, model = EXCLUDED.model, error = EXCLUDED.error, created_at = now()
		`, problemID, lang, code, model, errText); dbErr != nil {
			h.Log.Warn("ai reference: store failed", zap.Error(dbErr))
		}
		if err != nil {
			h.Log.Warn("ai reference: generation failed", zap.String("problem", problemID), zap.String("lang", lang), zap.Error(err))
		}
	}()
	return true
}

func langName(lang string) string {
	switch lang {
	case "cpp":
		return "C++"
	case "javascript":
		return "JavaScript"
	case "python":
		return "Python 3"
	case "java":
		return "Java"
	case "go":
		return "Go"
	}
	return lang
}

// stripFences returns the code inside the first markdown fence, or the text
// itself when there is none.
func stripFences(s string) string {
	s = strings.TrimSpace(s)
	i := strings.Index(s, "```")
	if i < 0 {
		return s
	}
	rest := s[i+3:]
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[nl+1:] // drop the language tag line
	}
	if j := strings.Index(rest, "```"); j >= 0 {
		rest = rest[:j]
	}
	return strings.TrimSpace(rest)
}

type aiTell struct {
	label string
	re    *regexp.Regexp
}

var aiTells = []aiTell{
	{"complexity notes", regexp.MustCompile(`(?i)\b(time|space)\s+complexity\b|\bO\((n|1|log n|n log n|n\^?2|m ?\* ?n)\)`)},
	{"an “example usage” block", regexp.MustCompile(`(?i)(#|//)\s*(example usage|test (the|our) (function|solution|code)|driver code)`)},
	{"step-by-step comments", regexp.MustCompile(`(?im)^\s*(#|//|\*)\s*(step\s*\d|approach\s*:|explanation\s*:|edge cases?\s*:|algorithm\s*:)`)},
	{"markdown fences", regexp.MustCompile("```")},
	{"chat phrasing", regexp.MustCompile(`(?i)(here('s| is) (the|a|an|my) (solution|implementation|code)|this (function|solution|code) (efficiently|uses|handles))`)},
	{"typographic dashes or arrows", regexp.MustCompile(`[—–→⇒]`)},
	{"docstrings with Args/Returns", regexp.MustCompile(`(?i)(:param\s|\bArgs:\s*\n|\bReturns:\s*\n|@param\s+\w+|@return\s)`)},
}

// aiStyleTells lists the tells found in code but not in the starter it began
// from, so boilerplate the test author wrote does not count against anyone.
func aiStyleTells(code, starter string) []string {
	var out []string
	for _, t := range aiTells {
		if t.re.MatchString(code) && !t.re.MatchString(starter) {
			out = append(out, t.label)
		}
	}
	return out
}
