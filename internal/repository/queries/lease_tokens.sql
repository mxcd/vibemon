-- name: InsertLeaseToken :exec
INSERT INTO lease_tokens (id, user_id, label, secret_hash, created_at, lease_until, pool_id)
VALUES (sqlc.arg(id), sqlc.arg(user_id), sqlc.arg(label), sqlc.arg(secret_hash), sqlc.arg(created_at), sqlc.arg(lease_until), sqlc.arg(pool_id));

-- name: GetLeaseToken :one
SELECT * FROM lease_tokens WHERE id = sqlc.arg(id);

-- name: CountLiveLeaseTokensOfUser :one
SELECT count(*) FROM lease_tokens
WHERE user_id = sqlc.arg(user_id) AND revoked_at IS NULL AND lease_until > sqlc.arg(now);

-- name: ExtendLeaseToken :execrows
UPDATE lease_tokens SET lease_until = sqlc.arg(lease_until)
WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(user_id) AND revoked_at IS NULL;

-- name: RevokeLeaseToken :execrows
UPDATE lease_tokens
SET revoked_at = sqlc.arg(revoked_at),
    lease_until = CASE WHEN lease_until < sqlc.arg(revoked_at) THEN lease_until ELSE sqlc.arg(revoked_at) END
WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(user_id) AND revoked_at IS NULL;

-- name: ListLeaseTokensOfLabel :many
SELECT * FROM lease_tokens WHERE user_id = sqlc.arg(user_id) AND label = sqlc.arg(label) ORDER BY id;

-- name: ListLeaseUsageOfLabel :many
SELECT lease_usage.* FROM lease_usage JOIN lease_tokens ON lease_tokens.id = lease_usage.token_id
WHERE lease_tokens.user_id = sqlc.arg(user_id) AND lease_tokens.label = sqlc.arg(label)
ORDER BY lease_usage.token_id, lease_usage.model, lease_usage.kind, lease_usage.billing;

-- name: AddLeaseUsage :exec
INSERT INTO lease_usage (token_id, model, kind, billing, tokens, cost_micro_usd, unpriced)
VALUES (sqlc.arg(token_id), sqlc.arg(model), sqlc.arg(kind), sqlc.arg(billing), sqlc.arg(tokens), sqlc.arg(cost_micro_usd), sqlc.arg(unpriced))
ON CONFLICT (token_id, model, kind, billing) DO UPDATE
SET tokens = lease_usage.tokens + excluded.tokens,
    cost_micro_usd = lease_usage.cost_micro_usd + excluded.cost_micro_usd,
    unpriced = lease_usage.unpriced OR excluded.unpriced;

-- name: AddLeaseUnmetered :exec
UPDATE lease_tokens SET unmetered = unmetered + sqlc.arg(unmetered) WHERE id = sqlc.arg(id);

-- name: DeleteLeaseTokensBefore :execrows
DELETE FROM lease_tokens WHERE lease_until < sqlc.arg(before);

-- name: DeleteOrphanLeaseUsage :execrows
DELETE FROM lease_usage WHERE token_id NOT IN (SELECT id FROM lease_tokens);

-- name: LockLeaseOwner :exec
-- Locks the user's row until the transaction ends (PostgreSQL; SQLite's write lock serializes
-- already), so a count and an insert of the user's tokens are one step.
UPDATE users SET id = id WHERE id = sqlc.arg(id);

-- name: InsertLeaseBatch :execrows
INSERT INTO lease_batches (id, applied_at) VALUES (sqlc.arg(id), sqlc.arg(applied_at)) ON CONFLICT (id) DO NOTHING;

-- name: CountLeaseBatch :one
SELECT count(*) FROM lease_batches WHERE id = sqlc.arg(id);

-- name: DeleteLeaseBatchesBefore :execrows
DELETE FROM lease_batches WHERE applied_at < sqlc.arg(before);
