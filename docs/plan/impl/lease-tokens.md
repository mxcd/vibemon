# Lease tokens: run tokens as leases, usage by label (package V-L1)

The package as holo's plan lead wrote it for vibemon on 03.12.2026 (govengers/holo
`docs/plan/impl/vibemon-lease-package.md`, owner decision D37), copied here unchanged below the
line, so vibemon's plan holds what its code follows. The implementation's notes come first.

## Implementation notes (V-L1, 04.12.2026)

- **Routes, payloads, status codes and the token form are the spec's.** One addition: the extend
  route needs a JSON body (livewire decodes every mutation's body); `{}` takes the default lease, a
  request without a body is a 400.
- **Where the usage lives until it is written, and how it is written exactly once:** each lease run
  holds the increments not yet taken (`run.Pending`, `run.PendingUnmetered`, kept in `runs.json`).
  `LeaseService.Flush` (every 30 s, `cmd/vibemon` `startLeaseKeeping`) asks core for a batch
  (`TakeLeaseBatch`): the oldest batch not yet acknowledged, else a new one of every run's pending
  usage, with a random 32-hex id. Core answers a batch, new or one answered before, only once a save of
`runs.json` holding it succeeded. The batch is
  applied in one transaction that records its id in `lease_batches` first; an id recorded already
  adds nothing. After the commit core forgets the batch (`AckLeaseBatch`). So a crash after the commit
  replays the batch from `runs.json` and the database skips it; a rollback or a crash before the
  commit leaves the batch with core, which answers it again; one save of `runs.json` at a time keeps
  an older copy from overwriting the batch. At the exit the last `runs.json` holds the pending usage
  and every unacknowledged batch, and core takes nothing after it (a flush in progress then either
  committed, which the next start skips, or not, which it applies).
- **A usage read** shares a lock with the flush (the flush from the take to the acknowledgement). The
  flush takes it before it takes a connection; a read on SQLite holds no connection while it waits,
  one on PostgreSQL holds its read transaction's and waits 5 s at most (then a 400 "the server is
  busy: try again in a moment", livewire's mapping of model.ErrBusy; on GET /usage it is transient
  and the client retries it, while a 409 keeps its meaning of a gone token on the extend route),
  so the two never wait for each other in a circle. The read adds the database, the pending usage,
  and each unacknowledged batch the database does not record (one it records is a replay waiting for
  the next flush). It reads the tokens from the database first and what is in flight second; a
  request checks its token again once it counts as in flight, so `final` never misses a request
  admitted before a revocation or a lapse; the lapse is judged as of a time taken before what is in
  flight is read, since a request that enters later checks its token later still. There is no separate write at a revocation or a lapse:
  the 30 s pass covers both, and a read always adds what is not written.
- **A revocation ends the lease** (`lease_until` becomes the revocation's time when that is
  earlier), so "90 days after the revocation or the lapse" is one column: housekeeping (hourly)
  deletes the tokens whose `lease_until` is older than 90 days, and their usage.
- **`retain`** runs in core's own saver loop once a minute, without any configuration: a key's run
  goes at its expiry, a lease run once its usage was taken and 24 hours after its lease as last
  admitted (a token revived within that keeps its account); nothing with a request in flight.
- **Unmetered:** an answer the meter cannot read counts one; a Claude stream without its last
  `message_delta` counts one and keeps its first counts (the meter marks it `partial`).
- **`serve` needs the IdP now:** without the run token endpoints, keys and lease tokens are the only
  credentials, and keys are made in a browser session. `server.json` is optional; one that names
  `endpoints` or `usageKeepDays` is refused with what replaced them.
- **The cap of 256:** a mint locks its user's row (`UPDATE users SET id = id`) before it counts, so
  mints of one user count and insert one after the other until their mutation commits (SQLite's
  write lock serializes them anyway); an extension takes no lock and counts nothing.
- **Every mint, extension and revocation is an audit entry** (livewire audits every mutation).

---

# vibemon package V-L1: run tokens as leases, usage by label, the old holo contract removed

A work package for `mxcd/vibemon`, written by holo's plan lead on 03.12.2026 for the owner's
decision D37 (holo's `holo-factory.md`, A3). It is handed to an implementer in mxcd/vibemon as
one pull request against its `main`; that implementer copies it into vibemon's own plan (as the
next decisions and phase of `docs/plan/impl/server-api-oidc.md`, or a file of its own beside it)
in the same pull request. holo's side is its package P2-W21 (`holo-factory-phase-2.md`, C24) and
its contract is Part A's A7.16; where the two read differently, A7.16 is changed first.

