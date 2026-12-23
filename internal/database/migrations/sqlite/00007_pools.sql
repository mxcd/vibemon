-- +goose Up
-- Named pools: a set of accounts, and the API keys that reach exactly the accounts of their pools.
CREATE TABLE pools (
    id         TEXT     NOT NULL PRIMARY KEY CHECK (length(id) = 36),
    name       TEXT     NOT NULL CHECK (length(name) BETWEEN 1 AND 63 AND name NOT GLOB '*[^a-z0-9-]*' AND name NOT GLOB '-*' AND name NOT GLOB '*-'),
    title      TEXT     NOT NULL CHECK (length(title) BETWEEN 1 AND 100),
    created_by TEXT     NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at DATETIME NOT NULL
);
CREATE UNIQUE INDEX pools_name ON pools (name);

-- account_id is the id of a filing in the vault, not the vault key: an account that is removed and
-- filed again is not in the pool.
CREATE TABLE pool_accounts (
    pool_id    TEXT     NOT NULL REFERENCES pools (id) ON DELETE CASCADE,
    account_id TEXT     NOT NULL CHECK (length(account_id) = 36),
    created_by TEXT     NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at DATETIME NOT NULL,
    PRIMARY KEY (pool_id, account_id)
);

CREATE TABLE api_key_pools (
    api_key_id TEXT     NOT NULL REFERENCES api_keys (id) ON DELETE CASCADE,
    pool_id    TEXT     NOT NULL REFERENCES pools (id) ON DELETE CASCADE,
    created_by TEXT     NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    created_at DATETIME NOT NULL,
    PRIMARY KEY (api_key_id, pool_id)
);
CREATE INDEX api_key_pools_pool ON api_key_pools (pool_id);

-- A key is pooled or not from its making; a pooled key without a pool left reaches nothing.
ALTER TABLE api_keys ADD COLUMN pooled BOOLEAN NOT NULL DEFAULT FALSE;
-- No foreign key on purpose: a pool that is gone must refuse the token, never read as "no pool".
ALTER TABLE lease_tokens ADD COLUMN pool_id TEXT;
