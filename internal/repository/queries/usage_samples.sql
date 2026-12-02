-- name: InsertUsageSample :execrows
INSERT INTO usage_samples (account_key, at, gauges)
VALUES (sqlc.arg(account_key), sqlc.arg(at), sqlc.arg(gauges))
ON CONFLICT (account_key, at) DO NOTHING;

-- name: ListUsageSamplesSince :many
SELECT * FROM usage_samples WHERE at >= sqlc.arg(since) ORDER BY at, account_key LIMIT sqlc.arg(page_limit);

-- name: DeleteUsageSamplesBefore :execrows
DELETE FROM usage_samples WHERE at < sqlc.arg(before);

-- name: CountUsageSamples :one
SELECT count(*) FROM usage_samples;
