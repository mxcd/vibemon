# Review of `server-mode.md`, round 1 (correctness and buildability)

**Verdict: REJECT. 1 BLOCKER, 8 MAJOR, 9 MINOR.**

Reviewed 02.12.2026: `docs/plan/impl/server-mode.md` at 0ffe207 (branch `plan/server-mode`), against
the code at d589294, holo's Part A (A7.16, A7.1, A5) and phase 2 (C5, C7.6, C8, C10, C19) on
`plan/holo-factory` (d4a815b), and proof S5.

What was run on `fsus-dev` (verified): `go vet`, `go test -count=1 ./...` and `CGO_ENABLED=0 go build`
on a scratch copy of 0ffe207 (green, gofmt clean); the shared HMAC vector of phase 2 C5 with Python's
`hmac` (MAC `ixZpLCPN-xSPQ7awPsvO1MI12q9kpjkPx9plQJVcXPU`, secret text 43 bytes: matches); a scratch Go
program for VS9; `docker image inspect` of `gcr.io/distroless/static-debian12:nonroot` for VS8; the
strings of the Claude Code 2.1.334 binary on this machine for VS4. Everything else below is read in
the code or the documents (file and line given). Not run: anything against a real upstream or holo.

## Findings

### VS1 BLOCKER: the plan still builds the old grants contract; holo's asks V1 to V5 are not folded

Section 6.2, line 153: "`GET <holo>/api/v1/vibemon/grants` with `Authorization: Bearer <the
endpoint's API key>`"; 7.1 lines 216 to 221: the `holo` blocks carry `url` and `keyFile` only; 6.1
line 133: "example: ...`<43 characters>`"; 22, P3 line 977: the same old route; section 16 has no
test against holo's path. Phase 2 C7.6 and C8 (line 1659 there) and Part A A7.16 define the read as
`GET /api/v1/vibemon-endpoints/{id}/grants`; phase 2 C19 asks V1 to V5 of this plan.

Sequence when built as written: vibemon polls `/api/v1/vibemon/grants`, which holo does not serve;
every poll fails; 6.2 "A read that fails keeps the last list" keeps an empty list forever; every
ended worker's token stays valid until its expiry (`maxRunSeconds` plus an hour), which is exactly
holo's SB1. `holo_test.go` (line 866) runs against vibemon's own stub, so every test stays green.
Only the gauge `vibemon_holo_grants_age_seconds` shows it.

Fix: fold V1 to V5 verbatim (route with `endpointId`, `holo.endpointId` required and a UUID, the
vector in 6.1, the vector and the stub-at-holo's-path tests in 16, P3). And tell a configuration
error from an outage: a grants answer of 401, 403 or 404 is logged once as a configuration error and
makes `/readyz` answer 503; only a timeout, a refused connection or a 5xx is "holo unreachable".

### VS2 MAJOR: after V1 to V5, three parts of the contract still differ or are unsaid

1. Which key a usage entry goes with. 6.3 line 169: "`POST <holo>/api/v1/vibemon/usage`, the same
   key"; line 184: the batch is "every model, kind and billing of each worker whose total moved".
   holo resolves the endpoint from the caller and refuses "an entry ... of another endpoint" (phase 2
   C7.6, A7.16), and a refused worker "is not sent again" (line 185). With the example's two
   endpoints (a Claude one and a Codex one, line 215) a batch sent with one key loses the other
   endpoint's runs for good. Fix: a run's entries go with the `holo` block of the endpoint that owns
   the run's `keyId`; one batch per endpoint (per `endpointId`, so the two entries of a rotation
   share one).
2. The ended list is keyed by key id (`runs.json`, line 276: `"ended": {"9f2c4e7a1b3d5f60": [...]}`),
   holo answers per endpoint. During a rotation two key ids belong to one endpoint, and a list stored
   under one of them does not end tokens signed with the other. Fix: key `ended` by `endpointId` and
   check the endpoint that owns the token's key id.
3. holo's `vibemon_endpoints.harness` allows `opencode` (phase 2, `00190_factory.sql`), its banner
   maps only `claude-code` to `claude` and `codex` to `codex` (C10), and `serve` refuses any other
   harness (7.1). Say in both documents that an `opencode` endpoint has no vibemon entry until C6.

