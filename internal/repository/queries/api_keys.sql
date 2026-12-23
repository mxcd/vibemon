-- name: InsertAPIKey :exec
INSERT INTO api_keys (id, user_id, name, scopes, secret_hash, created_at, expires_at, pooled)
VALUES (sqlc.arg(id), sqlc.arg(user_id), sqlc.arg(name), sqlc.arg(scopes), sqlc.arg(secret_hash), sqlc.arg(created_at),
        sqlc.arg(expires_at), sqlc.arg(pooled));

-- name: GetAPIKey :one
SELECT * FROM api_keys WHERE id = sqlc.arg(id);

-- name: ListAPIKeysOfUser :many
SELECT * FROM api_keys WHERE user_id = sqlc.arg(user_id) ORDER BY created_at DESC, id LIMIT sqlc.arg(page_limit);

-- name: RevokeAPIKey :execrows
UPDATE api_keys SET revoked_at = sqlc.arg(revoked_at)
WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(user_id) AND revoked_at IS NULL;

-- name: TouchAPIKey :exec
UPDATE api_keys SET last_used_at = sqlc.arg(last_used_at) WHERE id = sqlc.arg(id);

-- name: ListPooledAPIKeys :many
SELECT * FROM api_keys WHERE pooled AND revoked_at IS NULL ORDER BY created_at DESC, id LIMIT sqlc.arg(page_limit);
