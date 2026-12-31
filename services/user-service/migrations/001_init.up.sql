-- Schema the user service used to create at startup (EnsureUsersTable,
-- EnsureProfileTable, EnsureUserCoursesTable, EnsureQuizTables). Every
-- statement is idempotent, so this runs safely against a database those
-- functions already set up. Seed data (default admins, quiz answer keys) is
-- still written by the service at startup, because it needs Go: bcrypt for the
-- passwords and quiz_seed_data.go for the keys.

CREATE TABLE IF NOT EXISTS users (
	id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	email      TEXT NOT NULL UNIQUE,
	name       TEXT NOT NULL,
	password   TEXT NOT NULL,
	role       TEXT NOT NULL DEFAULT 'student',
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS user_profiles (
	user_id UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,

	-- Personal Info
	gender     TEXT NOT NULL DEFAULT '',
	dob        TEXT NOT NULL DEFAULT '',
	whatsapp   TEXT NOT NULL DEFAULT '',
	phone      TEXT NOT NULL DEFAULT '',
	experience TEXT NOT NULL DEFAULT '',

	-- Generic Details
	work_experience          TEXT    NOT NULL DEFAULT '',
	career_gap               TEXT    NOT NULL DEFAULT '',
	current_state            TEXT    NOT NULL DEFAULT '',
	current_city             TEXT    NOT NULL DEFAULT '',
	preferred_locations      TEXT[]  NOT NULL DEFAULT '{}',
	github_link              TEXT    NOT NULL DEFAULT '',
	linkedin_link            TEXT    NOT NULL DEFAULT '',
	is_working_professional  BOOLEAN NOT NULL DEFAULT FALSE,
	resume_name              TEXT    NOT NULL DEFAULT '',

	-- 10th Grade
	edu10_school_name     TEXT NOT NULL DEFAULT '',
	edu10_year_of_passout TEXT NOT NULL DEFAULT '',
	edu10_marks_percent   TEXT NOT NULL DEFAULT '',

	-- 12th / PUC / Intermediate / Diploma
	edu12_school_name     TEXT NOT NULL DEFAULT '',
	edu12_year_of_passout TEXT NOT NULL DEFAULT '',
	edu12_marks_percent   TEXT NOT NULL DEFAULT '',

	-- UG Detail
	ug_university_roll_no TEXT NOT NULL DEFAULT '',
	ug_college_name       TEXT NOT NULL DEFAULT '',
	ug_course_name        TEXT NOT NULL DEFAULT '',
	ug_branch             TEXT NOT NULL DEFAULT '',
	ug_year_of_passout    TEXT NOT NULL DEFAULT '',
	ug_marks_percent      TEXT NOT NULL DEFAULT '',
	ug_cgpa               TEXT NOT NULL DEFAULT '',
	ug_active_backlogs    TEXT NOT NULL DEFAULT '',

	-- PG Detail
	pg_has_certificate BOOLEAN NOT NULL DEFAULT FALSE,

	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS user_courses (
	id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
	user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	course_id  TEXT NOT NULL,
	granted_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	UNIQUE (user_id, course_id)
);

CREATE TABLE IF NOT EXISTS quiz_keys (
	module_id TEXT NOT NULL,
	question_id INT NOT NULL,
	correct_answer TEXT NOT NULL,
	PRIMARY KEY (module_id, question_id)
);

CREATE TABLE IF NOT EXISTS user_quiz_attempts (
	user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	module_id TEXT NOT NULL,
	score INT NOT NULL,
	total_questions INT NOT NULL,
	selected_answers JSONB NOT NULL DEFAULT '{}'::jsonb,
	completed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (user_id, module_id)
);

-- Databases created before selected_answers existed.
ALTER TABLE user_quiz_attempts ADD COLUMN IF NOT EXISTS selected_answers JSONB NOT NULL DEFAULT '{}'::jsonb;
