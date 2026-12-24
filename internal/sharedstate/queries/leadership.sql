-- name: ReadClock :one
-- Asked before a try to become active: the first clock of the next active one.
SELECT clock_timestamp()::timestamptz AS now;

-- name: BecomeActive :one
UPDATE leadership SET epoch = epoch + 1, phase = 'in use', holder = sqlc.arg(holder), address = sqlc.arg(address),
    secret = sqlc.arg(secret), until = clock_timestamp() + interval '10 seconds'
WHERE phase <> 'importing' AND until <= clock_timestamp()
RETURNING epoch, clock_timestamp()::timestamptz AS now;

-- name: StayActive :one
UPDATE leadership SET until = clock_timestamp() + interval '10 seconds'
WHERE epoch = sqlc.arg(epoch) AND until > clock_timestamp()
RETURNING clock_timestamp()::timestamptz AS now;

-- name: HandOver :execrows
-- released tells a handover from a time that ran out, also after the next one won: it finishes what
-- it took.
UPDATE leadership SET until = clock_timestamp(), released = epoch WHERE epoch = sqlc.arg(epoch) AND until > clock_timestamp();

-- name: StillActive :one
-- In the transaction of the write it protects: a change of the active one waits for it.
SELECT epoch FROM leadership WHERE epoch = sqlc.arg(epoch) AND until > clock_timestamp() FOR SHARE;

-- name: ReadLeadership :one
-- What a standby looks at. gone_seconds is how long ago the last one's time ran out, negative while
-- it runs, and huge while there never was one ('-infinity' is not subtracted from).
SELECT phase, imported_at, epoch, holder, address, secret, released,
    extract(epoch FROM clock_timestamp() - greatest(until, 'epoch'::timestamptz))::double precision AS gone_seconds
FROM leadership;

-- name: LockLeadership :one
SELECT phase, imported_at, (until > clock_timestamp())::boolean AS active FROM leadership FOR UPDATE;

-- name: StartImport :exec
UPDATE leadership SET phase = 'importing';

-- name: CompleteImport :exec
UPDATE leadership SET phase = 'in use', imported_at = clock_timestamp();