Read at `origin/main` 7229291 (v0.5.1, deployed at vibemon.mxcd.de). Paths are vibemon's.

## 1. The decision, in vibemon's words

vibemon knows nothing of holo. A client (holo is one, any other may be) holds an API key of a
vibemon user with the new scope `lease`, and with it asks vibemon for a token per unit of work:
a lease with a label the client chooses. The client extends the lease while its work lives,
revokes the token when the work ended, and reads the usage of its tokens by label. The proxy
admits a token whose lease runs and counts every request under it. vibemon never calls a client.

## 2. What exists today, and what is missing

- API keys: table `api_keys` (`internal/database/migrations/postgres/00001_schema.sql:23-34`),
  made only in a browser session (`CanManageKeys`, `internal/authorization/authorization.go:64-69`;
  `APIKeyService.Create`, `internal/service/api_key.go:81-109`), scopes `read`, `write`,
  `inference` (`internal/model/model.go:63-69`; their permissions `authorization.go:28-46`).
- The proxy admits a `vmk_` key with `inference` (`internal/core/serve.go:383-386,265-266`) and
  otherwise reads the credential as a `vmr1` run token (`serve.go:387-412`).
- Usage is counted per run in memory (`recordUsage`, `internal/core/runs.go:346-410`) and kept
  in `runs.json` (`runs.go:292-329`); no table holds it, and no route reads it by key, label or
  token (`GET /overview`, `internal/controller/registry.go:73-75`, answers every run without a
  filter, in the types of `internal/api/api.go:61-78`).
- Missing: a scope for leases, any token mint, extension or revocation, any usage read by
  label, a usage record that outlives `runs.json`'s retention, and a statement of when a token's
  usage is complete.
- The old holo contract still runs at start: `firstGrants` and `holoLoops`
  (`internal/core/serveapi.go:112-113`), the whole of `internal/core/holo.go` (grants poll,
  usage push), and in `internal/core/runtoken.go` the `vmr1` check, `parseRunToken` and
  `cmdRunToken` (wired in `internal/core/cli.go:76-77,151`); its `runToken` struct is not the old
  contract's alone: the key path builds one per request (`internal/core/servekeys.go:91,119`) and
  the proxy reads it from the context (`internal/core/serveproxy.go:52,270`), so it stays (moved
  beside the key path) and becomes the lease token's run as well; the configuration of endpoints with `holo` blocks and token
  secrets (`internal/core/serve.go:30-60,101-104,165,174-228,250-256,286-324,387-440`), the run
  fields `KeyID`, `EndpointID`, `Seq`, `Acked`, `Refused` and the ended list
  (`internal/core/runs.go:28-36,66,74,89-103,258-263,308-313`) with what shows the endpoint of a
  run: `model.PoolRun.EndpointID` (`internal/model/pool.go:57`), `api.RunItem.EndpointID`
  (`internal/api/api.go:72`), `toRunItem` (`internal/controller/mapping.go:46`), `openapi.yaml:937`,
  `web/src/api/types.ts:187`, and `internal/core/runs_test.go:38,224`, its metrics
  (`internal/core/metrics.go:36,42-45,161-166,184-191,206-209`), its deployment
  (the comment of `docker/vibemon.Dockerfile:35-36`, `deploy/server.example.json`, `deploy/kubernetes/configmap.yaml`,
  `deploy/kubernetes/secret.example.yaml:23-36`, `deploy/kubernetes/deployment.yaml:5-7,91-101`,
  `deploy/prometheus/rules.yml:39-49` with `rules_test.yml`) and its documentation (README
  :497-518, :552-598, :647, :703-712, :754-773; `CLAUDE.md:183,187,217-239`).
- A defect to fix on the way: run records are trimmed only by `retain`
  (`internal/core/holo.go:404-434`), which only `holoLoops` calls, and `holoLoops` returns at
  once without a holo endpoint (`holo.go:54`): without holo `runs.json` grows for ever.

## 3. The contract

All routes under `/api/v1` on the public listener, with `Authorization: Bearer <key>` (or
`X-API-Key`), as every route of the API (`internal/authentication/authentication.go:122-127`).

