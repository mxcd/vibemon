# Review of `server-mode.md`, round 2 (fix check of round 1 and open round 2; correctness and buildability)

**Verdict: REJECT. 0 BLOCKER, 2 MAJOR, 10 MINOR.** The count is the fix check plus round 2. All 18
findings of round 1 are resolved, and two of the fixes bring a new defect: VS13 (MAJOR) and VS10
(MINOR). Round 2 has 10 new findings: V2-1 (MAJOR) and V2-2 to V2-10 (MINOR). Field by field,
the contract with holo's phase 2 (C5, C7.6, C8, C9.7) and Part A A7.16 has no difference, so no
BLOCKER. One field is left unsaid on both sides (`holo.url`, V2-1).

Reviewed 02.12.2026: `docs/plan/impl/server-mode.md` at 7cccbde (branch `plan/server-mode`). The
code is unchanged since d589294 (`git diff --stat d589294 7cccbde` touches only the two plan files).
It was compared with holo's `holo-factory-phase-2.md` (C5, C7.6, C8, C9.7, C10, C19) and
`holo-factory.md` A7.16 at 7ed76b4 on `plan/holo-factory`, and with holo's foundation on `main`
(6d6941e).

**Run on `fsus-dev` (verified):**
- On a scratch copy of 7cccbde with Go 1.26.8: `go vet ./...` (clean), `go test -count=1 ./...`
  (green) and `gofmt -l .` (empty).
- A scratch Go program
  (`/tmp/claude-1000/-home-mapa-github-com-govengers-holo/c4ed0780-1795-4f42-a898-99d387ad310b/scratchpad/vs-r2/main.go`)
  checked four things:
  - The vector of 6.1: MAC `ixZpLCPN-xSPQ7awPsvO1MI12q9kpjkPx9plQJVcXPU`.
  - The `Host` behaviour of fact 23. Without `req.Host = ""` the upstream sees
    `vibemon.example.com`; with it, the upstream sees its own host.
  - Go's encoding of an empty `VibemonGrantsItem`: `{"workers":null}`. It parses into a nil
    slice without error.
  - A key file value with a trailing newline in `Authorization`: the transport refuses it with
    "invalid header field value", and nothing is sent.
- `docker image inspect gcr.io/distroless/static-debian12:nonroot`: the `PATH` is as fact 24
  states.

**Read, file and line given below:** holo's `internal/authentication/authentication.go` (lines 352
to 358: an API key is taken from `X-API-Key` or `Authorization: Bearer`),
`internal/server/server.go` (line 43: a body is at most 1 MiB), `openapi.yaml` (an object read
answers the item without an envelope), and vibemon's `prefs.go`, `codex.go`, `codexproxy.go`,
`accounts.go` and `CLAUDE.md`.

**Not run:** anything against a real upstream or a real holo. The OpenAI fact in VS13-N is
documented, not verified.

## Fix check of round 1

