package resolvers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	assessmentv1 "github.com/knovate211/proto/assessment/v1"
)

// Webcam photos and screen frames for the reviewer.
//
// Unlike the rest of the browser proctor, which only reports events, these
// keep images of the candidate. So they are opt-in per test (Proctoring's
// capture_webcam and require_screen_share, both off by default), the candidate
// consents before the clock starts, and every image is deleted after
// PROCTOR_CAPTURE_RETENTION_DAYS (30 by default) by StartCaptureSweeper.
//
//	POST /api/integrity/captures        candidate, own live attempt only
//	GET  /api/integrity/captures/{id}   reviewer: the JPEG itself
//
// The list of an attempt's captures rides along in GET /attempts/{id}.

const (
	// A 320×240 webcam photo or a 1280px-wide screen frame at JPEG quality
	// 0.6 is 15–120 KB. Anything far larger is not what our client sends.
	maxCaptureBytes = 300 << 10
	// One attempt's ceiling: two kinds, one a minute plus breach shots, over
	// a three-hour test stays well under it.
	maxCapturesPerAttempt = 600
	// Interval shots closer together than this are dropped, so a tampered
	// client cannot fill the table. Breach shots may come sooner.
	minCaptureGap = 20 * time.Second
)

// captureAllowed reports whether the attempt's test asked for this kind of
// capture. A client may not store images the test author did not ask for.
func (h *IntegrityHandler) captureAllowed(ctx context.Context, attemptID, kind string) (bool, error) {
	var raw []byte
	err := h.Pool.QueryRow(ctx, `
		SELECT COALESCE(a.proctoring, '{}'::jsonb)
		FROM   attempts t JOIN assessments a ON a.id = t.assessment_id
		WHERE  t.id = $1
	`, attemptID).Scan(&raw)
	if err != nil {
		return false, err
	}
	var p assessmentv1.Proctoring
	if err := json.Unmarshal(raw, &p); err != nil {
		return false, nil
	}
	switch kind {
	case "webcam":
		return p.CaptureWebcam, nil
	case "screen":
		return p.RequireScreenShare, nil
	}
	return false, nil
}

func (h *IntegrityHandler) storeCapture(w http.ResponseWriter, r *http.Request, userID string) {
	var body struct {
		AttemptID string `json:"attemptId"`
		Kind      string `json:"kind"`
		Reason    string `json:"reason"`
		Image     string `json:"image"` // base64 JPEG, with or without a data: prefix
	}
	// base64 inflates by a third.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, int64(maxCaptureBytes*4/3+(4<<10)))).Decode(&body); err != nil ||
		body.AttemptID == "" || body.Image == "" {
		writeErr(w, http.StatusBadRequest, "attemptId, kind and image are required")
		return
	}
	if body.Kind != "webcam" && body.Kind != "screen" {
		writeErr(w, http.StatusBadRequest, "kind must be webcam or screen")
		return
	}
	ctx := r.Context()
	if err := h.liveAttempt(ctx, body.AttemptID, userID); err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	ok, err := h.captureAllowed(ctx, body.AttemptID, body.Kind)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not check the test's settings")
		return
	}
	if !ok {
		writeErr(w, http.StatusForbidden, "this test does not capture "+body.Kind+" images")
		return
	}

	img := body.Image
	if i := strings.IndexByte(img, ','); i >= 0 && i < 40 {
		img = img[i+1:]
	}
	data, err := base64.StdEncoding.DecodeString(img)
	if err != nil || len(data) == 0 || len(data) > maxCaptureBytes {
		writeErr(w, http.StatusBadRequest, "image must be a base64 JPEG under 300 KB")
		return
	}
	if http.DetectContentType(data) != "image/jpeg" {
		writeErr(w, http.StatusBadRequest, "image must be a JPEG")
		return
	}
	reason := cleanCaptureReason(body.Reason)

	var count int
	var last *time.Time
	if err := h.Pool.QueryRow(ctx, `
		SELECT COUNT(*),
		       MAX(at) FILTER (WHERE kind = $2 AND reason = 'interval')
		FROM   proctor_captures WHERE attempt_id = $1
	`, body.AttemptID, body.Kind).Scan(&count, &last); err != nil {
		writeErr(w, http.StatusInternalServerError, "could not store the image")
		return
	}
	if count >= maxCapturesPerAttempt ||
		(reason == "interval" && last != nil && time.Since(*last) < minCaptureGap) {
		// Not an error the candidate should see: the image is simply not kept.
		writeJSON(w, http.StatusOK, map[string]any{"stored": false})
		return
	}
	if _, err := h.Pool.Exec(ctx, `
		INSERT INTO proctor_captures (attempt_id, kind, reason, size_bytes, data)
		VALUES ($1::uuid, $2, $3, $4, $5)
	`, body.AttemptID, body.Kind, reason, len(data), data); err != nil {
		h.Log.Error("store proctor capture failed", zap.Error(err))
		writeErr(w, http.StatusInternalServerError, "could not store the image")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stored": true})
}

// cleanCaptureReason keeps the trigger to a short snake_case word, for the
// same reason cleanProctorKind does: the reviewer reads it.
func cleanCaptureReason(s string) string {
	out := make([]byte, 0, 32)
	for i := 0; i < len(s) && len(out) < 32; i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || c == '_' {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return "interval"
	}
	return string(out)
}

// serveCapture returns one image to a reviewer of the test it belongs to.
func (h *IntegrityHandler) serveCapture(w http.ResponseWriter, r *http.Request, role, userID, idStr string) {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	ctx := r.Context()
	var assessmentID string
	var data []byte
	err = h.Pool.QueryRow(ctx, `
		SELECT t.assessment_id::text, c.data
		FROM   proctor_captures c JOIN attempts t ON t.id = c.attempt_id
		WHERE  c.id = $1
	`, id).Scan(&assessmentID, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "could not load the image")
		return
	}
	if !h.mayReview(w, ctx, role, userID, assessmentID) {
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	// Images of people: never in a shared cache.
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

type captureOut struct {
	ID     int64  `json:"id"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
	At     string `json:"at"`
}

func (h *IntegrityHandler) listCaptures(ctx context.Context, attemptID string) []captureOut {
	out := []captureOut{}
	rows, err := h.Pool.Query(ctx, `
		SELECT id, kind, reason, at FROM proctor_captures
		WHERE  attempt_id = $1 ORDER BY at, id
	`, attemptID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var c captureOut
		var at time.Time
		if rows.Scan(&c.ID, &c.Kind, &c.Reason, &at) == nil {
			c.At = at.UTC().Format(time.RFC3339)
			out = append(out, c)
		}
	}
	return out
}

// StartCaptureSweeper deletes images older than retention, hourly, until ctx
// ends. Retention is the promise made to candidates on the consent screen.
func (h *IntegrityHandler) StartCaptureSweeper(ctx context.Context, retention time.Duration) {
	sweep := func() {
		tag, err := h.Pool.Exec(ctx, `DELETE FROM proctor_captures WHERE at < now() - $1::interval`,
			strconv.Itoa(int(retention.Seconds()))+" seconds")
		if err != nil {
			h.Log.Warn("proctor capture sweep failed", zap.Error(err))
			return
		}
		if n := tag.RowsAffected(); n > 0 {
			h.Log.Info("proctor captures expired", zap.Int64("deleted", n))
		}
	}
	go func() {
		sweep()
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				sweep()
			}
		}
	}()
}
