-- name: GetLogin :one
SELECT * FROM logins WHERE account_key = sqlc.arg(account_key);

-- name: LockLogin :one
SELECT *, (not_before IS NOT NULL AND not_before > clock_timestamp())::boolean AS waiting
FROM logins WHERE account_key = sqlc.arg(account_key) FOR UPDATE;

-- name: ListLogins :many
SELECT * FROM logins ORDER BY account_key;

-- name: GetTokenUse :one
-- In one statement, so that a rotation cannot commit between the two: whether the token was used,
-- and which account holds it, empty for none.
SELECT EXISTS (SELECT 1 FROM spent_logins s WHERE s.digest = sqlc.arg(digest)::text) AS spent,
    coalesce((SELECT l.account_key FROM logins l WHERE l.digest = sqlc.arg(digest)::text), '')::text AS holder;

-- name: SpendLogin :exec
INSERT INTO spent_logins (digest) VALUES (sqlc.arg(digest)) ON CONFLICT (digest) DO NOTHING;

-- name: PutLogin :exec
-- A sign-in: a new generation, and any attempt, wait and refusal ended. The import passes a wait.
INSERT INTO logins (account_key, login, digest, not_before)
VALUES (sqlc.arg(account_key), sqlc.arg(login), sqlc.arg(digest),
    clock_timestamp() + sqlc.narg(wait_seconds)::double precision * interval '1 second')
ON CONFLICT (account_key) DO UPDATE SET login = EXCLUDED.login, digest = EXCLUDED.digest,
    generation = nextval('login_generation'), rejected_generation = NULL, attempt = NULL, attempt_holder = NULL,
    attempt_at = NULL, not_before = EXCLUDED.not_before;

-- name: BeginAttempt :one
-- No row: the generation is gone, refused, waiting or taken, or has no refresh token.
UPDATE logins SET attempt = sqlc.arg(attempt)::text, attempt_holder = sqlc.arg(holder)::text, attempt_at = now()
WHERE account_key = sqlc.arg(account_key) AND generation = sqlc.arg(generation) AND attempt IS NULL
  AND rejected_generation IS DISTINCT FROM generation AND digest IS NOT NULL
  AND (not_before IS NULL OR not_before <= clock_timestamp())
RETURNING login, digest;

-- name: StoreLogin :execrows
-- Without StillActive on purpose: the holder of the attempt stores its pair whoever is active. The
-- old digest is spent only if the provider sent another refresh token.
WITH old AS (
    SELECT l.account_key, l.digest FROM logins AS l
    WHERE l.account_key = sqlc.arg(account_key) AND l.generation = sqlc.arg(generation) AND l.attempt = sqlc.arg(attempt)::text
    FOR UPDATE
), spent AS (
    INSERT INTO spent_logins (digest) SELECT old.digest FROM old WHERE old.digest <> sqlc.arg(digest)::text
    ON CONFLICT (digest) DO NOTHING
)
UPDATE logins SET login = sqlc.arg(login), digest = sqlc.arg(digest)::text, generation = nextval('login_generation'),
    attempt = NULL, attempt_holder = NULL, attempt_at = NULL, not_before = NULL
FROM old WHERE logins.account_key = old.account_key;

-- name: CloseAttempt :execrows
-- Without StillActive on purpose, for the holder's own attempt only.
UPDATE logins SET attempt = NULL, attempt_holder = NULL, attempt_at = NULL,
    not_before = clock_timestamp() + sqlc.arg(wait_seconds)::double precision * interval '1 second'
WHERE account_key = sqlc.arg(account_key) AND generation = sqlc.arg(generation) AND attempt = sqlc.arg(attempt)::text;

-- name: RejectLogin :execrows
-- Without StillActive on purpose, for the holder's own attempt only.
UPDATE logins SET attempt = NULL, attempt_holder = NULL, attempt_at = NULL, rejected_generation = generation
WHERE account_key = sqlc.arg(account_key) AND generation = sqlc.arg(generation) AND attempt = sqlc.arg(attempt)::text;

-- name: RemoveLogin :execrows
-- A login that may still be with the provider is spent, so that it cannot come back in a new row.
WITH gone AS (
    DELETE FROM logins WHERE account_key = sqlc.arg(account_key) RETURNING digest, attempt, not_before
), spent AS (
    INSERT INTO spent_logins (digest) SELECT gone.digest FROM gone
    WHERE gone.digest IS NOT NULL AND (gone.attempt IS NOT NULL OR gone.not_before > clock_timestamp())
    ON CONFLICT (digest) DO NOTHING
)
SELECT gone.digest FROM gone;

-- name: ResealLogin :execrows
UPDATE logins SET login = sqlc.arg(login) WHERE account_key = sqlc.arg(account_key) AND login = sqlc.arg(previous);

-- name: CountOpenAttempts :one
SELECT count(*) FROM logins WHERE attempt IS NOT NULL;

-- name: OldestOpenAttempt :one
SELECT coalesce(extract(epoch FROM clock_timestamp() - min(attempt_at)), 0)::float8 AS seconds
FROM logins WHERE attempt IS NOT NULL;

-- name: DeleteAllLogins :exec
DELETE FROM logins;
