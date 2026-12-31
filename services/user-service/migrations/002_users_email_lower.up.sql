-- Signup, login-adjacent flows (password reset, checkout, enrolment, college
-- and hiring invites, referrals) look users up by lower(email). The UNIQUE
-- constraint on email indexes the exact value only, so those lookups scanned
-- the whole table. Not UNIQUE: two accounts that differ only in case would
-- make a unique index fail to build.
CREATE INDEX IF NOT EXISTS idx_users_email_lower ON users (lower(email));
