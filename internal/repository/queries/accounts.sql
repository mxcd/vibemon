-- name: ClaimAccount :execrows
INSERT INTO account_owners (account_key, user_id, created_at)
VALUES (sqlc.arg(account_key), sqlc.arg(user_id), sqlc.arg(created_at))
ON CONFLICT (account_key) DO NOTHING;

-- name: GetAccountOwner :one
SELECT * FROM account_owners WHERE account_key = sqlc.arg(account_key);

-- name: ListAccountOwners :many
SELECT * FROM account_owners ORDER BY account_key LIMIT sqlc.arg(page_limit);

-- name: DeleteAccountOwner :exec
DELETE FROM account_owners WHERE account_key = sqlc.arg(account_key);

-- name: InsertShare :execrows
INSERT INTO account_shares (account_key, user_id, created_by, created_at)
VALUES (sqlc.arg(account_key), sqlc.arg(user_id), sqlc.arg(created_by), sqlc.arg(created_at))
ON CONFLICT (account_key, user_id) DO NOTHING;

-- name: DeleteShare :execrows
DELETE FROM account_shares WHERE account_key = sqlc.arg(account_key) AND user_id = sqlc.arg(user_id);

-- name: DeleteSharesOfAccount :exec
DELETE FROM account_shares WHERE account_key = sqlc.arg(account_key);

-- name: ListShares :many
SELECT * FROM account_shares ORDER BY account_key, user_id LIMIT sqlc.arg(page_limit);