| # | Sev. | Verdict | The failing sequence of round 1, run against the changed text |
|---|------|---------|--------------------------------------------------------------|
| VS1 | blocker | RESOLVED | **The poll now reaches holo's route.** 6.2 line 168 polls `/api/v1/vibemon-endpoints/<endpointId>/grants`. 7.1 lines 253 to 285 require `holo.endpointId` and refuse one that is not a UUID. 6.1 lines 143 to 149 hold the vector; I computed it again and it matches. P3 (line 1108) is reworded. Section 16 has `TestRunTokenSharedVector` and `TestGrantsAtHolosPath`, word for word holo's V5, and `TestGrantsConfigErrorIsTold`. V1 to V5 of phase 2 C19 are folded word for word.<br><br>**The part done another way is sound.** With `replicas: 1`, a `/readyz` that fails takes the only pod out of the Service. One wrong `endpointId`, or a 404 from the ingress while holo rolls out, would then stop both harnesses. That costs more than ended tokens staying valid until they expire, which is the documented outage behaviour (A7.16). The configuration error is still told apart: an `outcome="refused"` counter, a log line per change that names the entry, and an alert (13.5 line 900). `vibemon_holo_grants_age_seconds > 120` fires as well, because a refusal keeps the old list. |
| VS2 | major | RESOLVED | **Each part of the finding is closed.**<br>1. Usage is sent per `endpointId`, with the key of the run's own endpoint (6.3 lines 199 to 202). `TestUsageGoesWithTheRunsEndpoint` covers it.<br>2. `ended` is kept per `endpointId` (6.2 lines 175 to 181, 7.2 line 320). `TestGrantsOneListPerEndpoint` covers it.<br>3. `opencode`: 7.1 line 276 says it has no entry, and H1 is asked of holo. This agrees with phase 2 C5 line 671: `createVibemonEndpoint` refuses `opencode` until P2-W15.<br><br>One new gap follows from the fix: a run still finds its endpoint through its `keyId` (V2-4). |
| VS3 | major | RESOLVED | **codex's WebSocket attempt now gets its 426.** 8.1 checks `Upgrade` in row 10, before the allow list in row 11. `GET /backend-api/codex/responses` with `Upgrade: websocket` and a valid codex token passes rows 2 to 9 and gets 426 in row 10. `TestServeCodexUpgradeIs426` pins that. |
| VS4 | major | RESOLVED | **C8 can now see which path to add.** A refusal in row 11 is logged with method, path and worker id (lines 377 to 380 and 903 to 906). `/responses/compact` is metered (section 10, `TestMeterCompactIsMetered`). V2-10 concerns how the path is written to the log. |
| VS5 | major | RESOLVED | **A key account no longer ranks first.** 9.2 lines 505 to 514 and `fleet.go` in section 11: with `Server`, `rank` moves every key account the list does not name behind all other accounts after `accountOrder`. I checked this against `prefs.go` lines 178 to 249. Round 1's example: `zed@example.com` (no reset) and `key:anthropic-1` under `["auto"]`; `rankAccounts` gives the key first, and the server's step puts it last. The empty Codex order: `every` is sorted by key, and the step puts `codex:key:alpha` last. `TestPickKeyAccountsLastInAuto` holds both cases. |
| VS6 | major | RESOLVED | **The lock order is now complete.** Item 4 of the lock order (lines 711 to 714) puts the home lock under `vault.lock`, never above it. `adoptCodexAuth` releases the home lock before `lockVault` (line 700). With that, the `kubectl exec ... codex add` against the poll has no cycle: the poll goes vault then home, and adopt holds only home, then only vault. `refreshCodexAuth` (`codex.go` lines 177 to 222) takes nothing else while it holds the home lock. A token close to expiry does not wait for a busy `vault.lock` (`vaultLock(false)`, 9.3 lines 540 to 542). The poll's hold over the whole tick is stated, with its ceiling (lines 565 to 569). |
| VS7 | major | RESOLVED | **The packages now bring their counters.** `metrics.go` with the two admission counters is in package 3. Package 4 adds `vibemon_refresh_total` and `vibemon_account_moves_total`, which C2, C4 and C8 read. Package 6 adds `vibemon_holo_calls_total`. One related gap, outside metrics, is V2-8. |
| VS8 | major | RESOLVED | **The commands of 13.1 and the gate of 17 now run.** The binary is at `/usr/local/bin/vibemon`, which is on the base image's `PATH` (checked again). `VIBEMON_CONFIG=/config/server.json` is set in the image, `serverConfigPath` reads it, and `TestServeConfigPath` covers it. So `kubectl exec ... vibemon add-token` finds the binary, and `run-token` without `--config` reads the mounted file. |
| VS9 | major | RESOLVED | **The upstream now gets its own host.** Each attempt sets `req.Host = ""` (8.3 line 459). The scratch program shows the upstream's own host arriving. `TestServeSendsWithTheRunsAccount` asserts the `Host`. |
| VS10 | minor | RESOLVED WITH A NEW DEFECT (MINOR) | **The lock part is fixed.** `vaultLock` fails closed (9.3 lines 535 to 542), and `TestFreshOAuthRefusesWithoutTheLock` covers it. The crash window is named in section 20.<br><br>**The shutdown is not.** It takes `monitor.mu` only after the drain, so a poll can still be cut by SIGKILL in the middle of a refresh. See VS10-N. |
| VS11 | minor | RESOLVED | **A new login now lifts the day's bench.** `captureFrom` and `adoptCodexAuth` lift a bench whose reason starts with `login rejected`, which is the prefix `codexproxy.go` line 202 writes. `capture` builds a new `Account`, so `NeedsReauth` is false again (`accounts.go` lines 377 to 425). A side note on the reason's wording is V2-9. |
| VS12 | minor | RESOLVED | **The header fraction is scaled.** 9.2 line 496 multiplies by 100, and `TestStandingFromHeaders` covers it. |
| VS13 | minor | RESOLVED WITH A NEW DEFECT (MAJOR) | **The prefix match is gone.** No price matches by prefix any more. A budgeted key account that answered an unpriced model now counts as over its budget.<br><br>**The new rule misses OpenAI's dated ids.** "without a trailing `-YYYYMMDD`" does not match how OpenAI dates its ids, and together with the planner's decision that makes every budgeted OpenAI key unusable after one request. See VS13-N. |
| VS14 | minor | RESOLVED | **cache-write comes from the right event.** The total is taken from the last `message_delta`, the 1 hour part from `message_start` (capped at the total), and fact 4 is corrected. |
| VS15 | minor | RESOLVED | **Refused runs no longer pile up.** A refusal counts as acknowledged (6.3 line 226), so a `run-token` smoke test's run is deleted 10 minutes after its last request. `TestRetention` covers it. |
| VS16 | minor | RESOLVED | **No test can reach a real model upstream.** The default `server.upstream` reads `anthropicAPI`, `chatgptAPI` and `openaiAPI` at each call. `TestMain` points them at the dead address, and `TestNoTestReachesARealEndpoint` asserts it (sections 11 and 16). |
| VS17 | minor | RESOLVED | **codex can now read `run-busy` as a throttle.** On codex's paths it answers with type and code `rate_limit_exceeded`, the one 429 that `codexLimit` does not take as a usage limit. C12 confirms it against the real client. |
| VS18 | minor | RESOLVED | **The OpenAI key checks are in C7.** C7 now runs `/models`, `/responses/compact` and a move made by hand. Until C7 holds, a codex run moves only between accounts of one sort (8.2 step 2, `TestPickCodexRunKeepsItsSort`). The decision's premise is incomplete: see V2-7. |

