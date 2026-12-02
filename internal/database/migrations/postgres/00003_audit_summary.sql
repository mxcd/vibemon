-- +goose Up
-- What an audit entry says in a sentence, with names (review round 1, findings 15 and 16).
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';
ALTER TABLE audit_log ADD COLUMN summary text NOT NULL DEFAULT '';
