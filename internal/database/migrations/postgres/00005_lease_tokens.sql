-- +goose Up
-- Lease tokens (docs/plan/impl/lease-tokens.md): a credential per unit of work, minted by a key of the
-- scope lease for the key's user, with the client's opaque label and a lease the client extends; and
-- their usage by model, kind and billing, which outlives runs.json. Kept 90 days after the lease ran
-- out (a revocation ends the lease). lease_usage has no foreign key: the proxy writes it from memory,
-- and housekeeping deletes it with its token. lease_batches records every batch of usage the proxy
-- moved in, in the same transaction, so a batch replayed after a crash is applied once.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

CREATE TABLE lease_tokens (
    id          text        NOT NULL PRIMARY KEY CHECK (char_length(id) = 32),
    user_id     text        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    label       text        NOT NULL CHECK (char_length(label) BETWEEN 1 AND 200),
    secret_hash text        NOT NULL CHECK (secret_hash <> ''),
    created_at  timestamptz NOT NULL,
    lease_until timestamptz NOT NULL,
    revoked_at  timestamptz,
    unmetered   bigint      NOT NULL DEFAULT 0
);
CREATE INDEX lease_tokens_user_label ON lease_tokens (user_id, label);
CREATE INDEX lease_tokens_lease_until ON lease_tokens (lease_until);

CREATE TABLE lease_usage (
    token_id       text    NOT NULL CHECK (char_length(token_id) = 32),
    model          text    NOT NULL CHECK (model <> ''),
    kind           text    NOT NULL CHECK (kind IN ('input', 'output', 'cache-read', 'cache-write')),
    billing        text    NOT NULL CHECK (billing IN ('list', 'billed')),
    tokens         bigint  NOT NULL,
    cost_micro_usd bigint  NOT NULL,
    unpriced       boolean NOT NULL,
    PRIMARY KEY (token_id, model, kind, billing)
);

CREATE TABLE lease_batches (
    id         text        NOT NULL PRIMARY KEY CHECK (char_length(id) = 32),
    applied_at timestamptz NOT NULL
);