### The planner's two decisions

- **A codex run moves only between accounts of one sort until C7.** I keep it, because it is the
  conservative choice. But the reason given in 8.2 ("encrypted reasoning items of the organisation
  that answered") applies just as much to a move between two ChatGPT logins. `CLAUDE.md` line 228
  lists that move as unverified too. V2-7.
- **A budgeted key account that answered an unpriced model counts as over its budget.** This is
  right as a rule: a budget that cannot be counted bounds nothing. But it is only as safe as the
  price lookup, and the lookup misses every dated OpenAI id (VS13-N). Also, the field
  `spend[<key>].unpriced` that 10 line 608 uses is missing from the `runs.json` example in 7.2.
  That costs one line to fix and is not counted.

### VS13-N MAJOR: OpenAI's dated model ids go unpriced, so every codex cost is 0 and every budgeted OpenAI key is shut after one request

**Where:** section 10, lines 597 to 599: "A model matches its exact id, else its id without a
trailing `-YYYYMMDD` (a dated id), else it is unpriced." Lines 606 to 609: a budgeted key account
that answered an unpriced model "counts as over its budget in `pick` until the table has the model".

**The fact:** OpenAI dates a snapshot with hyphens, `-YYYY-MM-DD`. The Responses API answers with
the snapshot it served: the reference's example answer carries `"model": "gpt-4.1-2025-04-14"`.
This is documented. Whether chatgpt.com does the same is not verified; that is C3's.

The implementer fills the table "from the two vendors' price pages" (line 603). Those pages list
`gpt-5` and `gpt-4.1`, not the dated snapshots.

**What happens when built as written:**
1. A codex request on an `api.openai.com` key answers `gpt-5-2025-08-07`.
2. The lookup finds no exact match and no `-YYYYMMDD` suffix, so the model is unpriced.
3. The cost is 0, and holo receives `billed` costs of 0 for every codex run.
4. A key account with `budgetUsd` is marked over its budget after its first request. The next one
   is too. Every codex run on keys then gets 503 `no-account` until a new table names every dated
   snapshot.

Round 1's prefix rule priced these ids, even if loosely. The fix together with the decision turns
that into an outage.

**Smallest fix:**
- Also strip a trailing `-YYYY-MM-DD`.
- Add the cases `gpt-5-2025-08-07` and `gpt-4.1-2025-04-14` to `TestCost`.
- Add to C3 and C7: "read the `model` of an answer and confirm the table prices it".

### VS10-N MINOR: a poll can start during the drain and be killed in the middle of a refresh

**Where:** 9.3 line 559: "Shutdown, after the drain of 7.1: `serve` takes `monitor.mu` (a poll in
flight finishes, no new one starts)".

