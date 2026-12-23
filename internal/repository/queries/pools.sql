-- name: InsertPool :exec
INSERT INTO pools (id, name, title, created_by, created_at)
VALUES (sqlc.arg(id), sqlc.arg(name), sqlc.arg(title), sqlc.arg(created_by), sqlc.arg(created_at));

-- name: GetPool :one
SELECT * FROM pools WHERE id = sqlc.arg(id);

-- name: GetPoolByName :one
SELECT * FROM pools WHERE name = sqlc.arg(name);

-- name: ListPools :many
SELECT * FROM pools ORDER BY name LIMIT sqlc.arg(page_limit);

-- name: SetPoolTitle :execrows
UPDATE pools SET title = sqlc.arg(title) WHERE id = sqlc.arg(id);

-- name: DeletePool :execrows
DELETE FROM pools WHERE id = sqlc.arg(id);

-- name: InsertPoolAccount :execrows
INSERT INTO pool_accounts (pool_id, account_id, created_by, created_at)
VALUES (sqlc.arg(pool_id), sqlc.arg(account_id), sqlc.arg(created_by), sqlc.arg(created_at))
ON CONFLICT (pool_id, account_id) DO NOTHING;

-- name: DeletePoolAccount :execrows
DELETE FROM pool_accounts WHERE pool_id = sqlc.arg(pool_id) AND account_id = sqlc.arg(account_id);

-- name: DeleteAccountFromPools :execrows
DELETE FROM pool_accounts WHERE account_id = sqlc.arg(account_id);

-- The accounts of a pool for who is authorized on it, in ONE statement: a withdrawal and a new
-- account between two reads would open that account to a key that could never use it. No row is "not
-- authorized", one row with NULL an empty pool.

-- name: ListPoolAccountsForKey :many
SELECT pool_accounts.account_id FROM api_key_pools
JOIN api_keys ON api_keys.id = api_key_pools.api_key_id
LEFT JOIN pool_accounts ON pool_accounts.pool_id = api_key_pools.pool_id
WHERE api_key_pools.pool_id = sqlc.arg(pool_id) AND api_key_pools.api_key_id = sqlc.arg(api_key_id)
  AND api_keys.revoked_at IS NULL;

-- name: ListPoolAccountsForLease :many
SELECT pool_accounts.account_id FROM api_key_pools
JOIN api_keys ON api_keys.id = api_key_pools.api_key_id
LEFT JOIN pool_accounts ON pool_accounts.pool_id = api_key_pools.pool_id
WHERE api_key_pools.pool_id = sqlc.arg(pool_id) AND api_keys.user_id = sqlc.arg(user_id)
  AND api_keys.revoked_at IS NULL AND (',' || api_keys.scopes || ',') LIKE '%,lease,%';

-- name: ListPoolAccounts :many
SELECT * FROM pool_accounts ORDER BY pool_id, account_id;

-- name: InsertAPIKeyPool :execrows
INSERT INTO api_key_pools (api_key_id, pool_id, created_by, created_at)
VALUES (sqlc.arg(api_key_id), sqlc.arg(pool_id), sqlc.arg(created_by), sqlc.arg(created_at))
ON CONFLICT (api_key_id, pool_id) DO NOTHING;

-- name: DeleteAPIKeyPool :execrows
DELETE FROM api_key_pools WHERE api_key_id = sqlc.arg(api_key_id) AND pool_id = sqlc.arg(pool_id);

-- name: ListPoolsOfAPIKey :many
SELECT pools.* FROM pools JOIN api_key_pools ON api_key_pools.pool_id = pools.id
WHERE api_key_pools.api_key_id = sqlc.arg(api_key_id) ORDER BY pools.name;

-- name: ListAPIKeyPools :many
SELECT * FROM api_key_pools ORDER BY pool_id, api_key_id;

-- name: CountLeaseKeysOfUserOnPool :one
SELECT count(*) FROM api_key_pools JOIN api_keys ON api_keys.id = api_key_pools.api_key_id
WHERE api_key_pools.pool_id = sqlc.arg(pool_id) AND api_keys.user_id = sqlc.arg(user_id)
  AND api_keys.revoked_at IS NULL AND (',' || api_keys.scopes || ',') LIKE '%,lease,%';
