-- +goose Up
-- The usage history of serve's accounts (plan, scope 3): one row per account and poll, the windows'
-- percents as JSON by label. What history.jsonl holds on a desktop.
CREATE TABLE usage_samples (
    account_key TEXT     NOT NULL CHECK (account_key <> ''),
    at          DATETIME NOT NULL,
    gauges      TEXT     NOT NULL,
    PRIMARY KEY (account_key, at)
);
CREATE INDEX usage_samples_at ON usage_samples (at);