**What happens:**
1. During the drain (`drainSeconds` 100) the monitor's loop keeps ticking.
2. A Codex tick or a 20 minute Claude poll starts at second 99. It holds `monitor.mu` for every call
   of the tick, each of which may take up to 20 s (9.3 lines 565 to 569).
3. Shutdown waits for it, and `terminationGracePeriodSeconds: 120` (13.3) sends SIGKILL.
4. If that lands between a token endpoint's answer and the rename, the poll's `refreshLogin` or
   `refreshCodexAuth` loses the login. That is exactly the case VS10 closed.

**Smallest fix:** on SIGTERM, before the drain, stop the loop. Set a flag that `pollOnce` checks
before each account, then take `monitor.mu`. Only the account in progress then finishes, and the
drain runs alongside it.

## New findings (round 2)

### V2-1 MAJOR: `holo.url` is unsaid on holo's side, and holo's own convention puts `/api/v1` in it

**Where:** 7.1 line 253 has `"url": "https://holo.example.com"`, and `holo.go` (section 11 line 627)
builds `<url>/api/v1/vibemon-endpoints/<endpointId>/grants`. Holo's banner prints
`"url": "<holo's URL>"` (phase 2 C10, line 2586 there).

**Holo's convention:** every holo base URL a person handles carries the API path.
- `HOLO_BASE_URL` and `--base-url` are "the API's URL with its base path /api/v1" (holo's
  `cmd/holo/cli.go` line 35, `cmd/holo/main.go` line 6; phase 2 C9.2).
- The README the admin follows has `HOLO_BASE_URL=... holo supervise` on the same page as the
  banner (phase 2 C12 line 2629).

**What happens:** an admin, or the implementer of `Endpoints.vue`, writes
`https://holo.example.com/api/v1`.
1. vibemon polls `/api/v1/api/v1/vibemon-endpoints/...`, which answers 404.
2. Every grants read is `refused`, so ended tokens stay valid until they expire.
3. Every usage push also gets 404 and is kept for 30 days (6.3).
4. Only the alert of 13.5 says so. The two plans agree word for word and still fail together.

**Smallest fix, on this side alone:**
- 7.1 states that `url` is holo's origin.
- `serve` strips one trailing `/api/v1`, and refuses at start any other path, a query, or a scheme
  other than `http`/`https`.
- Add to `TestServeConfigErrors`: a `url` ending in `/api/v1` builds the same request path as the
  origin, and `https://h/x` is refused.
- Optionally ask holo (H2) to print `window.location.origin` in the banner.

### V2-2 MINOR: against holo release 2a, every usage push gets 404 and piles up for 30 days

