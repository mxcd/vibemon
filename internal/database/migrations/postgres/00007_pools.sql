-- +goose Up
-- Named pools: a set of accounts, and the API keys that reach exactly the accounts of their pools.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '60s';

CREATE TABLE pools (
    id         text        NOT NULL PRIMARY KEY CHECK (char_length(id) = 36),
    name       text        NOT NULL CHECK (name ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$'),
    title      text        NOT NULL CHECK (char_length(title) BETWEEN 1 AND 100),
    created_by text        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL
);
CREATE UNIQUE INDEX pools_name ON pools (name);

-- account_id is the id of a filing in the vault, not the vault key: an account that is removed and
-- filed again is not in the pool.
CREATE TABLE pool_accounts (
    pool_id    text        NOT NULL REFERENCES pools (id) ON DELETE CASCADE,
    account_id text        NOT NULL CHECK (char_length(account_id) = 36),
    created_by text        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (pool_id, account_id)
);

CREATE TABLE api_key_pools (
    api_key_id text        NOT NULL REFERENCES api_keys (id) ON DELETE CASCADE,
    pool_id    text        NOT NULL REFERENCES pools (id) ON DELETE CASCADE,
    created_by text        NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (api_key_id, pool_id)
);
CREATE INDEX api_key_pools_pool ON api_key_pools (pool_id);

-- A key is pooled or not from its making; a pooled key without a pool left reaches nothing.
ALTER TABLE api_keys ADD COLUMN pooled boolean NOT NULL DEFAULT false;
-- No foreign key on purpose: a pool that is gone must refuse the token, never read as "no pool".
ALTER TABLE lease_tokens ADD COLUMN pool_id text;
