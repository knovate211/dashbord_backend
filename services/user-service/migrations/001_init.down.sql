-- DESTRUCTIVE: drops every user, profile, enrolment and quiz attempt. Only for
-- a local database you mean to reset; never run it against production.
-- Gateway tables reference users, so roll back the api-gateway migrations first.
DROP TABLE IF EXISTS user_quiz_attempts;
DROP TABLE IF EXISTS quiz_keys;
DROP TABLE IF EXISTS user_courses;
DROP TABLE IF EXISTS user_profiles;
DROP TABLE IF EXISTS users;