**The fact:** holo serves `vibemonGrants` from release 2a and `reportVibemonUsage` only from 2b
(phase 2 C7.6 line 1282, C8 line 1659). vibemon v0.5.0 with a `holo` block always pushes usage,
and 6.3 line 218 says "Any other status: the same totals go again in 60 s".

**What happens:** while holo is at 2a:
- Every run is kept for `usageKeepDays` and resent in full every 60 s, 500 entries per call.
- Each run is dropped with a log line after 30 days.
- `vibemon_usage_unreported_runs` grows, so the "growing for an hour" alert fires for the whole of
  2a.
- 6.2's classification covers the grants read only, so what a usage 404 counts as is unsaid.

**Smallest fix:**
- A 404 from the usage route is logged once ("holo has no usage route: before its release 2b"),
  counted `refused`, and treated as an acknowledgement, so nothing piles up.
- 6.3 names the release.
- Add a case to `TestUsageRetriesUntilAcknowledged`.

### V2-3 MINOR: one entry holo cannot validate fails the whole call, and 6.3 retries it for ever

**The fact:** holo validates each entry before the call: `model` `required,max=200`, `kind` and
`billing` `oneof`, `dive` (phase 2 C8, `VibemonUsageEntry`; `worker_usage.model` CHECK
`model <> '' AND length(model) <= 200`). A bad entry is a 400 for the whole batch, not a
`refused` item.

**What happens:**
1. The meter records a model of `""`. Section 10 does not say what an OpenAI stream without
   `response.model` records, and neither does a JSON answer without `model`.
2. Every 60 s the same batch gets 400, because the poisoned entry is always in it.
3. All of that endpoint's usage stops reaching holo until the run is dropped after 30 days.

**Smallest fix:**
- The meter records nothing when the model is empty or longer than 200 characters, and raises
  `vibemon_usage_unreadable_total` instead.
- A 400 from the usage route is logged with holo's error code and field, and that run is counted
  as acknowledged, since a retry cannot change a 400.
- Add one test.

### V2-4 MINOR: a run finds its endpoint through its `keyId`, which leaves `server.json` after a rotation

**Where:** 7.2 line 325: "a run finds its endpoint through its `keyId`". Step 3 of the rotation
(13.3 line 849) removes the old key id from `server.json`.

**What happens:**
1. Holo is unreachable, or refused usage with a non-200, during the rotation.
2. A run signed with the old key is not yet acknowledged when the old pair is removed and the pod
   restarts.
3. It has no `holo` block any more, so either nothing can send it, or by 6.3's last row
   ("endpoint without a `holo` block: acknowledged at once") it is deleted silently.

**Smallest fix:** store `endpointId` in `run` at the first request (`json:"endpointId,omitempty"`)
and send and check by it. Add a case to `TestRunsSurviveARestart`.

### V2-5 MINOR: "remove the old pair a day later" cuts runs whose tokens live 25 hours

**Where:** 13.3 line 849.

**The fact:** holo's token expires with the worker's key: `maxRunSeconds` plus `WorkerKeyGrace`
(1 h). `maxRunSeconds` goes up to `MaximumMaxRunSeconds = 86400` (phase 2 C5 lines 679 and 718).

**What happens:** a run claimed just before "Activate" holds a token valid for up to 25 h. Removing
the old pair after 24 h refuses it with `unknown-key` for its last hour. A7.16 keeps such tokens
valid "as long as the vibemon server still holds the old secret".

**Smallest fix:** "remove the old pair once the longest `maxRunSeconds` of the roles that use the
endpoint, plus one hour, has passed since Activate (at most 25 h)".

### V2-6 MINOR: `keyFile` is not trimmed, and a trailing newline is reported as "holo unreachable"

**Where:** 6.1 line 158 trims the token secret. Nothing trims `holo.keyFile`, and nothing refuses
an empty or world-readable one at start (7.1 line 277 checks `secretFile` only).

**What happens:** `echo $KEY > file`, or a SOPS file that ends in a newline, gives
`Authorization: Bearer holo_...\n`. Go's transport refuses that before it sends (verified in the
scratch program). Every grants read and usage push fails as a transport error, which 6.2 classes
as `failed` ("holo unreachable"), not as the configuration error it is.

