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

-- The accounts of a pool for who may use it, in ONE statement that asks the credential itself: a
-- revocation and a new account between two reads would open that account to a key or lease that could
-- never use it. No row is "not authorized", one row with NULL an empty pool.

-- name: ListPoolAccountsForKey :many
SELECT pool_accounts.account_id FROM api_key_pools
JOIN api_keys ON api_keys.id = api_key_pools.api_key_id
JOIN users ON users.id = api_keys.user_id
LEFT JOIN pool_accounts ON pool_accounts.pool_id = api_key_pools.pool_id
WHERE api_key_pools.pool_id = sqlc.arg(pool_id) AND api_key_pools.api_key_id = sqlc.arg(api_key_id)
  AND users.active AND api_keys.revoked_at IS NULL
  AND (api_keys.expires_at IS NULL OR api_keys.expires_at > sqlc.arg(now));

-- lease_until is not asked for on purpose: a refusal here is a 401 that ends the run, and a lapsed
-- lease can be extended (its next request gets the 503 that says so). A key of the user that opens the
-- pool to the lease still does so after it expired.

-- name: ListPoolAccountsForLease :many
SELECT pool_accounts.account_id FROM lease_tokens
JOIN users ON users.id = lease_tokens.user_id
JOIN api_keys ON api_keys.user_id = lease_tokens.user_id
JOIN api_key_pools ON api_key_pools.api_key_id = api_keys.id AND api_key_pools.pool_id = lease_tokens.pool_id
LEFT JOIN pool_accounts ON pool_accounts.pool_id = api_key_pools.pool_id
WHERE lease_tokens.id = sqlc.arg(lease_id) AND lease_tokens.revoked_at IS NULL
  AND api_key_pools.pool_id = sqlc.arg(pool_id) AND users.active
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
