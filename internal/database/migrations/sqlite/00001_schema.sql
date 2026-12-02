-- +goose Up
-- The schema of vibemon serve on SQLite. The PostgreSQL twin is migrations/postgres/00001_schema.sql:
-- every table, column and constraint exists in both with the same names, and the queries in
-- internal/repository/queries are written in the SQL both understand (plan D3). IDs and times come
-- from Go.

CREATE TABLE users (
    id            TEXT     NOT NULL PRIMARY KEY CHECK (length(id) = 36),
    issuer        TEXT     NOT NULL CHECK (issuer <> ''),
    subject       TEXT     NOT NULL CHECK (subject <> ''),
    email         TEXT     NOT NULL,
    name          TEXT     NOT NULL,
    role          TEXT     NOT NULL CHECK (role IN ('admin', 'user')),
    active        BOOLEAN  NOT NULL,
    created_at    DATETIME NOT NULL,
    updated_at    DATETIME NOT NULL,
    last_login_at DATETIME
);
CREATE UNIQUE INDEX users_issuer_subject ON users (issuer, subject);

CREATE TABLE api_keys (
    id           TEXT     NOT NULL PRIMARY KEY CHECK (length(id) = 32),
    user_id      TEXT     NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    name         TEXT     NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    scopes       TEXT     NOT NULL CHECK (scopes <> ''),
    secret_hash  TEXT     NOT NULL CHECK (secret_hash <> ''),
    created_at   DATETIME NOT NULL,
    expires_at   DATETIME,
    last_used_at DATETIME,
    revoked_at   DATETIME
);
CREATE INDEX api_keys_user ON api_keys (user_id);

CREATE TABLE account_owners (
    account_key TEXT     NOT NULL PRIMARY KEY CHECK (account_key <> ''),
    user_id     TEXT     NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at  DATETIME NOT NULL
);
CREATE INDEX account_owners_user ON account_owners (user_id);

CREATE TABLE account_shares (
    account_key TEXT     NOT NULL CHECK (account_key <> ''),
    user_id     TEXT     NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_by  TEXT     NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at  DATETIME NOT NULL,
    PRIMARY KEY (account_key, user_id)
);
CREATE INDEX account_shares_user ON account_shares (user_id);

CREATE TABLE audit_log (
    id          TEXT     NOT NULL PRIMARY KEY CHECK (length(id) = 36),
    at          DATETIME NOT NULL,
    user_id     TEXT,
    actor       TEXT     NOT NULL,
    real_actor  TEXT     NOT NULL,
    action      TEXT     NOT NULL CHECK (action <> ''),
    parameters  TEXT     NOT NULL,
    status      INTEGER  NOT NULL,
    request_id  TEXT     NOT NULL,
    duration_ms INTEGER  NOT NULL
);
CREATE INDEX audit_log_at ON audit_log (at);
CREATE INDEX audit_log_user ON audit_log (user_id, at);