### VS3 MAJOR: codex's WebSocket attempt gets 404 instead of 426

8.1 lines 316 and 317: row 10 (method and path not on the allow list: 404) comes before row 11
(codex with `Upgrade`: 426), and the allow list (line 327) has `POST /backend-api/codex/responses`
only. S5 e recorded what codex sends first: `GET /backend-api/codex/responses` with `Upgrade:
websocket`. That request fails row 10 and gets 404 `path`. The 426 is what codex reads as "use HTTP
for the session" (`codexproxy.go` lines 115 to 122, and `CLAUDE.md`'s verified routing); a 404 is not.
`TestServeAllowList` ("a wrong method: 404", line 862) would pin the defect. Fix: on a codex path,
check `Upgrade` before the allow list (swap rows 10 and 11); test `GET` with `Upgrade` answers 426.

### VS4 MAJOR: the allow list cannot be settled by C8 as written, and allowed model calls go unmetered

Line 791: "Never in a log: ... anything of a request that failed admission", and the path check is
row 10 of admission; `vibemon_proxy_refused_total` carries `reason` only (line 771). Yet line 331 has
C8 read "the counter and the log", and risk line 940 says "Refusals with a valid token are logged".
After a real session C8 sees `reason="path"` grow and cannot tell which path to add.

That the list is short is likely: the Claude Code 2.1.334 binary on this machine names
`/v1/messages/cache_touch` (beside the constants `anthropic-cache-keepalive` and
`awaiting_user_start`, a cache keep-alive while a session waits for a person),
`/v1/messages/evaluate_safeguards`, `/v1/models` and `/v1/files`. Whether they go to
`ANTHROPIC_BASE_URL` is not verified. Separately, section 10 meters only `POST /v1/messages` and
`.../responses`, so the allowed `POST /backend-api/codex/responses/compact` (a model call that is
billed) is never counted.

Fix: a refusal at row 10 (the token was valid: it is the run's own traffic, not a stranger's) logs
method and path without its query; `TestServeLogsCarryNoSecret` allows that line. Meter every
allowed path whose answer carries `usage` (`/responses/compact`, and `cache_touch` if C8 adds it).

### VS5 MAJOR: in the `auto` slot an API key can rank before a subscription account and keep it idle

