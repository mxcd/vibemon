-- +goose Up
-- What an audit entry says in a sentence, with names (review round 1, findings 15 and 16).
ALTER TABLE audit_log ADD COLUMN summary TEXT NOT NULL DEFAULT '';
