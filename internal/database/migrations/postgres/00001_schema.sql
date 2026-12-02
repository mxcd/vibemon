-- +goose Up
-- The schema of vibemon serve on PostgreSQL. The SQLite twin is migrations/sqlite/00001_schema.sql:
-- every table, column and constraint exists in both with the same names, and the queries in
-- internal/repository/queries are written in the SQL both understand (plan D3). IDs and times come
-- from Go.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

CREATE TABLE users (
    id            text        NOT NULL PRIMARY KEY CHECK (char_length(id) = 36),
    issuer        text        NOT NULL CHECK (issuer <> ''),
    subject       text        NOT NULL CHECK (subject <> ''),
    email         text        NOT NULL,
    name          text        NOT NULL,
    role          text        NOT NULL CHECK (role IN ('admin', 'user')),
    active        boolean     NOT NULL,
    created_at    timestamptz NOT NULL,
    updated_at    timestamptz NOT NULL,
    last_login_at timestamptz
);
CREATE UNIQUE INDEX users_issuer_subject ON users (issuer, subject);

CREATE TABLE api_keys (
    id           text        NOT NULL PRIMARY KEY CHECK (char_length(id) = 32),
    user_id      text        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    name         text        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
    scopes       text        NOT NULL CHECK (scopes <> ''),
    secret_hash  text        NOT NULL CHECK (secret_hash <> ''),
    created_at   timestamptz NOT NULL,
    expires_at   timestamptz,
    last_used_at timestamptz,
    revoked_at   timestamptz
);
CREATE INDEX api_keys_user ON api_keys (user_id);

CREATE TABLE account_owners (
    account_key text        NOT NULL PRIMARY KEY CHECK (account_key <> ''),
    user_id     text        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at  timestamptz NOT NULL
);
CREATE INDEX account_owners_user ON account_owners (user_id);

CREATE TABLE account_shares (
    account_key text        NOT NULL CHECK (account_key <> ''),
    user_id     text        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_by  text        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at  timestamptz NOT NULL,
    PRIMARY KEY (account_key, user_id)
);
CREATE INDEX account_shares_user ON account_shares (user_id);

CREATE TABLE audit_log (
    id          text        NOT NULL PRIMARY KEY CHECK (char_length(id) = 36),
    at          timestamptz NOT NULL,
    user_id     text,
    actor       text        NOT NULL,
    real_actor  text        NOT NULL,
    action      text        NOT NULL CHECK (action <> ''),
    parameters  text        NOT NULL,
    status      integer     NOT NULL,
    request_id  text        NOT NULL,
    duration_ms bigint      NOT NULL
);
CREATE INDEX audit_log_at ON audit_log (at);
CREATE INDEX audit_log_user ON audit_log (user_id, at);