| Route | Needs | Does |
|-------|-------|------|
| `POST /tokens` `{label, leaseSeconds}` | a key with the scope `lease` | mints a token for the key's user. `label`: 1 to 200 characters of `[A-Za-z0-9._:-]`, the client's and opaque to vibemon. `leaseSeconds`: 60 to 3600, 900 when absent. Answers 201 `{id, token, label, leaseUntil}`; the token's text is answered once and stored as a hash, like a key's. At most 256 tokens minted per user whose lease runs and that are not revoked: a 409 beyond |
| `POST /tokens/{id}/extend` `{leaseSeconds}` | the scope `lease`, the token's user | sets `leaseUntil` to now plus `leaseSeconds` (60 to 3600, 900 when absent), also for a token whose lease ran out and that is not revoked: it is revived, and a revival does not count against the cap of 256 (the cap bounds what a user can mint; a revived token was minted under it, and refusing a revival would turn capacity into a cut session). Refusing a revival would protect nothing, since the same key can mint a new token. 200 `{id, leaseUntil}`; a 409 for a revoked token; 404 for an unknown id or another user's |
| `DELETE /tokens/{id}` | the scope `lease`, the token's user | revokes it: from the next request on the proxy refuses it. Requests in flight are not cancelled: they end with their client (the client revokes after its session is gone), and their usage is counted when they end. 204, also for a token revoked or lapsed before; 404 for an unknown id or another user's |
| `GET /usage?label=<label>` | the scope `lease` | `{label, final, unmetered, entries: [{model, kind, billing, tokens, costMicroUsd, unpriced}]}`: the totals over every token of the key's user with that label, whatever account answered; `kind` of `input`, `output`, `cache-read`, `cache-write`; `billing` `list` (a subscription account answered) or `billed` (an API key did); `unpriced` true when a line's model has no price (its cost an upper bound). `final` is true while every token of the label is revoked or lapsed and none has a request in flight: the label is quiet now (a later revival or mint under it would make it false again; holo makes none for a stopped worker's label). `unmetered` counts the requests of those tokens whose usage is not complete: unreadable (today `recordUsage` drops them, `internal/core/runs.go:347-348`, for example a Codex answer that ended before its last event, which carries the usage), or read without its terminal usage event (a Claude stream without its last `message_delta`, which the meter accepts with the first counts, `internal/core/meter.go:224`; its partial counts are kept in the totals): the totals are complete only when it is zero. An unknown label answers an empty list with `final` true and `unmetered` 0. Every request that completed before the read is in it |

The routes are livewire declarations like the rest of the API (`internal/controller/registry.go`),
so they answer only livewire's closed set of errors: 400, 403, 404 and 409, no 410, 429 or 503
(the mapping is `internal/controller/registry.go:292-306`; `ErrBusy` already becomes a 400 there).
A 409 is livewire's plain `Conflict()`: vibemon's pinned livewire v1.1.0 (`go.mod:10`) has no
`ConflictBecause`, and holo needs no reason, since each route has one 409 only. A refused key, an
expired one or a deactivated user's is a 401 before any route runs (`APIKeyService.Resolve`,
`internal/service/api_key.go:148-177`), and a key without `lease` a 403; holo handles both as a
refused key.

Rules:

- A token belongs to the user of the key that minted it, not to the key: any `lease` key of that
  user extends, revokes and reads it, and revoking the minting key ends no token (a client
  rotates its key without cutting a live session). The proxy refuses a deactivated user's tokens
  at once. A leaked key's tokens are bounded by their lease: an hour at most without an extension.
- The token's form is part of the contract, because a client redacts it by its form when it no
  longer holds its value (holo's relay plan, R15.3): `vmt_`, the token's id as 32 lowercase
  hexadecimal digits, a dot, and 43 base64url characters (32 random bytes), the form of a key
  (`vmk_`, `internal/service/api_key.go:61-65,108`) with its own prefix.
- The proxy admits a token while it is not revoked, its lease runs and its user is active. It
  answers a revoked or unknown token, or a deactivated user's, with 401 (`authentication_error`),
  and a token whose lease ran out but that is not revoked with a retryable 503
  (`overloaded_error`, `Retry-After: 30`), a refusal of its own beside `no-account`
  (`internal/core/serve.go:264`): the client may revive it, and a harness waits on a 503 where a
  401 would make it ask for a login. One token is
  one run: the run id is the token's id, so a token's requests stay on one account by the rules
  that hold today (`pickFor`, `internal/core/runs.go:123-192`; `runsPerAccount`,
  `internal/core/serve.go:47`), over the accounts the token's user may use (`UsableAccounts`,
  `internal/service/pool.go:165-192`). A Codex request, which has no session id, needs nothing
  more: the token is the run.
