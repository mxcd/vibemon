-- +goose Up
-- The usage history of serve's accounts (plan, scope 3): one row per account and poll, the windows'
-- percents as JSON by label. What history.jsonl holds on a desktop.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

CREATE TABLE usage_samples (
    account_key text        NOT NULL CHECK (account_key <> ''),
    at          timestamptz NOT NULL,
    gauges      text        NOT NULL,
    PRIMARY KEY (account_key, at)
);
CREATE INDEX usage_samples_at ON usage_samples (at);