**Smallest fix:** read `keyFile` as `secretFile` is read: trim, refuse an empty value or one with
mode `o+r` at start. Add both to `TestServeConfigErrors`.

### V2-7 MINOR: the "one sort" rule does not cover a move between two ChatGPT logins, which is just as unverified

**Where:** 8.2 step 2, lines 400 to 403, and C7 line 1080.

**The fact:** two ChatGPT logins are two accounts too. `CLAUDE.md` line 228 lists "whether upstream
accepts a conversation's encrypted reasoning items under an account other than the one that
produced them, which every switch mid-session asks of it" as unverified, for the desktop proxy's
moves between logins.

**What happens if upstream refuses those items:** codex resends the conversation every turn, so a
run moved on a limit from `codex:a@` to `codex:b@` gets a 400 on every later request and is dead.
The rule keeps moves within a sort; it does not make them safe. C7 tests only login to key.

**Smallest fix:**
- 8.2 says the question is open for any move.
- C3 (or C4) also moves one codex run between two logins by hand. If that is refused, a codex run
  moves on no limit at all, and the 429 goes back as V10 says.

### V2-8 MINOR: package 3's `TestServeAdmissionOrder` asserts rows that need package 4 and 6

**Where:** 18 line 1015 puts `TestServeAdmissionOrder` ("each row of 8.1", 16 line 978) in package 3.

**The gap:** row 8 (`ended`) needs the ended list per endpoint (`runs.go`, package 4, filled by
`holo.go`, package 6). Row 13 (`run-busy`) needs the per-run in-flight count (`run.inflight`,
`runs.go`, package 4). Package 3 cannot assert them, so the test is either incomplete or holds code
that belongs to a later package.

**Smallest fix:** package 3 asserts rows 1 to 7 and 9 to 12, and 14 with its stub. Package 4 adds
rows 8 (with a list set by the test) and 13.

### V2-9 MINOR: a ChatGPT login's bench reason names a fix that cannot run in the image

**Where:** 8.3 lines 445 and 446 keep "the reason `codexProxy` uses today". That reason is
`login rejected: vibemon codex add <email>` (`codexproxy.go` line 202, and `exec.go` line 409).

**What happens:** in the container that verb starts `codexLogin`'s browser flow, which a distroless
image cannot run. The operator reads the wrong command in `vibemon list`, the log and the dashboard.

**Smallest fix:** in server mode the reason is
`login rejected: vibemon codex add --auth-stdin <email>`. The prefix `login rejected` stays, so
VS11's lift still matches.

### V2-10 MINOR: a refused path is logged as decoded text, so a session can write lines into the log

**Where:** 8.1 lines 378 to 380 and 13.5 line 903: a row 11 refusal logs "method, path without its
query".

**The fact:** Go's server decodes `%0A` into a newline in `r.URL.Path`. The token holder is a
session that runs code a model wrote. `GET /v1/x%0A2026-12-02T10:00:00Z refresh ok ...` then writes
a forged line into the operator's log, and C8's reading of the log is a reading of that text.

**Smallest fix:** log `r.URL.EscapedPath()` (or `%q`), capped at 200 bytes. Add the case to
`TestServeLogsCarryNoSecret`.

## The contract with holo, field by field (phase 2 C5, C7.6, C8, C9.7; Part A A7.16)

