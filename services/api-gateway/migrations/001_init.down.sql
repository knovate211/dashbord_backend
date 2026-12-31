-- DESTRUCTIVE: drops every gateway table and its data (orders, payments,
-- certificates, referrals, colleges…). Only for a local database you mean to
-- reset; never run it against production.
DROP TABLE IF EXISTS code_snapshots;
DROP TABLE IF EXISTS attempt_sessions;
DROP TABLE IF EXISTS user_files;
DROP TABLE IF EXISTS course_progress;
DROP TABLE IF EXISTS password_resets;
DROP TABLE IF EXISTS class_attendance;
DROP TABLE IF EXISTS class_schedules;
DROP TABLE IF EXISTS college_access_log;
DROP TABLE IF EXISTS college_students;
DROP TABLE IF EXISTS college_staff;
DROP TABLE IF EXISTS colleges;
DROP TABLE IF EXISTS hiring_candidates;
DROP TABLE IF EXISTS referral_conversions;
DROP TABLE IF EXISTS referral_clicks;
DROP TABLE IF EXISTS referrers;
DROP TABLE IF EXISTS referral_program;
DROP TABLE IF EXISTS enrollment_orders;
DROP TABLE IF EXISTS certificates;
DROP TABLE IF EXISTS certification_registrations;
DROP TABLE IF EXISTS certification_exams;
DROP TABLE IF EXISTS scholarship_applications;
DROP TABLE IF EXISTS scholarship_programs;
DROP TABLE IF EXISTS inquiries;
DROP TABLE IF EXISTS admin_audit_log;
