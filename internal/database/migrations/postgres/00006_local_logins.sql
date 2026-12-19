-- +goose Up
-- Local users: an admin creates them, they sign in with a user name and a password through
-- govengers/auth's password provider. Their users row has the issuer 'local' and the user name as
-- subject (lower case, so users_issuer_subject keeps names unique); the password hash lives here, out
-- of every read of users. A user's row goes with its user.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';
CREATE TABLE local_logins (
    user_id       text NOT NULL PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
    password_hash text NOT NULL CHECK (password_hash <> '')
);