V13 line 120 ("`auto` ... puts keys last") and 9.2 line 450 ("an account without a weekly reset sorts
last, so API keys are tried after every subscription"). `rankAccounts` sorts the slot by
`weeklyReset`, which is year 9999 for every account without a future reset, and breaks ties by the
vault key string (`prefs.go` lines 242 to 247). A key account is `key:<name>`; a token-only account
is keyed by its lower-case email (`accounts.go` line 362) and learns its windows only from its own
answers (9.2 line 441), so before its first request it has no reset either. Sequence: token-only
`zed@example.com` and key `key:anthropic-1`, empty order read as `["auto"]`; the tie puts
`key:...` first ("k" < "z"); 8.2 step 4 gives every new run to the key, which has no bound; the
token account never answers, never learns a reset, and stays behind the key for good. The factory
spends API money while a subscription idles. Codex is worse: an empty `codexOrder` yields every
account sorted by email (`prefs.go` lines 193 to 201), so `codex:key:alpha` precedes `codex:max@...`.
Fix: in server mode, key accounts sort after every subscription account wherever the order does not
name them (a sort key "is a key" ahead of the reset), for both kinds; `TestPickKeyAccountsLastInAuto`
uses a token-only account whose email sorts after `key:` and an empty Codex order.

### VS6 MAJOR: the lock order omits the home lock the server's own poll takes under `vault.lock`

Line 615: "A home's `.vibemon-refresh.lock` is taken alone." But 9.3 line 466 and the `monitor.go`
change (line 599: "refreshes a stale ChatGPT token before its poll") run inside `pollOnce`, which
holds `monitor.mu` and `vault.lock` for the whole poll (`monitor.go` lines 241 to 245), and
`refreshCodexAuth` takes the home lock (`codex.go` line 177). So the server takes the home lock under
`vault.lock`. `adoptCodexAuth` (line 601) replaces `auth.json` "under `.vibemon-refresh.lock`", and
`codex add` files the account under `lockVault` (`main.go` line 271). An implementation that keeps
the home locked while it files the account (the obvious way to make the adoption atomic) takes them
home then vault, the poll vault then home: `kubectl exec ... codex add --auth-stdin` and the poll
deadlock on flock with no timeout, `vault.lock` stays held, and every `freshOAuth` on the request
path waits for ever.

Related: line 490's bound "20 s per account" is per account, but the lock is held across the whole
loop, and every Codex account is polled on every 3 minute tick (`monitor.go` line 306), so a request
whose login is within 5 minutes of expiry waits for the sum of all calls of the tick.

Fix: lock order item 4, `.vibemon-refresh.lock` only after `vault.lock`, never the reverse;
`adoptCodexAuth` releases the home lock before `lockVault`. On the request path a token that has not
expired yet is sent as it is when `vault.lock` is busy (try-lock), and only an expired one waits.

### VS7 MAJOR: work packages 3 and 4 need the metrics of package 7

Package 3 (line 895) brings `TestServeAdmissionOrder`, which asserts "the counter's reason" of each
row (line 862); the counters are `metrics.go`, package 7 (line 899). Package 4 enables C2, C8 (and
C4 later), which read `vibemon_refresh_total`, `vibemon_proxy_refused_total` and
`vibemon_account_moves_total` (lines 953, 959, 955), also package 7. Package 3 cannot be green as
listed, and package 4's checks have nothing to read. Fix: `metrics.go` (the registry and the
exposition) goes into package 3, each package adds its counters at its call sites, and package 7 keeps
only the gauges and `TestMetricsExposition`.

### VS8 MAJOR: the container procedures do not run as written

