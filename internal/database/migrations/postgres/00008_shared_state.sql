-- +goose Up
-- The state replicas share: who is active, the logins, the documents, the runs and the requests under
-- way. From here on two versions run next to each other at a rollout, so a later migration has to
-- work with the version before it.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

-- One row says who is active. All its times are the database's.
CREATE TABLE leadership (
    only_row    boolean     NOT NULL PRIMARY KEY DEFAULT true CHECK (only_row),
    phase       text        NOT NULL DEFAULT 'new' CHECK (phase IN ('new', 'importing', 'in use')),
    imported_at timestamptz,
    epoch       bigint      NOT NULL DEFAULT 0,
    holder      text        NOT NULL DEFAULT '',
    address     text        NOT NULL DEFAULT '',
    secret      text        NOT NULL DEFAULT '',
    until       timestamptz NOT NULL DEFAULT '-infinity',
    released    bigint      NOT NULL DEFAULT 0 -- the last epoch its holder handed over
);
INSERT INTO leadership DEFAULT VALUES;

-- A login is sealed. digest is the hash of its refresh token: one token never lies in two rows. A
-- login without a refresh token has none, and no attempt is opened for it.
CREATE SEQUENCE login_generation;
CREATE TABLE logins (
    account_key         text   NOT NULL PRIMARY KEY CHECK (account_key <> ''),
    login               text   NOT NULL CHECK (login LIKE 'v1.%'),
    digest              text   UNIQUE,
    generation          bigint NOT NULL DEFAULT nextval('login_generation'),
    rejected_generation bigint, -- equal to generation: a person has to sign in
    attempt             text,
    attempt_holder      text,
    attempt_at          timestamptz,
    not_before          timestamptz, -- no new attempt before
    CHECK ((attempt IS NULL) = (attempt_holder IS NULL) AND (attempt IS NULL) = (attempt_at IS NULL))
);
-- The digests of refresh tokens that were used, so that an old copy is never used again.
CREATE TABLE spent_logins (
    digest   text        NOT NULL PRIMARY KEY,
    spent_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE documents (
    name text NOT NULL PRIMARY KEY CHECK (name IN ('vault', 'fleet', 'preferences', 'meter')),
    body text NOT NULL CHECK (body LIKE 'v1.%')
);
CREATE TABLE runs (
    id   text NOT NULL PRIMARY KEY,
    body text NOT NULL
);
CREATE TABLE requests (
    id          text        NOT NULL PRIMARY KEY,
    run_id      text        NOT NULL,
    user_id     text        NOT NULL,
    account_key text        NOT NULL,
    epoch       bigint      NOT NULL,
    started_at  timestamptz NOT NULL DEFAULT now(),
    result      text -- written only by a process that is no longer active
);
