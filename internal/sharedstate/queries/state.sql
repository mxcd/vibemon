-- name: GetDocument :one
SELECT body FROM documents WHERE name = sqlc.arg(name);

-- name: ListDocuments :many
SELECT * FROM documents ORDER BY name;

-- name: PutDocument :exec
INSERT INTO documents (name, body) VALUES (sqlc.arg(name), sqlc.arg(body))
ON CONFLICT (name) DO UPDATE SET body = EXCLUDED.body;

-- name: DeleteAllDocuments :exec
DELETE FROM documents;

-- name: ListRuns :many
SELECT * FROM runs;

-- name: PutRun :exec
INSERT INTO runs (id, body) VALUES (sqlc.arg(id), sqlc.arg(body)) ON CONFLICT (id) DO UPDATE SET body = EXCLUDED.body;

-- name: DeleteRuns :exec
DELETE FROM runs WHERE id = ANY(sqlc.arg(ids)::text[]);

-- name: DeleteAllRuns :exec
DELETE FROM runs;

-- name: Dispatch :execrows
-- One statement: the process is active, the run is written with its account and the request has its
-- row. No row changed: the request is not sent.
WITH active AS (
    SELECT l.epoch FROM leadership AS l WHERE l.epoch = sqlc.arg(epoch) AND l.until > clock_timestamp() FOR SHARE
), run AS (
    INSERT INTO runs (id, body) SELECT sqlc.arg(run_id)::text, sqlc.arg(run)::text FROM active
    ON CONFLICT (id) DO UPDATE SET body = EXCLUDED.body
)
INSERT INTO requests (id, run_id, user_id, account_key, epoch)
SELECT sqlc.arg(id)::text, sqlc.arg(run_id)::text, sqlc.arg(user_id)::text, sqlc.arg(account_key)::text, active.epoch FROM active
ON CONFLICT (id) DO UPDATE SET account_key = EXCLUDED.account_key;

-- name: FinishRequest :execrows
-- Without StillActive on purpose, for the process's own request only.
UPDATE requests SET result = sqlc.arg(result)::text WHERE id = sqlc.arg(id) AND result IS NULL;

-- name: ListEarlierRequests :many
SELECT * FROM requests WHERE epoch < sqlc.arg(epoch) ORDER BY started_at, id;

-- name: DeleteRequests :exec
DELETE FROM requests WHERE id = ANY(sqlc.arg(ids)::text[]);