- The per-request bounds for a token: `runInflight` (16 requests in flight per run,
  `internal/core/serve.go:48`) per token, and the server's `maxInflight`; not `userInflight`,
  which the key path applies per user (`internal/core/servekeys.go:149`) and which would cap a
  whole factory, all of whose tokens belong to one vibemon user, at 16 requests at once; and not
  `keyRunsMaximum` (32 live runs per key, `servekeys.go:43,162`), which the bound of 256 live
  tokens replaces. holo bounds its sessions itself (its `max_sessions`). Open to vibemon's owner.
- The scope `lease` opens these four routes and nothing else; it does not open inference with
  the key itself nor any other route. `NormalizeScopes` and the dashboard's key dialog learn it.
- Usage of a token is stored in the database (a table keyed by token, model, kind and billing,
  with tokens, cost in millionths of a US dollar and `unpriced`), written from the in-memory
  counts at least every 30 s and when a token is revoked or lapses, and read by
  `GET /usage` together with what the process holds unwritten; a request in flight is counted
  when it ends, which is why `final` waits for none to be in flight; a request whose usage cannot
  be read is counted in `unmetered` instead of dropped. It outlives `runs.json`.
- Tokens and their usage are kept 90 days after their revocation or lapse, then deleted by a
  housekeeping pass that also runs `retain` for `runs.json` (the defect of section 2).
- Who sees what of a shared account in the dashboard stays as today (`pool.go:115-129`);
  `GET /usage` answers only the caller's own tokens.

## 4. What goes

Everything of section 2's "the old holo contract": `holo.go` whole and `runtoken.go` but its `runToken` struct (which moves beside the key path), the
`endpoints` and `holo` configuration, their admission path and refusal reasons, the run fields
and the ended list, the grants and usage metrics and their alert rules, the deployment's holo
keys and token secrets, the README's and `CLAUDE.md`'s holo sections, and the tests that pin
them (`holo_test.go`, `runtoken_test.go`, and their parts in `runs_test.go`, `serve_test.go`,
`serveproxy_test.go`, `serveapi_test.go`, `metrics_test.go`, `cmd/vibemon/inference_test.go`,
`internal/service/service_test.go`). A configuration file that still names `endpoints` or
`holo` is refused at start with a message that names this package's replacement, so a deployment
that was not updated fails loudly.

## 5. Tests (plain `testing`, `internal/testdatabase` on SQLite and PostgreSQL)

- The service: a mint with and without `leaseSeconds`, the bounds 60 and 3600, a label outside
  its pattern, the 257th live token (409); the token's text matches the form of section 3; an
  extension of a live and of a lapsed token (200 both, the lapsed one admitted again, also with
  256 other live tokens), of a revoked one (409) and of another user's (404); every route with a
  revoked or expired key and with a deactivated user's key (401) and with a key without `lease`
  (403); a revocation twice (204, 204); a key without `lease` is
  403 on all four routes; a second `lease` key of the same user extends and revokes the first
  key's token, and revoking the first key leaves the token admitted.
- The proxy, against the existing stub upstream: a live token is admitted and its usage counted
  under its id; a lapsed token gets a 503 with `Retry-After`, a revoked one a 401; the 17th request in flight of one token is refused and two tokens of one user
  have 17 in flight together; a revoked, a lapsed and a deactivated user's token are refused before anything
  goes upstream; two tokens of one user are two runs.
- The usage read: `final` false while a token of the label is live or has a request in flight,
  true once the last is revoked and its answers ended; a streamed answer the client abandons
  before its usage event counts one in `unmetered`; totals per model, kind and billing over two tokens of one label, a line that
  moved from a subscription account to a key account (two billings), `unpriced`, nothing of
  another user's token with the same label, and a request that completed just before the read
  is in its answer.
- Start: a configuration with `endpoints` or `holo` is refused; `runs.json` is trimmed without
  any holo configuration.
- `just check` green; the deployment's examples and rules updated and `promtool` tests green.

## 6. Out of scope

Global accounts for every user (D37 names them; today an account without an owner is the
admins', `internal/service/pool.go:96-103`), changes to the dashboard beyond the scope in the
key dialog, a token's whole-life bound (D37: a run of hours keeps its token while its client
extends it), and anything holo-specific: the label is opaque.

## 7. holo's side, for the reviewer

holo mints before its claim's locks with `leaseSeconds` 900 and only when the claim has work,
revokes a token its claim did not use, extends every 30 s pass when less than 600 s are left and
the run still holds its lease (also a lapsed token), stops its worker on a 404 or 409 to an
extension, treats a 401 or 403 on any call as a refused key, revokes after the worker stopped
(204 and 404 are done), and pulls the usage of a settled token at each pass until `final`,
marking it incomplete when `unmetered` is above zero (A7.16).
