-- name: InsertLocalLogin :exec
INSERT INTO local_logins (user_id, password_hash) VALUES (sqlc.arg(user_id), sqlc.arg(password_hash));

-- name: GetLocalLoginByUsername :one
SELECT users.id, users.subject, local_logins.password_hash
FROM users JOIN local_logins ON local_logins.user_id = users.id
WHERE users.issuer = 'local' AND users.subject = sqlc.arg(username);

-- name: GetLocalLogin :one
SELECT users.id, users.subject, local_logins.password_hash
FROM users JOIN local_logins ON local_logins.user_id = users.id
WHERE users.id = sqlc.arg(id);

-- name: SetLocalPassword :execrows
UPDATE local_logins SET password_hash = sqlc.arg(new_hash) WHERE user_id = sqlc.arg(user_id);

-- name: SwapLocalPassword :execrows
UPDATE local_logins SET password_hash = sqlc.arg(new_hash)
WHERE user_id = sqlc.arg(user_id) AND password_hash = sqlc.arg(current_hash);
