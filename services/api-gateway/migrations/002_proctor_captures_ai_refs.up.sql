-- Webcam photos and screen frames kept for the reviewer (integrity_capture.go).
-- Only stored for tests that opt in (proctoring.capture_webcam /
-- proctoring.require_screen_share). Rows expire after
-- PROCTOR_CAPTURE_RETENTION_DAYS via IntegrityHandler.StartCaptureSweeper.
CREATE TABLE IF NOT EXISTS proctor_captures (
	id          BIGSERIAL   PRIMARY KEY,
	attempt_id  UUID        NOT NULL REFERENCES attempts(id) ON DELETE CASCADE,
	-- webcam | screen
	kind        TEXT        NOT NULL,
	-- interval | start | tab_blur | fullscreen_exit | ... (what triggered it)
	reason      TEXT        NOT NULL DEFAULT 'interval',
	at          TIMESTAMPTZ NOT NULL DEFAULT now(),
	size_bytes  INT         NOT NULL,
	data        BYTEA       NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_proctor_captures_attempt ON proctor_captures (attempt_id, at);
CREATE INDEX IF NOT EXISTS idx_proctor_captures_at ON proctor_captures (at);

-- What an AI model writes for each coding problem and language, so the
-- integrity report can compare candidates' code against it (integrity_ai.go).
-- An empty code with an error marks a failed attempt, retried later.
CREATE TABLE IF NOT EXISTS ai_reference_solutions (
	problem_id  UUID        NOT NULL,
	language    TEXT        NOT NULL,
	code        TEXT        NOT NULL DEFAULT '',
	model       TEXT        NOT NULL DEFAULT '',
	error       TEXT        NOT NULL DEFAULT '',
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (problem_id, language)
);