| Field | vibemon (this plan) | holo | Same? |
|-------|--------------------|------|-------|
| token text | `vmr1.<keyId>.<workerId>.<expiry>.<mac>` (6.1) | `RunToken` (C5 line 696), A7.16 | yes |
| MAC | HMAC-SHA256 over the text before the last dot, keyed with the secret's text bytes, base64url without padding | the same; vector identical in both (computed again: matches) | yes |
| key id | 1 to 64 of `A-Za-z0-9_-` | CHECK `^[A-Za-z0-9_-]{1,64}$`, `NewTokenSecret`: 16 hex | yes |
| worker id | lower case UUID, 36 characters | `uuid.UUID` text, lower case | yes |
| expiry | unix seconds; the worker key's expiry (`maxRunSeconds` plus 1 h) | `token_expires_at` = the key's expiry (`WorkerKeyGrace` 1 h) | yes |
| secret | at least 32 bytes of text, trimmed | 32 random bytes as 43 characters of base64url | yes |
| token in the request | `Authorization: Bearer` when `vmr1.`, else `x-api-key` | `ANTHROPIC_AUTH_TOKEN`; Codex `CODEX_API_KEY` (bearer), C9.7 | yes |
| base URLs | Claude at the root, codex under `/backend-api/codex` | `https://<host>` and `https://<host>/backend-api/codex` (C7.1 `CreateEndpoint`, C9.7) | yes |
| grants route | `GET /api/v1/vibemon-endpoints/<endpointId>/grants`, bearer endpoint key | C7.6, C8 line 1658; holo reads a bearer key (`authentication.go` line 358) | yes |
| grants answer | `{"workers": [...]}` | `VibemonGrantsItem`, unwrapped (object reads answer the item, `openapi.yaml`); `null` when empty, which parses | yes |
| grants period | 10 s per endpoint | 10 s per endpoint | yes |
| refusal statuses | 401, 403, 404 as configuration; timeout, refused, 5xx as outage | wrong key 401; another endpoint's 403 (C7.6); unknown id 403 or 404 | yes |
| ended semantics | on the list from holo's stop until expiry; replace per answer; 401 `ended` from the next request; keep the last list on failure; admit by MAC and expiry | the same (C7.6, C19, A7.16) | yes |
| usage route | `POST /api/v1/vibemon/usage`, the run's endpoint's key | C7.6, C8 line 1659, endpoint from the caller | yes (available from 2b: V2-2) |
| usage entry | `workerId, model, kind, billing, tokens, costMicroUsd`; kinds and billings | `VibemonUsageEntry` | yes (bounds of `model`: V2-3) |
| batch | at most 500, totals, `refused` answer | `min=1,max=500`; 1 MiB body limit (`server.go` line 43), 500 entries are about 0.2 MB | yes |
| usage period | 60 s while totals move, once more after the last request | the same | yes |
| harness | `claude`, `codex`; no `opencode` before C6 | banner maps `claude-code` and `codex`; `opencode` refused before P2-W15 | yes (H1 open) |
| `holo.url` | holo's origin, `/api/v1` appended | "holo's URL", unsaid | unsaid on both sides: V2-1 |

## Checked and found sound (round 2, beyond round 1's list)

- Round 1's fixes were checked against the code: `rankAccounts`/`accountOrder` for VS5 and
  `refreshCodexAuth`'s single lock for VS6. `capture` resets `NeedsReauth` for VS11. The bench
  prefix that VS11 lifts is the one `codexproxy.go` line 202 writes.
- Lock order after the fixes: no cycle among `monitor.mu`, `vault.lock`, `fleet.json.lock`, the
  home lock and `server.mu`. This covers the poll, `freshOAuth`, `adoptCodexAuth`, the Codex
  request path and the CLI verbs.
- `/readyz` kept free of holo's answers: the right trade with one replica (VS1 above).
- Admission order after the swap: a codex WebSocket handshake with a valid token reaches row 10.
  A stranger's never does.
- Usage per endpoint and the ended list per endpoint agree with holo refusing an entry of another
  endpoint.
- The image: binary on `PATH`, `VIBEMON_CONFIG`, `defaultMode: 0440` passes the `o+r` check through
  the Secret's symlinks (`os.Stat` follows them), and the `fsGroup` gives read access.
- Clock skew between holo (which drops a worker from the list at expiry) and vibemon (which checks
  the expiry on its own clock) opens a window as wide as the skew. Under NTP that is negligible,
  so it is not a finding.
- Baseline at 7cccbde: vet, tests and gofmt are green. No code changed since d589294.