The image puts the binary at `/vibemon` (line 684). The base image's `PATH` is
`/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin` (verified with `docker image inspect`),
so `kubectl exec -i deploy/vibemon -- vibemon add-token ...` and `docker exec -i vibemon vibemon ...`
(13.1 line 657, 13.4 lines 748 and 749) fail with "executable file not found in $PATH". Every way
in for an account is one of those commands. Also, `run-token` and `serve` default `--config` to
`$VIBEMON_STATE/server.json` (7.1, 12), which is `/data/state/server.json` in the image, while the
configuration is mounted at `/config/server.json` (line 691); the gate of 17 ("a token from
`run-token` is admitted") fails without a flag nobody wrote. Fix: copy the binary to
`/usr/local/bin/vibemon` and point `ENTRYPOINT` there; one default for `--config`, an environment
variable the image sets to `/config/server.json`.

### VS9 MAJOR: a URL set per attempt in the transport keeps the client's `Host` header

8.3 line 404 and review record line 1006: "the URL is set per attempt, not in `Rewrite`". Without
`SetURL` in `Rewrite`, `ProxyRequest.Out.Host` keeps the inbound `Host`, and Go's transport sends
`req.Host` in preference to `URL.Host`. Verified with a scratch program (Go 1.26.8): a
`ReverseProxy` with an empty `Rewrite` and a transport that sets scheme and host per attempt
delivered `Host: vibemon.example.com` to the upstream. So every upstream request would carry the
ingress's host name to api.anthropic.com, chatgpt.com and api.openai.com. Fact 19 checked that the
URL was followed, not the header. Fix: each attempt sets `out.Host = ""` (or the upstream host);
`TestServeSendsWithTheRunsAccount` asserts the `Host` the stub received.

### VS10 MINOR: the single refresher fails open on the lock and can die mid-refresh at shutdown

`lockVault` returns a no-op unlock when it cannot open `vault.lock` and ignores a failed `Flock`
(`fleet.go` lines 169 to 177). On the desktop that is a convenience; in the server, whose one
invariant is one refresh per refresh token (9.3), `freshOAuth` would then refresh without the lock.
And 7.1 `drainSeconds` waits "for streams" only: a refresh in flight on the monitor or the request
path when the process exits (after the drain, or SIGKILL at 120 s) has spent the old refresh token
and never stored the new one. Fix: `freshOAuth` and the server's poll take the lock through a
variant that returns its error and refuse to refresh without it; shutdown stops the monitor's loop,
then takes `vault.lock` (so a refresh in flight finishes and saves) before it exits. Name the
remaining crash window (between the token endpoint's answer and the rename) in 20.

### VS11 MINOR: a new login does not lift the day-long `login rejected` bench

8.3 line 390 benches a rejected login for a day with "login rejected: vibemon capture --stdin"; the
Codex path does the same (`codexproxy.go` line 202). 12 lets `add-key` (line 640) and `add-token`
lift their own benches, but `capture --stdin` and `codex add --auth-stdin` lift nothing, so an
account the operator just logged in again stays benched for up to 24 hours. Fix: both lift a bench
whose reason starts with `login rejected`, as `addHeadlessToken` does; one test each.

### VS12 MINOR: the header utilisation is a fraction, the gauges are percent

9.2 line 441: a token-only account's windows are "read from the answers' own headers (fact 7)". S5 c
recorded `anthropic-ratelimit-unified-7d-utilization: 0.05`; `Usage` gauges are 0 to 100 and
`spentGauge` compares with `Ceiling: 100` (`fleet.go` line 272). Stored as read, such an account is
never spent before its 429. Fix: state "times 100" in 9.2 and in `TestStandingFromHeaders`.

### VS13 MINOR: the price lookup by prefix misprices, and an unpriced model never reaches a budget

Line 518: "else the longest id that is a prefix of it (dated ids)". A row `claude-opus-4` prices
`claude-opus-4-5`, a row `gpt-5` prices `gpt-5.5`: other models at another price, with no unpriced
counter to show it. And an unpriced model costs 0 (line 523), so a key account with `budgetUsd`
(V8) spends without bound on it. Fix: exact id, else the id without a trailing `-YYYYMMDD`, else
unpriced; `pick` treats a budgeted key account that answered an unpriced model as over its budget
until the table has the model (one log line).

### VS14 MINOR: the cache-write total is taken from `message_start` while the rest comes from the last `message_delta`

Section 10 line 503: cache-write is `message_start...ephemeral_5m_input_tokens` plus `_1h_`, input and
cache-read come from the last `message_delta`. S5 d (its table) has the total in the last
`message_delta` (`cache_creation_input_tokens`) and only the split in `message_start`, and notes an
`iterations` array in `message_delta.usage`, where a message spans several model iterations and the
start shows only the first. Fix: cache-write tokens from the last `message_delta` (falling back to
`message_start` when absent, as for every field on a cut stream); the 1 hour part priced from
`message_start`'s split, the rest at the 5 minute price.

### VS15 MINOR: retention has no rule for a refused run, and contradicts 6.3 on an unknown worker

Line 194 keeps a run "holo never knew" and sends it every 60 s for `usageKeepDays`. holo answers an
unknown worker with 200 and `refused` (phase 2 C7.6), which 6.3 line 185 says is never sent again,
and no row deletes a run with `refused: true`. Every `run-token` smoke test against an endpoint with a
`holo` block leaves a record in `runs.json` for ever. Fix: for retention, refused counts as
acknowledged; drop "or holo never knew the run" from line 194.

### VS16 MINOR: a test can still reach a real upstream

16 line 854 points the four account endpoints at a dead address in `TestMain`, but not the model
upstreams: `anthropicAPI`, `chatgptAPI` (vars today, `proxy.go` line 39, `codexproxy.go` line 35) and
the new OpenAI base. A serve test built through `loadServerConfig` without replacing
`server.upstream` (for example `TestServeDrainsOnShutdown`) sends a fixture credential to
api.anthropic.com. Fix: the default `server.upstream` reads those package vars, `TestMain` points
them at the dead address, and the sandbox test asserts it, as d589294 did for `tokenURL`.

### VS17 MINOR: the codex body of `run-busy` reads as a usage limit by vibemon's own reading of codex

8.1 row 13 answers 429 and line 336 gives codex `{"error":{"message":"vibemon: ...","code":"<reason>"}}`.
`codexLimit` (`codexproxy.go` lines 261 to 288, read from codex 0.163.0) treats every 429 as a usage
limit unless type or code is `rate_limit_exceeded`. If codex reads it the same way, a busy run's turn
ends with "usage limit" instead of a retry. Fix: on codex paths `run-busy` answers with type and code
`rate_limit_exceeded`; C12 confirms.

### VS18 MINOR: an OpenAI key account answers codex's `/models` with the platform's shape

8.3 line 404 rewrites `/backend-api/codex/<rest>` to `/v1/<rest>`, so codex's
`GET /backend-api/codex/models` becomes `GET /v1/models`, which answers `{"data": [...]}`, not the
shape codex reads from chatgpt.com; C7 (line 958) checks `/responses` only. And a run moved between a
ChatGPT login and a key carries encrypted reasoning items of the other organisation (open in
`CLAUDE.md`'s unverified list). Fix: C7 also runs `/models` and `/responses/compact` against a key;
a codex run moves only between accounts of one sort (logins or keys) unless C7 shows otherwise.

## Checked and found sound

- Token form, check order (form, key id, MAC with `hmac.Equal`, expiry, ended), key id and worker id
  patterns: identical to phase 2 C5 and holo's `token_key_id` check; the vector verified.
- Usage payload: field names, kinds, `billing`, 500 per call, the `refused` answer and totals with
  holo keeping the larger total: identical to phase 2 C8 `VibemonUsageEntry` and C7.6.
- The run token never upstream: both headers removed, the account's set per kind (8.3 table).
- Answer headers stripped (organisation ids, cookies); `X-Forwarded-*` dropped by `Rewrite` (fact 19).
- Forgery and replay: HMAC with a 32 byte secret from a file, MAC before expiry; the replay windows
  of 6.2 are what A7.16 and D34 accept; a token used from outside a container is an accepted risk
  (15), bounded by the run's expiry and `runInflight`.
- Logins in, server form of rule 3: no active account, `freshOAuth` re-reads under `vault.lock`
  (flock per open file, fact 18), `serve.lock`, `Recreate`, one replica, RWO volume, no NFS.
- A refresh racing a request: the stale-token check of `freshOAuth` resolves a 401 on a token the
  poll had already rotated without a second refresh.
- Stickiness and the bound of three: "live" defined (not ended, not expired, request within 30
  minutes), a move only on a limit or a dead credential, doubling up only when all are full; agrees
  with A7.16 "the limit's meaning".
- Metering: `Accept-Encoding` removed so Go's transport decodes gzip (S5 d); only a 2xx is metered;
  a resend meters only the answer that goes back; a cut stream is a lower bound with C10.
- Usage hand-over: totals, at-least-once with `seq` and `acked`, `runs.json` written at most once a
  second (the named one second loss on a crash), the ended list persisted on its own.
- Dashboard stays loopback behind `guard`; `kubectl port-forward` sends a loopback `Host`.
- Ops listener not routed by the ingress; label values from closed sets, no worker or token id.
- Image: static, non-root, cross-compiled without emulation, CA certificates in the base.
- Code names the plan uses exist and mean that: `rank`, `pickOptions`, `switchPick`, `keepBody`,
  `outgoing`, `sendAgain`, `limitBench`, `benchFloor`, `claudeLimit`, `codexLimit`, `peekBody`,
  `retryBodyMax`, `proxyTokenTTL`, `earliestReturn`, `expiresSoon`, `refreshParked` (called only from
  `usageFor` and `takeOver`), `oauthFromBlob`, `addHeadlessToken`, `cmdAddToken` (stdin),
  `findByEmail`, `keyKind`, `codexLoggedIn`, `placeCodexHome`, `writeFileAtomic`, `cacheUsage`,
  `weeklyReset`, `lockVault`, `updateFleet`, `refreshCodexAuth`, the five guard tests of `CLAUDE.md`.
- Baseline: 103 tests green, vet clean, gofmt clean, static Linux build (run on a scratch copy).
- No new module; v0.5.0 after v0.4.0 (ten commits untagged on main, as the plan says).
