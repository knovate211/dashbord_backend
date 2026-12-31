-- Schema the API gateway's handlers used to create at startup, moved here
-- unchanged. Every statement is idempotent, so this runs safely against a
-- database the old startup code already set up.
--
-- Runs after the user-service and assessment-service migrations: tables here
-- reference users, assessments and attempts.
--
-- New schema changes go in a new numbered file (002_…); never edit this one
-- once it has run in production.

-- ── Admin audit log (was AdminHandler.EnsureAuditTable) ───────────────────────
CREATE TABLE IF NOT EXISTS admin_audit_log (
	id          BIGSERIAL PRIMARY KEY,
	actor_id    TEXT        NOT NULL DEFAULT '',
	actor_email TEXT        NOT NULL DEFAULT '',
	action      TEXT        NOT NULL,
	-- The affected user's id and email are copied in rather than
	-- referenced, so the entry survives the user being deleted.
	target_id    TEXT        NOT NULL DEFAULT '',
	target_email TEXT        NOT NULL DEFAULT '',
	detail      JSONB       NOT NULL DEFAULT '{}',
	created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_admin_audit_created ON admin_audit_log(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_admin_audit_action  ON admin_audit_log(action);

-- ── Website enquiries and company leads (was InquiryHandler.ensureTable) ──────
CREATE TABLE IF NOT EXISTS inquiries (
	id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	name       TEXT NOT NULL,
	email      TEXT NOT NULL,
	phone      TEXT NOT NULL DEFAULT '',
	whatsapp   TEXT NOT NULL DEFAULT '',
	interest   TEXT NOT NULL DEFAULT '',
	message    TEXT NOT NULL DEFAULT '',
	-- Which form it came from: contact | demo | register | other.
	source     TEXT NOT NULL DEFAULT 'other',
	page_url   TEXT NOT NULL DEFAULT '',
	status     TEXT NOT NULL DEFAULT 'new'
	           CHECK (status IN ('new', 'contacted', 'closed', 'spam')),
	notes      TEXT NOT NULL DEFAULT '',
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_inquiries_created ON inquiries(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_inquiries_status  ON inquiries(status);

-- CREATE TABLE IF NOT EXISTS is a no-op once the table exists, so new
-- columns need their own ALTER to reach databases created earlier.
ALTER TABLE inquiries ADD COLUMN IF NOT EXISTS whatsapp TEXT NOT NULL DEFAULT '';

-- Company leads for the hiring-test platform (the /hire page).
-- Empty for learner enquiries.
ALTER TABLE inquiries ADD COLUMN IF NOT EXISTS company       TEXT NOT NULL DEFAULT '';
ALTER TABLE inquiries ADD COLUMN IF NOT EXISTS job_title     TEXT NOT NULL DEFAULT '';
ALTER TABLE inquiries ADD COLUMN IF NOT EXISTS company_size  TEXT NOT NULL DEFAULT '';
ALTER TABLE inquiries ADD COLUMN IF NOT EXISTS hiring_volume TEXT NOT NULL DEFAULT '';

-- ── Scholarships (was ScholarshipHandler.ensureTable) ─────────────────────────
CREATE TABLE IF NOT EXISTS scholarship_programs (
	id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	-- Matches the marketing catalog's course id and user_courses.course_id,
	-- so "the course they applied for" and "the course they enrol on" are
	-- the same string everywhere.
	course_id     TEXT        NOT NULL UNIQUE,
	course_name   TEXT        NOT NULL,
	-- FK-by-convention into assessments, matching how section_questions
	-- already references problem-service.
	assessment_id UUID        NOT NULL,
	is_active     BOOLEAN     NOT NULL DEFAULT true,
	opens_at      TIMESTAMPTZ,
	closes_at     TIMESTAMPTZ,
	-- 0 = unlimited.
	seats         INT         NOT NULL DEFAULT 0,
	-- [{"minPercent":80,"awardPercent":100}, …], highest first.
	award_slabs   JSONB       NOT NULL DEFAULT '[]',
	created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS scholarship_applications (
	id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	program_id       UUID NOT NULL REFERENCES scholarship_programs(id) ON DELETE RESTRICT,
	course_id        TEXT NOT NULL,

	name             TEXT NOT NULL,
	email            TEXT NOT NULL,
	phone            TEXT NOT NULL DEFAULT '',
	whatsapp         TEXT NOT NULL DEFAULT '',
	qualification    TEXT NOT NULL DEFAULT '',
	college          TEXT NOT NULL DEFAULT '',
	graduation_year  INT,
	city             TEXT NOT NULL DEFAULT '',

	source           TEXT  NOT NULL DEFAULT 'scholarship',
	page_url         TEXT  NOT NULL DEFAULT '',
	utm              JSONB NOT NULL DEFAULT '{}',

	user_id          UUID,
	assessment_id    UUID,
	invite_id        UUID,
	-- Reserved. The authoritative link to an attempt is
	-- (assessment_id, user_id), which is already known the moment the
	-- application is written — so nothing has to write this column back
	-- after the candidate starts, and no push path can fall behind.
	attempt_id       UUID,

	-- Only the digest is stored. The raw token exists in the redirect
	-- URL and the email, and nowhere else.
	claim_token_hash TEXT UNIQUE,
	claim_expires_at TIMESTAMPTZ,
	claimed_at       TIMESTAMPTZ,

	status           TEXT NOT NULL DEFAULT 'applied'
	                 CHECK (status IN ('applied', 'invited', 'started', 'submitted',
	                                   'evaluated', 'awarded', 'rejected', 'expired')),
	award_percent    INT,
	notes            TEXT NOT NULL DEFAULT '',
	created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- One application per person per programme; re-applying updates in place.
CREATE UNIQUE INDEX IF NOT EXISTS uq_scholarship_app_email_program
	ON scholarship_applications (lower(email), program_id);
CREATE INDEX IF NOT EXISTS idx_scholarship_apps_status  ON scholarship_applications(status);
CREATE INDEX IF NOT EXISTS idx_scholarship_apps_created ON scholarship_applications(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_scholarship_apps_program ON scholarship_applications(program_id);

-- ── Certification exams, registrations, certificates (was CertificationHandler.ensureTables) ───
CREATE TABLE IF NOT EXISTS certification_exams (
	id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	-- The URL segment on the marketing site.
	slug            TEXT        NOT NULL UNIQUE,
	title           TEXT        NOT NULL,
	-- Optional: the course this exam certifies, matching user_courses.course_id.
	course_id       TEXT        NOT NULL DEFAULT '',
	-- FK-by-convention into assessments, matching how scholarship_programs
	-- references its paper.
	assessment_id   UUID        NOT NULL,
	price_paise     BIGINT      NOT NULL CHECK (price_paise >= 0),
	pass_percent    NUMERIC(5,2) NOT NULL DEFAULT 60 CHECK (pass_percent >= 0 AND pass_percent <= 100),
	-- How long the emailed exam link stays valid after payment.
	link_valid_days INT         NOT NULL DEFAULT 30 CHECK (link_valid_days BETWEEN 1 AND 365),
	-- Days a candidate must wait after failing before paying to resit.
	resit_wait_days INT         NOT NULL DEFAULT 7 CHECK (resit_wait_days >= 0),
	summary         TEXT        NOT NULL DEFAULT '',
	is_active       BOOLEAN     NOT NULL DEFAULT true,
	opens_at        TIMESTAMPTZ,
	closes_at       TIMESTAMPTZ,
	created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS certification_registrations (
	id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	exam_id             UUID NOT NULL REFERENCES certification_exams(id) ON DELETE RESTRICT,
	name                TEXT NOT NULL,
	email               TEXT NOT NULL,
	phone               TEXT NOT NULL DEFAULT '',
	user_id             UUID,
	invite_id           UUID,
	razorpay_order_id   TEXT UNIQUE,
	razorpay_payment_id TEXT,
	amount_paise        BIGINT NOT NULL,
	-- created → paid (signature verified, invite written, link mailed)
	-- → started → submitted → passed | failed. expired is set by the
	-- sweeper when a link lapses unused; refunded by staff.
	status              TEXT NOT NULL DEFAULT 'created'
	                    CHECK (status IN ('created', 'paid', 'started', 'submitted',
	                                      'passed', 'failed', 'expired', 'refunded')),
	-- Only the digest is stored; the raw token lives in the candidate's email.
	claim_token_hash    TEXT UNIQUE,
	claim_expires_at    TIMESTAMPTZ,
	claimed_at          TIMESTAMPTZ,
	certificate_id      UUID,
	emailed_at          TIMESTAMPTZ,
	error               TEXT NOT NULL DEFAULT '',
	notes               TEXT NOT NULL DEFAULT '',
	created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
	paid_at             TIMESTAMPTZ,
	updated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_cert_reg_created ON certification_registrations(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_cert_reg_status  ON certification_registrations(status);
CREATE INDEX IF NOT EXISTS idx_cert_reg_email   ON certification_registrations(lower(email));
CREATE INDEX IF NOT EXISTS idx_cert_reg_exam    ON certification_registrations(exam_id);
-- Who sent this candidate, kept on the registration for the same reason
-- the enrolment keeps it: attribution has to outlive the checkout.
ALTER TABLE certification_registrations ADD COLUMN IF NOT EXISTS referral_code TEXT NOT NULL DEFAULT '';
ALTER TABLE certification_registrations ADD COLUMN IF NOT EXISTS referral_discount_paise BIGINT NOT NULL DEFAULT 0;
ALTER TABLE certification_registrations ADD COLUMN IF NOT EXISTS referral_flags TEXT NOT NULL DEFAULT '';
-- Gateway-neutral payment references; see enrollment_orders for why the
-- razorpay_* columns stay.
ALTER TABLE certification_registrations ADD COLUMN IF NOT EXISTS payment_gateway TEXT NOT NULL DEFAULT 'razorpay';
ALTER TABLE certification_registrations ADD COLUMN IF NOT EXISTS gateway_order_id TEXT;
ALTER TABLE certification_registrations ADD COLUMN IF NOT EXISTS gateway_payment_id TEXT;
UPDATE certification_registrations
   SET gateway_order_id = razorpay_order_id, gateway_payment_id = razorpay_payment_id
 WHERE gateway_order_id IS NULL AND razorpay_order_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_cert_reg_gateway_order ON certification_registrations(gateway_order_id);

CREATE TABLE IF NOT EXISTS certificates (
	id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	-- Printed on the certificate and used by the public verification page.
	credential_id  TEXT        NOT NULL UNIQUE,
	user_id        UUID        NOT NULL,
	-- Frozen at issue time: a later name change must not silently rewrite
	-- a credential somebody has already shown an employer.
	holder_name    TEXT        NOT NULL,
	title          TEXT        NOT NULL,
	-- exam = earned by passing a certification exam.
	-- course = issued on course completion (reserved for the app's
	-- Certificate tab, which has no real issuance yet).
	source         TEXT        NOT NULL DEFAULT 'exam' CHECK (source IN ('exam', 'course')),
	exam_id        UUID,
	registration_id UUID,
	attempt_id     UUID,
	score_percent  NUMERIC(5,2),
	issued_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
	revoked_at     TIMESTAMPTZ,
	revoke_reason  TEXT        NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_certificates_user ON certificates(user_id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_certificates_registration
	ON certificates(registration_id) WHERE registration_id IS NOT NULL;

-- ── One course certificate per learner and course (was created lazily on first issue) ───
CREATE UNIQUE INDEX IF NOT EXISTS certificates_course_once
	ON certificates (user_id, title) WHERE source = 'course';

-- ── Course enrolment orders (was EnrollHandler.ensureTable) ───────────────────
CREATE TABLE IF NOT EXISTS enrollment_orders (
	id                  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	course_id           TEXT        NOT NULL,
	course_name         TEXT        NOT NULL,
	plan                TEXT        NOT NULL CHECK (plan IN ('self', 'mentor')),
	amount_paise        BIGINT      NOT NULL,
	name                TEXT        NOT NULL,
	email               TEXT        NOT NULL,
	phone               TEXT        NOT NULL DEFAULT '',
	razorpay_order_id   TEXT        UNIQUE,
	razorpay_payment_id TEXT,
	-- created → paid (signature verified) → enrolled (account + access
	-- granted). failed is set when fulfilment errored after payment,
	-- so staff can see a paid order that still needs attention.
	status              TEXT        NOT NULL DEFAULT 'created'
	                    CHECK (status IN ('created', 'paid', 'enrolled', 'failed')),
	user_id             UUID,
	new_account         BOOLEAN     NOT NULL DEFAULT false,
	error               TEXT        NOT NULL DEFAULT '',
	created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
	paid_at             TIMESTAMPTZ,
	updated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- Who sent this buyer, and what it cost us. Stored on the order so
-- attribution survives a refund, a dispute, or a support call months
-- later — the referral row can be read back from here, not the reverse.
ALTER TABLE enrollment_orders ADD COLUMN IF NOT EXISTS referral_code TEXT NOT NULL DEFAULT '';
ALTER TABLE enrollment_orders ADD COLUMN IF NOT EXISTS referral_discount_paise BIGINT NOT NULL DEFAULT 0;
ALTER TABLE enrollment_orders ADD COLUMN IF NOT EXISTS referral_flags TEXT NOT NULL DEFAULT '';
-- Gateway-neutral payment references. Orders from before the move to
-- Cashfree keep their Razorpay ids in the razorpay_* columns, which are
-- left in place (and copied here) so nothing is lost and older code can
-- still read them.
ALTER TABLE enrollment_orders ADD COLUMN IF NOT EXISTS payment_gateway TEXT NOT NULL DEFAULT 'razorpay';
ALTER TABLE enrollment_orders ADD COLUMN IF NOT EXISTS gateway_order_id TEXT;
ALTER TABLE enrollment_orders ADD COLUMN IF NOT EXISTS gateway_payment_id TEXT;
UPDATE enrollment_orders
   SET gateway_order_id = razorpay_order_id, gateway_payment_id = razorpay_payment_id
 WHERE gateway_order_id IS NULL AND razorpay_order_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_enroll_orders_gateway_order ON enrollment_orders(gateway_order_id);
CREATE INDEX IF NOT EXISTS idx_enroll_orders_created ON enrollment_orders(created_at DESC);
CREATE INDEX IF NOT EXISTS idx_enroll_orders_status  ON enrollment_orders(status);
CREATE INDEX IF NOT EXISTS idx_enroll_orders_email   ON enrollment_orders(lower(email));

-- ── Referral programme (was ReferralHandler.ensureTables) ─────────────────────
-- One row. Every number the programme runs on lives here so staff can
-- change the offer without a deploy.
CREATE TABLE IF NOT EXISTS referral_program (
	id                      INT PRIMARY KEY DEFAULT 1 CHECK (id = 1),
	is_active               BOOLEAN NOT NULL DEFAULT false,
	-- What the referrer earns, per kind of purchase. Ticket sizes differ
	-- by ~10x between a course and an exam, so the rewards do too.
	course_reward_paise     BIGINT  NOT NULL DEFAULT 50000,
	exam_reward_paise       BIGINT  NOT NULL DEFAULT 20000,
	-- What the friend saves. Percent of the order, capped in rupees so a
	-- percentage on an expensive course cannot run away.
	friend_discount_percent NUMERIC(5,2) NOT NULL DEFAULT 10 CHECK (friend_discount_percent >= 0 AND friend_discount_percent <= 100),
	friend_discount_cap_paise BIGINT NOT NULL DEFAULT 150000,
	-- No reward below this order value.
	min_order_paise         BIGINT  NOT NULL DEFAULT 100000,
	-- The most one referrer can earn in a rolling month before their
	-- conversions are held for review rather than approved.
	monthly_cap_paise       BIGINT  NOT NULL DEFAULT 1000000,
	attribution_days        INT     NOT NULL DEFAULT 90 CHECK (attribution_days BETWEEN 1 AND 365),
	terms_url               TEXT    NOT NULL DEFAULT '/referrals#terms',
	updated_at              TIMESTAMPTZ NOT NULL DEFAULT now()
);
INSERT INTO referral_program (id) VALUES (1) ON CONFLICT (id) DO NOTHING;

CREATE TABLE IF NOT EXISTS referrers (
	id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	-- The code in the URL. Readable, because people read these aloud.
	code         TEXT NOT NULL UNIQUE,
	name         TEXT NOT NULL,
	-- One address, one code, forever: asking again returns the same link
	-- rather than fragmenting someone's referrals across two codes.
	email        TEXT NOT NULL UNIQUE,
	phone        TEXT NOT NULL DEFAULT '',
	-- Set when the referrer is also a learner, so the student app can
	-- show them their own code without asking for it again.
	user_id      UUID,
	upi_id       TEXT NOT NULL DEFAULT '',
	-- Collected only once payouts cross the tax threshold.
	pan          TEXT NOT NULL DEFAULT '',
	is_blocked   BOOLEAN NOT NULL DEFAULT false,
	notes        TEXT NOT NULL DEFAULT '',
	created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_referrers_email ON referrers(lower(email));
CREATE INDEX IF NOT EXISTS idx_referrers_user  ON referrers(user_id);

-- Traffic, so a link that nobody opens is distinguishable from a link
-- that everybody opens and nobody buys from. The IP is hashed: it is
-- needed to spot one person clicking their own link a hundred times,
-- not to identify anybody.
CREATE TABLE IF NOT EXISTS referral_clicks (
	id         BIGSERIAL PRIMARY KEY,
	code       TEXT NOT NULL,
	at         TIMESTAMPTZ NOT NULL DEFAULT now(),
	ip_hash    TEXT NOT NULL DEFAULT '',
	user_agent TEXT NOT NULL DEFAULT '',
	path       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_referral_clicks_code ON referral_clicks(code, at DESC);

CREATE TABLE IF NOT EXISTS referral_conversions (
	id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	referrer_id   UUID NOT NULL REFERENCES referrers(id) ON DELETE RESTRICT,
	code          TEXT NOT NULL,
	kind          TEXT NOT NULL CHECK (kind IN ('course', 'certification')),
	-- The enrolment order or exam registration this reward is owed on.
	-- One reward per purchase, enforced by the unique index below.
	order_id      UUID NOT NULL,
	friend_name   TEXT NOT NULL DEFAULT '',
	friend_email  TEXT NOT NULL,
	item_name     TEXT NOT NULL DEFAULT '',
	order_paise   BIGINT NOT NULL DEFAULT 0,
	discount_paise BIGINT NOT NULL DEFAULT 0,
	reward_paise  BIGINT NOT NULL DEFAULT 0,
	-- pending → approved → paid, with rejected and reversed as exits.
	status        TEXT NOT NULL DEFAULT 'pending'
	              CHECK (status IN ('pending', 'approved', 'paid', 'rejected', 'reversed')),
	-- Why a human should look: self-referral near-miss, over the monthly
	-- cap, repeat address. Empty means nothing stood out.
	flags         TEXT NOT NULL DEFAULT '',
	reason        TEXT NOT NULL DEFAULT '',
	approved_by   TEXT NOT NULL DEFAULT '',
	approved_at   TIMESTAMPTZ,
	paid_at       TIMESTAMPTZ,
	payout_ref    TEXT NOT NULL DEFAULT '',
	created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_referral_conv_order ON referral_conversions(kind, order_id);
CREATE INDEX IF NOT EXISTS idx_referral_conv_referrer ON referral_conversions(referrer_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_referral_conv_status ON referral_conversions(status);
-- One reward per friend per kind: a second course bought by the same
-- person does not pay the referrer twice.
CREATE UNIQUE INDEX IF NOT EXISTS idx_referral_conv_friend
	ON referral_conversions(lower(friend_email), kind)
	WHERE status <> 'reversed';

-- ── Hiring-test candidates; needs the assessment service's tables (was HiringHandler.ensureTable) ───
CREATE TABLE IF NOT EXISTS hiring_candidates (
	id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	assessment_id    UUID NOT NULL REFERENCES assessments(id) ON DELETE CASCADE,
	company_id       UUID,
	name             TEXT NOT NULL,
	email            TEXT NOT NULL,
	phone            TEXT NOT NULL DEFAULT '',
	user_id          UUID,
	invite_id        UUID,
	-- Only the digest; the raw token exists in the email and nowhere else.
	claim_token_hash TEXT UNIQUE,
	claim_expires_at TIMESTAMPTZ,
	claimed_at       TIMESTAMPTZ,
	emailed_at       TIMESTAMPTZ,
	email_error      TEXT NOT NULL DEFAULT '',
	added_by         UUID,
	created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- One row per person per test; adding someone again refreshes their link.
CREATE UNIQUE INDEX IF NOT EXISTS uq_hiring_candidate_email
	ON hiring_candidates (assessment_id, lower(email));
CREATE INDEX IF NOT EXISTS idx_hiring_candidates_company ON hiring_candidates (company_id);

-- ── Colleges and placement cells (was CollegeHandler.ensureTables) ────────────
CREATE TABLE IF NOT EXISTS colleges (
	id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	name       TEXT NOT NULL,
	city       TEXT NOT NULL DEFAULT '',
	-- What students type to link themselves. Upper-case, unambiguous letters.
	join_code  TEXT NOT NULL UNIQUE,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS college_staff (
	college_id UUID NOT NULL REFERENCES colleges(id) ON DELETE CASCADE,
	user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	added_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (college_id, user_id)
);

CREATE TABLE IF NOT EXISTS college_students (
	college_id UUID NOT NULL REFERENCES colleges(id) ON DELETE CASCADE,
	user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	roll_no    TEXT NOT NULL DEFAULT '',
	branch     TEXT NOT NULL DEFAULT '',
	year       TEXT NOT NULL DEFAULT '',
	-- 'pending': the college listed them, they have not said yes yet.
	status     TEXT NOT NULL CHECK (status IN ('pending', 'linked')),
	invited_at TIMESTAMPTZ,
	linked_at  TIMESTAMPTZ,
	PRIMARY KEY (college_id, user_id)
);
-- A student belongs to at most one college at a time.
CREATE UNIQUE INDEX IF NOT EXISTS college_students_one_linked
	ON college_students (user_id) WHERE status = 'linked';

CREATE TABLE IF NOT EXISTS college_access_log (
	id         BIGSERIAL PRIMARY KEY,
	college_id UUID NOT NULL REFERENCES colleges(id) ON DELETE CASCADE,
	viewer_id  UUID NOT NULL,
	action     TEXT NOT NULL,
	detail     TEXT NOT NULL DEFAULT '',
	at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS college_access_log_college ON college_access_log (college_id, at DESC);

-- ── Live-class schedules and attendance (was AttendanceHandler.ensureTables) ───
CREATE TABLE IF NOT EXISTS class_schedules (
	id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	course_id    TEXT NOT NULL,
	title        TEXT NOT NULL,
	instructor   TEXT NOT NULL DEFAULT '',
	meeting_url  TEXT NOT NULL DEFAULT '',
	-- 0 = Sunday … 6 = Saturday, matching Go's time.Weekday.
	days_of_week SMALLINT[] NOT NULL,
	start_time   TIME NOT NULL,
	end_time     TIME NOT NULL,
	start_date   DATE NOT NULL,
	end_date     DATE NOT NULL,
	is_active    BOOLEAN NOT NULL DEFAULT true,
	created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
	CHECK (end_time > start_time),
	CHECK (end_date >= start_date)
);
CREATE INDEX IF NOT EXISTS idx_class_schedules_course ON class_schedules(course_id);

CREATE TABLE IF NOT EXISTS class_attendance (
	id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	schedule_id UUID NOT NULL REFERENCES class_schedules(id) ON DELETE CASCADE,
	user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	class_date  DATE NOT NULL,
	marked_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
	UNIQUE (schedule_id, user_id, class_date)
);
CREATE INDEX IF NOT EXISTS idx_class_attendance_user ON class_attendance(user_id, class_date);

-- ── Password reset codes (was PasswordResetHandler.ensureTable) ───────────────
CREATE TABLE IF NOT EXISTS password_resets (
	id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	email      TEXT NOT NULL,
	-- bcrypt hash of the six-digit code, never the code itself.
	code_hash  TEXT NOT NULL,
	expires_at TIMESTAMPTZ NOT NULL,
	used_at    TIMESTAMPTZ,
	attempts   INT NOT NULL DEFAULT 0,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_password_resets_email ON password_resets(email, created_at DESC);

-- ── Course reading progress (was NewCourseProgressHandler) ────────────────────
CREATE TABLE IF NOT EXISTS course_progress (
	user_id     TEXT NOT NULL,
	course_key  TEXT NOT NULL,
	max_index   INTEGER NOT NULL DEFAULT 0,
	last_lesson TEXT NOT NULL DEFAULT '',
	updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (user_id, course_key)
);

-- ── Avatars and resumes (was NewUserFilesHandler) ─────────────────────────────
CREATE TABLE IF NOT EXISTS user_files (
	user_id      TEXT        NOT NULL,
	kind         TEXT        NOT NULL CHECK (kind IN ('avatar', 'resume')),
	filename     TEXT        NOT NULL DEFAULT '',
	content_type TEXT        NOT NULL,
	size_bytes   INTEGER     NOT NULL,
	data         BYTEA       NOT NULL,
	updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (user_id, kind)
);

-- ── Exam integrity evidence; needs the assessment service's attempts table (was NewIntegrityHandler) ───
CREATE TABLE IF NOT EXISTS attempt_sessions (
	attempt_id  UUID NOT NULL REFERENCES attempts(id) ON DELETE CASCADE,
	session_id  TEXT NOT NULL,
	ip          TEXT NOT NULL DEFAULT '',
	user_agent  TEXT NOT NULL DEFAULT '',
	screen      TEXT NOT NULL DEFAULT '',
	first_seen  TIMESTAMPTZ NOT NULL DEFAULT now(),
	last_seen   TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (attempt_id, session_id)
);
CREATE INDEX IF NOT EXISTS idx_attempt_sessions_ip ON attempt_sessions (ip);

CREATE TABLE IF NOT EXISTS code_snapshots (
	id          BIGSERIAL PRIMARY KEY,
	attempt_id  UUID NOT NULL REFERENCES attempts(id) ON DELETE CASCADE,
	question_id UUID NOT NULL,
	at          TIMESTAMPTZ NOT NULL,
	language    TEXT NOT NULL DEFAULT '',
	code        TEXT NOT NULL,
	-- start | edit | language | run | submit
	reason      TEXT NOT NULL DEFAULT 'edit',
	-- Characters inserted since the previous snapshot of this question.
	chars_added INT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_code_snapshots_q ON code_snapshots (attempt_id, question_id, at);
