-- name: InsertAuditEntry :exec
INSERT INTO audit_log (id, at, user_id, actor, real_actor, action, parameters, status, request_id, duration_ms, summary)
VALUES (sqlc.arg(id), sqlc.arg(at), sqlc.arg(user_id), sqlc.arg(actor), sqlc.arg(real_actor), sqlc.arg(action),
        sqlc.arg(parameters), sqlc.arg(status), sqlc.arg(request_id), sqlc.arg(duration_ms), sqlc.arg(summary));

-- name: ListAuditEntries :many
SELECT * FROM audit_log ORDER BY at DESC, id DESC LIMIT sqlc.arg(page_limit);

-- name: ListAuditEntriesOfUser :many
SELECT * FROM audit_log WHERE user_id = sqlc.arg(user_id) ORDER BY at DESC, id DESC LIMIT sqlc.arg(page_limit);
