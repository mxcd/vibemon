-- name: GetUser :one
SELECT * FROM users WHERE id = sqlc.arg(id);

-- name: GetUserBySubject :one
SELECT * FROM users WHERE issuer = sqlc.arg(issuer) AND subject = sqlc.arg(subject);

-- name: InsertUser :exec
INSERT INTO users (id, issuer, subject, email, name, role, active, created_at, updated_at, last_login_at)
VALUES (sqlc.arg(id), sqlc.arg(issuer), sqlc.arg(subject), sqlc.arg(email), sqlc.arg(name), sqlc.arg(role),
        sqlc.arg(active), sqlc.arg(created_at), sqlc.arg(updated_at), sqlc.arg(last_login_at));

-- name: UpdateUserLogin :exec
UPDATE users
SET email = sqlc.arg(email), name = sqlc.arg(name), role = sqlc.arg(role), last_login_at = sqlc.arg(last_login_at),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id);

-- name: ListUsers :many
SELECT * FROM users ORDER BY email, id LIMIT sqlc.arg(page_limit);

-- name: SetUserRole :execrows
UPDATE users SET role = sqlc.arg(role), updated_at = sqlc.arg(updated_at) WHERE id = sqlc.arg(id);

-- name: SetUserActive :execrows
UPDATE users SET active = sqlc.arg(active), updated_at = sqlc.arg(updated_at) WHERE id = sqlc.arg(id);

-- name: CountActiveAdmins :one
SELECT count(*) FROM users WHERE role = 'admin' AND active;

-- name: LockAdmins :exec
UPDATE users SET updated_at = updated_at WHERE role = 'admin';
