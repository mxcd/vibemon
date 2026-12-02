# Plan: server mode (`vibemon serve`)

> **FINISHED on 02.12.2026 under holo's D30** (round 1 had a blocker; the open round 2 had none;
> its findings are fixed, section 23). Open: the asks to holo (section 22). The check of these fixes
> held (two defects, fixed).

Branch `plan/server-mode`, written 01.12.2026 against d589294 (v0.4.0 plus ten commits); revised
02.12.2026 after review rounds 1 and 2 (section 23).
Why: govengers/holo decided on 01.12.2026 (D34) that every harness session of its factory runs in
a container that holds no login, only the proxy URL of a vibemon server and a token for its run.
holo's side of the contract is Part A of `holo-factory.md` on its branch `plan/holo-factory`
(A2, A3: D33 to D35 and F3, F10, F15; A5: `vibemon_endpoints`, `worker_usage`; A7.1, A7.16, A7.17).
The facts are proof S5 (`proofs/s5-vibemon-proxy-only-client.md` there), run on 01.12.2026.
holo's implementation plan of the same contract is `holo-factory-phase-2.md` on that branch: its C5
(`RunToken`, the shared vector), C7.6 (`Grants`, `ReportUsage`), C8 (the routes and payloads) and
C10 (the "Add endpoint" banner that prints this server's configuration entry). Its C19 asked this
plan for V1 to V5; they are folded (sections 6, 7.1, 16, 22).

> **Status.** Nothing is implemented. This document is the plan; the code follows in the work
> packages at the end. Where holo's Part A and this plan disagree, Part A wins until it is changed;
> the changes this plan needs are listed under "Asks to Part A".

Words used here: "verified" means run or read in the code on `fsus-dev` (it says where),
"documented" means a vendor's documentation says so, "assumption" means neither, and then a check
(C1 to C15, section 21) is named that settles it. A "run token" is the token holo issues for one
worker; its subject is holo's worker id, and "run" in this document is that worker.

## 1. Goal

`vibemon serve` runs vibemon as a hosted service behind TLS termination:

1. It admits a request only with a run token holo issued, checked without a call to holo.
2. It answers each run with one of the accounts it holds, the same account for the whole run,
   and moves a run to the next account when a usage limit refuses it, before the session sees it.
3. It holds subscription logins, setup-tokens and API keys as accounts of one ranking, and it is
   the single refresher of every login it holds.
4. It counts tokens and cost per run and model and reports them to holo.
5. It ships as a container image with an example deployment.

The menu bar app, a bare `vibemon` on Linux and `vibemon proxy` stay as they are. No function they
call changes its behaviour; the changes to shared code are additive and listed in section 11.

## 2. Scope and non-goals

In scope: one new command (`serve`), six small verbs (`run-token`, `add-key`, `order`, `version`,
`capture --stdin`, `codex add --auth-stdin`), seven new Go files with their tests, additive changes
to `accounts.go`, `api.go`, `fleet.go`, `monitor.go`, `main.go`, `codex.go`, a `Dockerfile`, one CI workflow,
example manifests, `README.md` and `CLAUDE.md`.

Not in scope, each with the reason:

| Not built | Why |
|-----------|-----|
| TLS in the process | The ingress or a reverse proxy terminates it. One listener speaks plain HTTP. |
| An HTTP API to manage accounts | Every way in is a command inside the container. An admin API would be a second way to the logins. |
| A login for the dashboard | It never listens beyond loopback in server mode; a port forward is the way in (V9). |
| A second instance, leader election, a shared store | One refresher per login (section 9). It is a single instance by decision (D34). |
| A login flow inside vibemon, or `claude` and `codex` in the image | A login is made on any machine in a throwaway directory and piped in (section 13.1). |
| Pools per endpoint | One order list per harness. Two factories with disjoint accounts are two servers (holo A9 says the same). |
| Reload of the configuration | A restart takes seconds and waiting sessions survive it (S5: about 3 minutes of retries). |
| A database | The run table is one JSON file, as `fleet.json` is. |
| Histograms, a Prometheus library | Counters and gauges in the text format are about 100 lines by hand; the library would add about ten modules to a program with one. |
| Encryption of the vault | It is protected by its mode and the volume, as on a Linux desktop. Named as a risk (section 20). |
| A Helm chart | The owner's charts live in his infrastructure repository. This repository carries plain manifests as the example. |
| OpenCode | Not tested in S5. Check C6 says what would be needed. |
| WebSockets | Refused with 426 as today; codex falls back to HTTP. |

Parts of the factory brief that have no counterpart in this repository: migrations, livewire
declarations, govengers/ui pages, derivation and upgrade notes. vibemon has no database and no
frontend build; the dashboard's template is not touched.

## 3. Dependencies

- No new Go module. `go.mod` stays as it is (Wails is compiled on macOS only; Linux builds with
  `CGO_ENABLED=0`: verified, 01.12.2026, 13.8 MB).
- Baseline: `go vet ./...` and `go test -count=1 ./...` are green at d589294 on `fsus-dev`
  (Go 1.26.8, 103 tests): verified, 01.12.2026.
- holo's phase 2 is not needed to build or prove this plan: `vibemon run-token` mints a token from
  the configured secret, and an endpoint without a `holo` block runs without the exchange. holo's
  phase 2 is tested against a stub proxy until this ships (holo A3).
- The repository has no CI, no `Dockerfile` and no `--version` today (verified in the tree). Work
  package 1 adds them first, so every later package is checked by CI.

## 4. Facts the plan rests on

| # | Fact | Status |
|---|------|--------|
| 1 | Claude Code 2.1.333 without a login, with `ANTHROPIC_BASE_URL` at the proxy and any placeholder credential, is answered by the subscription, print mode and interactive, with no rewrite of headers or body | verified, S5 a1 to a6, b |
| 2 | The client's token arrives in `Authorization: Bearer` (`ANTHROPIC_AUTH_TOKEN`), in `x-api-key` (`ANTHROPIC_API_KEY`) or in both (`apiKeyHelper`); `CODEX_API_KEY` arrives as a bearer | verified, S5 f, e |
| 3 | An HMAC token over run id and expiry is checked with no call and refused before upstream; Claude Code retries a 401 for about 3 minutes | verified in a scratch build, S5 f1 to f4 |
| 4 | Model, input, output, cache-creation and cache-read tokens are readable from every answer, streamed (the last `message_delta` has the totals, `cache_creation_input_tokens` included) and not; the 5 minute and 1 hour split of a cache write is only in `message_start`, which shows the first model iteration only when `message_delta.usage` carries an `iterations` array | verified, S5 d |
| 5 | The proxy must not pass the client's `Accept-Encoding` upstream, or the answer arrives compressed and unreadable | verified, S5 d |
| 6 | Runs on one account share the prompt cache | verified, S5 d |
| 7 | Every answer carries `anthropic-ratelimit-unified-status`, `-reset`, `-representative-claim`, `-7d-utilization`, `-7d-reset` | verified for a plan without a 5 hour window, S5 c; the 5 hour names: assumption, C11 |
| 8 | The unchanged proxy forwards every path with the account's token: a client read `/api/oauth/profile` | verified, S5 |
| 9 | `HEAD /api/hello` carries no credential, and a session works when it is refused | verified, S5 f |
| 10 | No Claude Code session on a server means nobody refreshes the login in use: `activeCreds` is read-only, `refreshParked` is called from `usageFor` and `takeOver` only and never for the active account | verified in the code, S5 part 2 and `accounts.go`, `proxy.go` at d589294 |
| 11 | A refresh returns a new refresh token and ends the old one; two refreshers of one login end it | documented (`CLAUDE.md` rule 3 and Codex rules; two incidents in the owner's notes) |
| 12 | A refresh token lives 28 days and every refresh renews it | documented (owner's notes) |
| 13 | A setup-token is inference only: the usage and profile endpoints answer 403 to it | documented (`CLAUDE.md` rule 5) |
| 14 | A setup-token put on a login-free client's request by the proxy is answered | assumption, C1 |
| 15 | chatgpt.com answers a login-free codex once the proxy put a pooled account on the request | assumption, C3 |
| 16 | The Codex proxy refreshes a pooled home itself, under the home's lock, re-reading inside it (`refreshCodexAuth`) | verified in the code and by `TestRefreshCodexAuthUsesWhatChangedUnderTheLock`; never run against auth.openai.com |
| 17 | The limit rotation (bench, next account, resend) works against local stand-ins | verified by the tests of `proxy_test.go` and `codexproxy_test.go`; against a real limit: assumption, C4 |
| 18 | `flock` locks are per open file, so two goroutines of one process that open `vault.lock` exclude each other | verified, 01.12.2026, in a scratch program on `fsus-dev` (the second descriptor got `EWOULDBLOCK` and the lock when the first closed) |
| 19 | `httputil.ReverseProxy` with `Rewrite` removes `Forwarded` and `X-Forwarded-*` from the outgoing request unless `SetXForwarded` is called | verified, 01.12.2026, in a scratch program (Go 1.26.8): both headers were gone upstream, and a URL set by the transport per attempt was followed |
| 23 | Without `SetURL` in `Rewrite` the outgoing request keeps the client's `Host`, and Go's transport sends `req.Host` before `URL.Host`: a transport that sets only scheme and host per attempt delivers `Host: vibemon.example.com` upstream; with `req.Host = ""` it delivers the upstream's host | verified, 02.12.2026, in a scratch program (Go 1.26.8), both cases |
| 24 | The distroless base image's `PATH` is `/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`, so a binary at `/vibemon` is not found by `kubectl exec ... vibemon` | verified, 02.12.2026, `docker image inspect gcr.io/distroless/static-debian12:nonroot` |
| 25 | The Claude Code 2.1.334 binary names `/v1/messages/count_tokens`, `/v1/messages/cache_touch`, `/v1/messages/evaluate_safeguards`, `/v1/messages/batches`, `/v1/models` and `/v1/files`; which of them a session sends to `ANTHROPIC_BASE_URL` is not known | verified (the strings of the binary on `fsus-dev`, 02.12.2026); what is sent: assumption, C8 |
| 20 | An answer of api.anthropic.com carries `anthropic-organization-id`; one of api.openai.com carries `openai-organization` and `openai-project` | documented (the vendors' API references); stripped in any case (section 15) |
| 21 | The Responses API reports `usage.input_tokens`, `usage.input_tokens_details.cached_tokens` and `usage.output_tokens` in the event `response.completed` | documented (OpenAI API reference); on chatgpt.com: assumption, C3 |
| 22 | `kubectl port-forward` reaches a listener bound to the pod's loopback | documented (Kubernetes); checked in C9 |
| 26 | Anthropic dates a snapshot id with `-YYYYMMDD` (`claude-sonnet-4-5-20250929`, `claude-opus-4-5-20251101`); its current models carry no date (`claude-opus-5-5`). OpenAI dates one with `-YYYY-MM-DD`, and a Responses answer names the snapshot it served (`"model": "gpt-4.1-2025-04-14"`) | documented (Anthropic's model list; OpenAI's API reference); what an answer names on each upstream: assumption, C1, C3, C7 |
| 27 | holo's own base URL convention carries the API path: `--base-url` / `HOLO_BASE_URL` is "the API's URL with its base path /api/v1" | verified, holo's `cmd/holo/cli.go` line 35 and `cmd/holo/main.go` line 6 on `main` (6d6941e) |

## 5. Decisions

Taken by the planner where nothing was decided. Each can be vetoed.

| # | Decision | Why |
|---|----------|-----|
| V1 | The command is `vibemon serve`. `vibemon proxy` stays the loopback pair of today. | `serve` admits tokens and spreads runs; `proxy` forwards for one desktop. Two behaviours, two names. |
| V2 | One public listener (default `:6661`) carries both harnesses: Claude Code's paths at the root, codex's under `/backend-api/codex`. A second listener (default `:6663`) carries health and metrics and is not routed by the ingress. | One host name, one service port, one ingress. The paths do not overlap. |
| V3 | The token is `vmr1.<keyId>.<workerId>.<expiry>.<mac>` (section 6.1). | S5's form plus the key id the prover proposed, so that a secret can rotate and one server can serve several endpoints. |
| V4 | holo's direction holds: vibemon polls `vibemonGrants` every 10 s and pushes `reportVibemonUsage` every 60 s. holo calls nothing. | Part A (A4, F10, A7.16). The prover's proposal of one call from holo (`POST /runs/{id}/end`) is not taken: it would make holo dial out. |
| V5 | A subscription account takes at most `runsPerAccount` live runs (default 3) before a second account is used; when every usable account is at its bound, the one with the fewest live runs takes the next. | The order stays a priority (drain the account whose week ends first), parallel sessions of one subscription throttle each other (D33: three were the safe default), and holo's `max_sessions` is meant as the sum over the accounts. |
| V6 | A Claude account sends with its setup-token when it has one, else with its login. A login beside a token is used for the usage poll only. | A credential that needs no refresh cannot be lost to a rotation. If C1 fails, tokens are not sent with and the login is the only way. |
| V7 | An API key is an account of its own in the same vault and the same order list, never a second credential of a subscription account. | A subscription and a key bill differently; one ranking with keys as reserves lets an operator move a factory to keys by changing the order. |
| V8 | An API-key account has no windows. It may carry a monthly spend ceiling in US dollars (`add-key --budget`), counted by vibemon from its own meter; without one it is usable until the provider refuses it. | The provider's own spend limit is the backstop; a ceiling the operator sees in `vibemon list` and in the metrics is the guard for an unattended factory. |
| V9 | The dashboard is unchanged and loopback only. `serve` refuses to start when `VIBEMON_WEB` names another address; `VIBEMON_WEB=off` switches it off. | It lists every account and can trigger polls. The authentication in front of it is the cluster's (`kubectl port-forward`) or SSH's. No login code. |
| V10 | No account can answer: 503 with a message that names the earliest return. An upstream 429 of the last usable account goes back as it is, as today. The run token never goes upstream. | A clear refusal. The real 429 lets Claude Code show the limit and its reset. |
| V11 | Logs and metrics name accounts by email (a key by its name). Neither is reachable from the public listener. | The operator must see which account was benched or needs a login. |
| V12 | Requests refused without a valid token are counted, not logged. | The public port gets scanner traffic; nothing a stranger sends reaches the log. |
| V13 | The account order of the server is `prefs.json` (`order`, `codexOrder`), set with the new verb `vibemon order`. An empty Claude order reads as `["auto"]` in server mode. | The order refers to vault entries, so it lies beside the vault; the image has no shell to edit a file with. `auto` drains the soonest reset first; a key account the list does not name goes after every subscription account, in both kinds (9.2). |
| V14 | Cost is computed by vibemon from a price table (embedded `prices.json`, replaceable by `pricesFile`). A model without a price is counted at the highest price of its vendor's table, flagged `unpriced` and raises a counter (10). | A7.16 wants the cost from vibemon. No answer of a provider carries an amount. An upper bound closes a budget early rather than never, and holo's cost is never 0. |
| V15 | The image is distroless static, non-root, with nothing but the binary. Accounts go in through `kubectl exec -i` on stdin. | No shell, no `claude`, no `codex` in a container that holds every login. |
| V16 | Ships as v0.5.0, the next minor after v0.4.0. If the owner tags the ten commits on main first, it is the minor after that. | The repository tags by hand; the server is a feature, nothing breaks. |

## 6. Contract with holo

This section is what both sides build. The asks in section 22 make Part A say the same.

### 6.1 The run token

```text
vmr1.<keyId>.<workerId>.<expiry>.<mac>
```

The test vector, pinned by a test on both sides (holo's phase 2 C5, `RunToken`; here
`TestRunTokenSharedVector`, section 16): key id `9f2c4e7a1b3d5f60`, secret text
`c2VjcmV0LXNlY3JldC1zZWNyZXQtc2VjcmV0LXNlY3I` (43 bytes), worker
`0d4f6c1e-8a53-4c0b-9a57-5f1d2a7be001`, expiry `1796158257`, token
`vmr1.9f2c4e7a1b3d5f60.0d4f6c1e-8a53-4c0b-9a57-5f1d2a7be001.1796158257.ixZpLCPN-xSPQ7awPsvO1MI12q9kpjkPx9plQJVcXPU`.
Verified, 02.12.2026, with Go 1.26.8's `crypto/hmac` on `fsus-dev` (and by holo's review with
Python's `hmac`).

| Part | Rule |
|------|------|
| `vmr1` | the version; another value is refused as `malformed` |
| `keyId` | names the secret, 1 to 64 characters of `A-Z a-z 0-9 _ -`; holo generates it with the secret |
| `workerId` | holo's whole worker id, a UUID in lower case with hyphens (36 characters); anything else is `malformed`. It is a map key and a log field, so it is never taken unchecked |
| `expiry` | unix seconds, decimal; holo sets the expiry of the worker's key (the role's `maxRunSeconds` plus one hour, A7.2) |
| `mac` | base64url without padding of HMAC-SHA256 over the text before the last dot, keyed with the bytes of the secret as holo answered it (no decoding) |
| secret | at least 32 bytes; vibemon reads it from a file, trims surrounding white space and refuses a shorter one at start |

The check order is: form, key id, MAC (`hmac.Equal`), expiry, ended. The MAC is checked before the
expiry so that a forged token learns nothing from the answer.

Where it arrives: `Authorization: Bearer <token>` when that value starts with `vmr1.`, else
`x-api-key`. Both headers are removed before anything goes upstream.

### 6.2 Ended runs: `vibemonGrants`

`GET <holo>/api/v1/vibemon-endpoints/<endpointId>/grants` with `Authorization: Bearer <the
endpoint's API key>`, every 10 s per endpoint; `<holo>` is `holo.url`, holo's base URL without a
path (7.1), and vibemon appends the route itself; `endpointId` is the `holo.endpointId` of the
endpoint's entry (7.1). The path names the endpoint because holo's parity gate runs every read as
one admin, and a read resolved from the caller alone could not be run (A7.16). Answer:
`{"workers": ["<workerId>", ...]}`, the endpoint's workers that stopped while their tokens have not
expired (A7.16; holo's phase 2 C7.6 `Grants`, C8 `VibemonGrantsItem`).

An endpoint here is holo's endpoint: the entries of 7.1 that share one `holo.endpointId` (two
during a rotation of the token secret) are one endpoint with one list. A token's endpoint is the
one whose entry holds the token's key id.

- vibemon replaces its list for that endpoint with every answer and stores it in `runs.json` under
  the `endpointId`, so a restart while holo is unreachable still refuses them, and a token signed
  with either key id of a rotation is checked against the same list.
- A read that fails keeps the last list. Tokens are then admitted by MAC and expiry alone: a holo
  outage must not stall every session. The gauge `vibemon_holo_grants_age_seconds` shows it.
- Two kinds of failure are told apart. A timeout, a refused connection or a 5xx is "holo
  unreachable": `vibemon_holo_calls_total{outcome="failed"}`, one log line when the outcome
  changes. A 401, 403 or 404 is a configuration error (a wrong `endpointId`, a revoked or wrong
  key): `outcome="refused"`, one log line per change that names the endpoint's entry and says
  "check holo.endpointId and holo.keyFile", and the alert of 13.5. Both keep the last list. Not
  `/readyz`: with one replica an unready pod leaves the Service, and one endpoint's wrong id would
  stop both harnesses (section 23, VS1).
- A run on the list is refused with 401 (`ended`) from the next request on. A request already
  streaming finishes.
- The window for a replay after a run ended is therefore: until holo recorded the worker stopped
  (at most five minutes after its work ended, F3) plus 10 s, and up to the token's expiry while
  holo cannot be read.

### 6.3 Usage: `reportVibemonUsage`

`POST <holo>/api/v1/vibemon/usage`, every 60 s when a total moved. holo resolves the endpoint from
the caller and refuses an entry of another endpoint's worker (phase 2 C7.6 `ReportUsage`), so a
run's entries go with the key of its own endpoint: the `holo` block of the run's `endpointId`,
which the run stores at its first request (7.2), because its key id can leave `server.json` in a
rotation before its totals are acknowledged (13.3). One batch per `endpointId`, so the runs of both
key ids of a rotation share one. The route exists from holo's release 2b; release 2a serves the
grants only (A7.16):

```json
{"entries": [
  {"workerId": "0d4f6c1e-8a53-4c0b-9a57-5f1d2a7be001", "model": "claude-haiku-5-5",
   "kind": "cache-read", "billing": "list", "tokens": 17428, "costMicroUsd": 1743}
]}
```

| Field | Rule |
|-------|------|
| `kind` | `input`, `output`, `cache-read`, `cache-write` (A7.16). `cache-write` is the sum of the 5 minute and the 1 hour writes; the cost prices them apart |
| `model` | the model as the upstream named it in its answer |
| `billing` | `list` when a subscription account answered (login or setup-token), `billed` when an API key did. Per entry, because a run can move from one to the other (ask P4) |
| `tokens`, `costMicroUsd` | totals of the worker for that model, kind and billing since its first request, never increments (F10). A report sent twice changes nothing |
| batch | per endpoint: every model, kind and billing of each of its workers whose total moved since its last acknowledged report; at most 500 entries per call, more go in further calls |
| answer | 200 with `{"refused": [{"workerId": "...", "reason": "..."}]}`: a refused worker is not sent again (ask P5). 404: holo before its release 2b, which has no usage route, but only while the same endpoint's last grants read answered 200 (holo is there, the route is not); then one log line per change ("holo has no usage route: before its release 2b"), `outcome="refused"`, and the call's runs count as acknowledged, so nothing piles up (a run whose totals move later is sent again). A 404 while the last grants read did not answer 200 (the ingress during a rollout of holo) is "any other status" (check of 02.12.2026, V2-2N). 400: holo refused the call's form, which fails the whole batch (phase 2 C8 `VibemonUsageEntry`); one log line with holo's error code and field, the call's runs are sent one run per call in the next pass, and a run whose own call answers 400 counts as refused, since a retry cannot change a 400. Any other status: the same totals go again in 60 s |
| last report | a worker that is ended or expired and has no request in flight is reported once more when its totals moved |

How long a run's record is kept:

| State of the run | What happens |
|------------------|--------------|
| token valid, not ended | kept; reported while totals move |
| ended or expired, nothing in flight, holo acknowledged the totals or refused the worker (a refusal counts as acknowledged: nothing is sent again) | deleted 10 minutes after its last request |
| ended or expired, holo did not acknowledge (unreachable, or an answer other than 200) | kept and sent every 60 s for `usageKeepDays` (default 30) after its last request, then deleted with one log line that names the worker and its totals, and `vibemon_usage_dropped_runs_total` grows |
| holo never ends the run | its token expires (`maxRunSeconds` plus one hour); from then on it is "expired" in the rows above. Nothing is lost: totals were pushed every 60 s while it ran |
| endpoint without a `holo` block (the run's `endpointId` is empty) | "acknowledged" holds at once; the metrics are the only reader |
| the run's `endpointId` has no entry in `server.json` after a restart (the endpoint was removed) | deleted with the log line and the counter of the row "did not acknowledge" |

## 7. Configuration and files

### 7.1 `server.json`

Read once at start from `--config`, else from `VIBEMON_CONFIG`, else `$VIBEMON_STATE/server.json`;
`serve` and `run-token` resolve it the same way (`serverConfigPath`), and the image sets
`VIBEMON_CONFIG=/config/server.json` (13.2). It holds no secret, only paths to them, so it can be a
ConfigMap.

```json
{
  "listen": ":6661",
  "ops": ":6663",
  "runsPerAccount": 3,
  "runInflight": 16,
  "maxInflight": 64,
  "drainSeconds": 100,
  "usageKeepDays": 30,
  "pricesFile": "",
  "endpoints": [
    {"keyId": "9f2c4e7a1b3d5f60", "harness": "claude",
     "secretFile": "/secrets/claude-token-secret",
     "holo": {"url": "https://holo.example.com",
              "endpointId": "<the endpoint's id as holo answered it>",
              "keyFile": "/secrets/claude-holo-key"}},
    {"keyId": "c41d07be92a3f815", "harness": "codex",
     "secretFile": "/secrets/codex-token-secret",
     "holo": {"url": "https://holo.example.com",
              "endpointId": "<the endpoint's id as holo answered it>",
              "keyFile": "/secrets/codex-holo-key"}}
  ]
}
```

| Field | Default | Meaning |
|-------|---------|---------|
| `listen` | `:6661` | the public listener: both harnesses |
| `ops` | `:6663` | `/healthz`, `/readyz`, `/metrics`; never behind the ingress |
| `runsPerAccount` | 3 | V5; 0 means no bound |
| `runInflight` | 16 | requests of one run in flight at once; above it 429 with `Retry-After: 1` |
| `maxInflight` | 64 | requests in flight on the listener; above it 503 with `Retry-After: 1`. With `retryBodyMax` (32 MiB, `proxy.go`) this bounds the memory of kept request bodies: 64 times the largest body |
| `drainSeconds` | 100 | how long SIGTERM waits for streams before it closes them |
| `usageKeepDays` | 30 | section 6.3 |
| `pricesFile` | empty | replaces the embedded `prices.json` |
| `endpoints[].keyId` | required | unique; two entries with one `holo` block are one endpoint during a rotation |
| `endpoints[].harness` | required | `claude` or `codex`: which paths its tokens open. holo's banner writes `claude` for a `claude-code` endpoint and `codex` for a `codex` one (phase 2 C10). An `opencode` endpoint has no entry here until check C6 settles what it needs; holo refuses to create one while `opencode` is not in its `SupportedHarnesses()` (phase 2 C5, C9.7), and ask H1 (section 22) keeps its banner from printing one |
| `endpoints[].secretFile` | required | the token secret; a file readable by others (mode `o+r`) is refused at start |
| `endpoints[].holo` | absent | `url`, `endpointId` (a UUID) and `keyFile`, all three required; two entries with one `holo` block during a rotation carry the same three, and the same `harness`. Without it no grants are read and no usage is pushed |
| `endpoints[].holo.url` | required | holo's base URL without a path: scheme `http` or `https` and the host, for example `https://holo.example.org`. vibemon appends `/api/v1/vibemon-endpoints/{endpointId}/grants` and `/api/v1/vibemon/usage` itself. A path other than an empty one or `/`, a query, a fragment or user info is refused at start: holo's own convention puts `/api/v1` into `HOLO_BASE_URL` (fact 27), and a copied `.../api/v1` would make every call a 404 |
| `endpoints[].holo.keyFile` | required | the endpoint's API key, read as `secretFile` is: surrounding white space trimmed (a trailing newline in `Authorization` makes Go's transport refuse the request before it is sent, which would read as "holo unreachable"), an empty value or a file with mode `o+r` refused at start |

The entry is what holo's "Add endpoint" banner prints, with the paths left to the admin (phase 2
C10): `{"keyId": "<key id>", "harness": "claude", "secretFile": "...", "holo": {"url": "<holo's
URL>", "endpointId": "<endpoint id>", "keyFile": "..."}}`. Ask H2 (section 22) makes holo say
that its URL there is the base URL without a path.

`serve` exits with a message that names the field when the file is missing or wrong, when a
`holo` block lacks `endpointId` or it is no UUID, when two entries with one `endpointId` differ in
`url`, `keyFile` or `harness`, when a secret is shorter than 32 bytes, when a `holo.url` has a path
or is not `http`/`https`, when a key file is empty or readable by others, when `VIBEMON_WEB` is not
loopback or `off`, and when another `serve` holds `serve.lock` in the same state directory.

### 7.2 Files, all on one volume

| Path | Mode | Written by | Holds |
|------|------|-----------|-------|
| `$VIBEMON_STATE/vault.json` | 0600 | `saveVault` (verified write, `fileSecrets`) | every account: logins with refresh tokens, setup-tokens, API keys |
| `$VIBEMON_STATE/vault.lock` | 0600 | `lockVault` | the lock of every vault read-modify-write |
| `$VIBEMON_STATE/fleet.json`, `.lock` | 0600 | `updateFleet` | benches, cached usage per account |
| `$VIBEMON_STATE/prefs.json` | 0644 | `savePrefs` | `order`, `codexOrder`; no secret |
| `$VIBEMON_STATE/history.jsonl` | 0600 | `recordHistory` | usage samples, 14 days |
| `$VIBEMON_STATE/runs.json` | 0600 | new, `writeFileAtomic` | the run table: account per run, totals, ended lists, spend per key account |
| `$VIBEMON_STATE/serve.lock` | 0600 | new | held for the life of `serve`: one server per state directory |
| `$VIBEMON_CODEX_HOMES/<email>/auth.json` | 0600 | `refreshCodexAuth` | a pooled ChatGPT login |
| `$HOME` | 0700 | nobody | set to a directory on the volume so that no resolver falls back to `/` |

The state directory is created 0700 (`updateFleet`, `lockVault` do that today). Every lock is
`flock`, so the volume is a local or block volume with one writer, never a shared file system.

`runs.json`:

```json
{
  "runs": {
    "0d4f6c1e-8a53-4c0b-9a57-5f1d2a7be001": {
      "keyId": "9f2c4e7a1b3d5f60", "endpointId": "<endpointId>", "expires": 1796158257,
      "account": "<vault key>",
      "firstAt": "2026-12-01T20:40:00Z", "lastAt": "2026-12-01T20:41:07Z",
      "seq": 12, "acked": 11, "refused": false,
      "usage": [{"model": "claude-haiku-5-5", "billing": "list", "unpriced": false,
                 "tokens": {"input": 4, "output": 8, "cache-read": 34856, "cache-write": 0},
                 "costMicroUsd": {"input": 4, "output": 40, "cache-read": 3486, "cache-write": 0}}]
    }
  },
  "ended": {"<endpointId>": ["<workerId>"]},
  "spend": {"key:anthropic-1": {"month": "2026-12", "microUsd": 1234567}}
}
```

The numbers are examples. `ended` is keyed by holo's `endpointId` (6.2). A run stores its
`endpointId` at its first request (empty without a `holo` block) and its usage is sent by it (6.3):
its `keyId` can leave `server.json` after a rotation while its totals are not yet acknowledged.
`unpriced` marks a usage total whose model the table had no price for (10). The table lives in memory under one mutex and is the truth while the process runs. One goroutine
writes the file when it changed, at most once a second, and once more at shutdown.
`ponytail:` a crash (not a SIGTERM) loses up to one second of finished requests' counts and of new
assignments; a lost assignment is picked again by the same rule. Upgrade path: an append-only
journal per request, as `history.jsonl` is.

No migration: `vault.json` gains two optional fields (`apiKey`, `budgetUsd`), both `omitempty`,
so every existing vault reads and writes byte-identical (the test of section 16 asserts it).

## 8. A request through the server

```mermaid
flowchart LR
    S["sandbox: Claude Code or codex, no login"] -->|"run token"| I["ingress, TLS"]
    I --> P["vibemon serve, port 6661"]
    P -->|"token of the run's account"| A["api.anthropic.com"]
    P -->|"pooled login or key"| O["chatgpt.com or api.openai.com"]
    P -->|"grants every 10 s, usage every 60 s"| H["holo"]
    M["Prometheus"] -->|"port 6663"| P
    P --- V["volume: vault, runs, fleet, codex homes"]
```

### 8.1 Admission, in this order

| # | Check | Answer | `reason` |
|---|-------|--------|----------|
| 1 | `HEAD` or `GET /api/hello` | 200, empty, nothing goes upstream (fact 9) | none |
| 2 | more than `maxInflight` requests in flight | 503, `Retry-After: 1` | `busy` |
| 3 | no token | 401 | `missing` |
| 4 | not the form of 6.1 | 401 | `malformed` |
| 5 | key id not configured | 401 | `unknown-key` |
| 6 | MAC differs | 401 | `mac` |
| 7 | expired | 401 | `expired` |
| 8 | worker on the ended list of the token's endpoint (6.2) | 401 | `ended` |
| 9 | the endpoint's harness is not the path's (a path under `/backend-api/codex/` is codex's, every other is Claude Code's) | 401 | `harness` |
| 10 | codex, header `Upgrade` set, whatever the method and path | 426, as `newCodexProxy` does today. Before the allow list: codex's first request is `GET /backend-api/codex/responses` with `Upgrade: websocket` (S5 e), and only a 426 makes it use HTTP for the session | `websocket` |
| 11 | method and path not on the allow list | 404 | `path` |
| 12 | body above 32 MiB (`http.MaxBytesReader` with `retryBodyMax`) | 413 | `body` |
| 13 | the run has `runInflight` requests in flight | 429, `Retry-After: 1`, no unified header, so Claude Code retries it as a throttle; on codex's paths the body's `type` and `code` are `rate_limit_exceeded`, the one 429 `codexLimit` (read from codex 0.163.0) does not take as a usage limit | `run-busy` |
| 14 | no account can answer (8.3) | 503, `Retry-After` of at most 60 | `no-account` |

Allow list, exact matches, the query string passes as sent:

| Harness | Method and path |
|---------|-----------------|
| claude | `POST /v1/messages`, `POST /v1/messages/count_tokens` |
| codex | `POST /backend-api/codex/responses`, `POST /backend-api/codex/responses/compact`, `GET /backend-api/codex/models` |

S5 saw `POST /v1/messages` and `/api/hello` only (a one-line session), and vibemon's own notes saw
`/models` and `/responses` from codex 0.163.0. The Claude Code binary names more paths (fact 25:
`cache_touch`, `evaluate_safeguards`, `/v1/models`, `/v1/files`). Whether a long session sends any
of them here is an assumption: check C8 reads `vibemon_proxy_refused_total{reason="path"}` and the
log after a real session. A refusal at row 11 carries a valid token, so it is the run's own
traffic and is logged (method, `r.URL.EscapedPath()` cut at 200 bytes, worker id); a refusal at
rows 2 to 8 is counted only (V12). The escaped path, because Go decodes `%0A` into a newline in
`r.URL.Path`, and the token holder runs code a model wrote: a decoded path could write a forged
line into the log C8 reads. A path C8 adds whose answer carries `usage` is metered too (section 10).

Error bodies have the upstream's shape so that each client prints the message:
`{"type":"error","error":{"type":"authentication_error","message":"vibemon: run token expired"}}`
on Claude Code's paths (`not_found_error`, `request_too_large`, `rate_limit_error`,
`overloaded_error` for 404, 413, 429, 503), and `{"error":{"message":"vibemon: ...","code":"<reason>"}}`
on codex's, as `newCodexProxy` answers today, except `run-busy` (row 13). That codex retries that
429 and shows the 503 in a readable way is check C12.

### 8.2 Which account answers a run

`pick` runs under the server's mutex, on a ranking cached for `proxyTokenTTL` (5 s) and dropped
by every bench:

1. `rank(v, p, &st, pickOptions{Dir: "/", Kind: kind, Ceiling: 100, Server: true})`, with `p`
   from `loadPrefs()` and its `order` read as `["auto"]` when it names no Claude account (V13),
   gives the usable accounts in order: the order list with its `auto` slot, key accounts the list
   does not name after every subscription account (9.2), without benched accounts, accounts at
   100 % of a window, and accounts the server cannot send with (section 9.1).
   `Ceiling: 100` is `switchPick`'s: an account is drained to its limit, a refused request moves on.
2. Accounts over their spend ceiling (V8, 10), benched by this process, or already refused for
   this request are dropped. For a codex run that has an account, so are accounts of the other
   sort (a ChatGPT login against an OpenAI key). The reason in full: codex resends the
   conversation's encrypted reasoning items every turn, and whether an account other than the one
   that produced them accepts them is open for every move, between two ChatGPT logins as much as
   between a login and a key (vibemon's `CLAUDE.md` lists it unverified for the desktop proxy's
   moves between logins). The rule makes no move safe. It keeps the moves the desktop Codex proxy
   already makes (between logins) and adds no new kind of move before C7 has tried it. C7 tries
   both; if a move between two logins is refused too, a codex run moves on no limit at all and
   the upstream 429 goes back (V10).
3. The run's own account, when it is still in the list, answers. This is the stickiness: the
   run keeps its prompt cache (fact 6), and a run never moves because a better account came back.
4. Else the first account in the order with fewer than `runsPerAccount` live runs. An API-key
   account has no bound.
5. Else the account with the fewest live runs, the order breaking a tie.
6. Else nobody: 503 with `earliestReturn(skipped)` in the message.

A run is live while it is not ended, not expired, and its last request is less than 30 minutes
old. An idle run that comes back keeps its account, even over the bound: the bound is a budget,
one session more slows the others and fails nothing (D33).

### 8.3 Sending, limits, dead credentials

One `http.RoundTripper` serves both harnesses (`serveproxy.go`). It reuses the pieces both
proxies share today: `keepBody`, `outgoing`, `sendAgain`, `limitBench`, `benchFloor`,
`benchAccount`, and `claudeLimit` or `codexLimit` with `peekBody`.

```mermaid
flowchart TD
    R["admitted request of run W"] --> K["pick the account of W"]
    K -->|"none"| N["503 no-account"]
    K --> C["credential: key, token, or login refreshed when it expires within 5 minutes"]
    C --> U["send upstream"]
    U -->|"usage limit"| B["bench the account in fleet.json, add it to the refused set"]
    B --> K2["pick again for W"]
    K2 -->|"an account"| U
    K2 -->|"none"| L["the upstream 429 goes back as it is"]
    U -->|"401, a login"| F["refresh once under vault.lock, send again"]
    F -->|"refused again, or refresh rejected"| D["needs a login: bench 24 h, pick again"]
    U -->|"401, a token or key"| D
    D --> K2
    U -->|"anything else"| M["meter the answer, strip headers, return it"]
```

- A usage limit is what `claudeLimit` and `codexLimit` say it is; a plain throttle passes through
  for the client to retry, as today. For an API-key account of Anthropic one more answer counts as
  a limit: a 400 whose message contains `credit balance` (documented error text; C15) benches the
  account for an hour.
- A credential upstream rejects benches its account for a day, with a reason that names the fix:
  `login rejected: vibemon capture --stdin` (after one forced refresh failed or was rejected),
  `token rejected: replace with vibemon add-token` (the prefix `addHeadlessToken` already lifts),
  `key rejected: replace with vibemon add-key`, and for a ChatGPT login
  `login rejected: vibemon codex add --auth-stdin <email>` (not the `vibemon codex add <email>` of
  `codexProxy`, whose browser flow cannot run in the image; the prefix `login rejected` stays, so
  the lift of 12 still matches).
- Each pass adds one account to the request's refused set, so there are at most as many passes as
  accounts. A body that could not be kept is not sent again (`sendAgain`).
- Requests of several runs refused together each bench the same account (`benchAccount` only
  extends) and each pick again for their own run. There is no global switch and no `moving` lock,
  because nothing global changes: no login is written anywhere.
- The server never calls `switchTo`, `takeOver`, `moveOffLimit`, `activeCreds` or `ccOAuth`, and
  never reads or writes Claude Code's credentials. A test puts a failing store behind `ccService`
  (section 16).
- Upstream per account: api.anthropic.com for every Claude account; chatgpt.com for a pooled
  ChatGPT login with the path unchanged; api.openai.com for an OpenAI key with
  `/backend-api/codex/<rest>` rewritten to `/v1/<rest>` (that `/v1/models` and
  `/v1/responses/compact` answer codex in a shape it reads is check C7). The URL is set per
  attempt, because a move can change the host, and each attempt also sets `req.Host = ""`, so the
  upstream's host goes out and not the ingress's (fact 23). Headers per attempt:

| Account | Set | Removed |
|---------|-----|---------|
| Claude login or setup-token | `Authorization: Bearer <token>` | `X-Api-Key`, `Accept-Encoding` |
| Anthropic API key | `X-Api-Key: <key>` | `Authorization`, `Accept-Encoding` |
| ChatGPT login | `Authorization: Bearer <access token>`, `ChatGPT-Account-Id` | `X-Api-Key`, `Accept-Encoding` |
| OpenAI API key | `Authorization: Bearer <key>` | `ChatGPT-Account-Id`, `X-Api-Key`, `Accept-Encoding` |

  From every outgoing request also: `X-Real-Ip` and what `Rewrite` removes by itself (fact 19).
  From every answer: `Anthropic-Organization-Id`, `Openai-Organization`, `Openai-Project`,
  `Set-Cookie`.

## 9. Accounts

### 9.1 Kinds, storage, what the server sends with

| Account | Vault key | Fields that carry it | Way in | Sends with | Usable when (`unsendable`) |
|---------|-----------|----------------------|--------|-----------|----------------------------|
| Claude login | the account's uuid | `oauth` | `capture --stdin` | the access token | a login is there and `needsReauth` is false |
| Claude setup-token | the uuid, or the email for a token alone | `headlessToken` | `add-token` (exists) | the token (V6) | a token is there |
| Anthropic API key | `key:<name>` | `apiKey`, `budgetUsd` | `add-key` | the key | always |
| ChatGPT login | `codex:<email>` | none; `auth.json` in its home | `codex add --auth-stdin` | the access token | `codexLoggedIn` |
| OpenAI API key | `codex:key:<name>` | `apiKey`, `budgetUsd`, `kind: codex` | `add-key --kind codex` | the key | always |

`keyKind` keeps telling the kind from the key's prefix, so both order lists and their fail-closed
rule work unchanged. A key account's `email` field holds its name (it is what every command takes
as the identifier); a name has no `@`, so it never collides with a login.

### 9.2 Ranking

One ranking, `rank`, with one new option (`Server`). What each kind brings to it:

| Kind | Windows | Skipped when |
|------|---------|--------------|
| Claude login | polled by the monitor every 20 minutes (`/api/oauth/usage`), as a parked account today | benched, a window at 100 %, needs a login |
| Claude setup-token alone | read from the answers' own headers (fact 7), times 100 (the header is a fraction, `0.05` in S5 c; `Usage` and `spentGauge` count 0 to 100), written through `cacheUsage` at most once a minute per account | benched, a window at 100 % |
| ChatGPT login | polled every tick (`wham/usage`), as today | benched, a window at 100 %, not logged in |
| API key | none | benched (the provider refused it), over its `budgetUsd` for the UTC month |

The spend ceiling: the meter adds every request of a key account (an unpriced one at its vendor's
highest prices, 10) to `spend[<key>]` for the
current UTC month. `pick` drops an account whose month has reached `budgetUsd` until the first of
the next month. Requests in flight can overshoot it by what they cost; that is the ceiling of this
check, and the provider's own limit is the hard one.

Key accounts go last unless the order names them. `rankAccounts` alone does not do that: it sorts
the `auto` slot by `weeklyReset` and breaks a tie by the vault key (`prefs.go`), and a token-only
account has no reset before its first answer, so `key:anthropic-1` would precede
`zed@example.com` and keep it idle for good; an empty `codexOrder` yields every Codex account by
key, `codex:key:alpha` before `codex:max@example.com`. So `rank` with `Server`, after
`accountOrder`, moves every key account that the configured list (`order`, `codexOrder` or the
project's) does not name behind every other account, a stable sort that keeps the order within
each group. `prefs.go` stays untouched. `exec`, `pick`, auto-switch
and the desktop proxies never use a key account: `rank` without `Server` skips it with the reason
`API key: used by vibemon serve only`.

### 9.3 The server owns its logins

On a desktop Claude Code refreshes the login it uses and vibemon refreshes the parked ones. On a
server no Claude Code runs, so `serve` refreshes every login it holds:

| Who | When | With |
|-----|------|------|
| the request path | the access token of the run's account expires within 5 minutes (`expiresSoon`) | `freshOAuth` |
| the request path | upstream answered 401 for that login | `freshOAuth`, forced, once per request |
| the monitor's poll | every 20 minutes for every Claude login (`usageFor` with `isActive` false, `refreshParked`) | as today |
| the Codex path | the JWT expires within 5 minutes, or a 401 | `refreshCodexAuth`, as `codexProxy.load` does today |
| the monitor's poll, server mode only | a ChatGPT token that is stale before the usage poll | `refreshCodexAuth` |

`freshOAuth(key, stale, force)` is the one new refresh function: it takes `vault.lock`, loads the vault
again inside the lock, and when the account no longer holds `stale` it returns what is there and
refreshes nothing. That is the rule `refreshCodexAuth` already follows, and it makes a burst of
requests cost one refresh. A rejected refresh sets `needsReauth`, saves, benches the account for a
day and raises `vibemon_account_needs_login`.

It takes the lock through `vaultLock(wait bool) (unlock func(), err error)`, new in `fleet.go`,
and so does the server's poll. `lockVault` returns a no-op unlock when it cannot open the file and
ignores a failed `flock`; on a desktop that is a convenience, in the server, whose invariant is one
refresh per refresh token, it would refresh without the lock. `vaultLock` returns those errors,
and `errVaultBusy` when `wait` is false and the lock is held (`LOCK_NB`); its caller refreshes
nothing without the lock. On the request path a token that expires within 5 minutes but has not
expired is tried without waiting: when the poll holds the lock, the request goes out with the
token as it is. Only an expired token or a forced refresh (a 401) waits.

In server mode the monitor treats no account as active (it never reads Claude Code's login), so
rule 3 of `CLAUDE.md` holds in its server form: there is no active account, every login is the
server's, and the server is its only refresher.

**The consequence, stated plainly.** A refresh ends the refresh token it used. So:

- one instance: one `serve` per state directory (`serve.lock`), one replica, a deployment
  strategy that stops the old pod before the new one starts, one volume with one writer;
- a login a server holds lies in no other vibemon's vault and in no Claude Code or codex home:
  not on a laptop, not on a second server, not in the directory it was made in;
- a backup of the volume does not bring a login back: the first refresh after the backup ended
  the token the backup holds. Setup-tokens and API keys survive a restore. Logins are logged in
  again;
- a server that is down for 28 days loses its Claude logins (fact 12).

Shutdown: on SIGTERM, before the drain of 7.1, `serve` calls `monitor.stop()`. It sets a flag
that `loop` checks before each tick and `pollOnce` before each account, so no tick starts during
the drain and a tick in progress ends after its current account (one call, at most 20 s), while
the drain runs alongside. A tick that started at second 99 of the drain would otherwise hold
`monitor.mu` past `terminationGracePeriodSeconds` and be killed in the middle of a refresh. After
the drain `serve` takes `monitor.mu` (free by then), then `vaultLock(true)` (a refresh in flight on
the request path finishes and saves), and exits holding both. What remains is a crash or a SIGKILL between the token endpoint's answer
and the rename of the vault: the old refresh token is spent and the new one never stored, and the
login must be logged in again (section 20).

`ponytail:` the monitor's poll holds `vault.lock` across its HTTP calls, as it does today, for the
whole poll: every call of the tick, each bounded by 20 s, and every Codex account is polled on
every 3 minute tick. A request whose token has expired waits for the rest of that poll (in
practice well under a second per call); one that is only near expiry does not wait (above).
Upgrade path: a lock per account, and a poll that takes the vault lock only to save.

## 10. Metering and cost

Only a 2xx answer of a model call is metered: `POST /v1/messages`,
`POST /backend-api/codex/responses` and `POST /backend-api/codex/responses/compact` (a compaction
is a billed model call), and any path C8 adds whose answer carries `usage`. `count_tokens` bills
nothing and is not metered. The meter wraps the
answer's body and parses while the bytes pass; it buffers one SSE line at a time (lines above
1 MiB are skipped) and, for a body that is not a stream, at most 16 MiB. It records once, when the
body ends or is closed.

| Upstream | Model | input | output | cache-read | cache-write |
|----------|-------|-------|--------|------------|-------------|
| Anthropic, stream | `message_start.message.model` | last `message_delta.usage.input_tokens` | `.output_tokens` | `.cache_read_input_tokens` | last `message_delta.usage.cache_creation_input_tokens` is `cache-write` (fact 4); of it, `message_start.message.usage.cache_creation.ephemeral_1h_input_tokens` is priced as 1 hour writes (at most the total) and the rest as 5 minute writes |
| Anthropic, JSON | `model` | `usage.input_tokens` | `usage.output_tokens` | `usage.cache_read_input_tokens` | `usage.cache_creation.*` |
| OpenAI, stream | `response.model` of the last event that carries `response.usage` | `usage.input_tokens` minus `usage.input_tokens_details.cached_tokens` | `usage.output_tokens` | `cached_tokens` | none |
| OpenAI, JSON | `model` | the same from `usage` | | | |

- A field absent from the last `message_delta` is taken from `message_start`, and a stream that
  breaks off after `message_start` records the counts of `message_start` with an output of 0. The count is a lower bound (assumption in S5, settled by
  `TestMeterStreamCutAfterStart` for the parser and by C10 for what the upstream bills).
- A body the meter cannot read (a content encoding, a body above its bound) records nothing and
  raises `vibemon_usage_unreadable_total`. So does an answer whose model is empty (an OpenAI stream
  without `response.model`, a JSON answer without `model`) or longer than 200 characters: holo
  validates every entry's `model` (`required,max=200`, phase 2 C8) and refuses the whole call for
  one bad entry (6.3). `Accept-Encoding` is removed on the way up, so Go's
  transport asks for gzip and decodes it itself (fact 5).
- codex sends its request body zstd-compressed, so nothing is read from a request; the model
  comes from the answer.

Cost: `prices.json` has one table per vendor, `{"asOf": "...", "anthropic": {...}, "openai":
{...}}`, each mapping a model id to US dollars per million tokens for `input`, `output`,
`cacheRead`, `cacheWrite5m`, `cacheWrite1h`. The vendor is the upstream that answered: Anthropic
for every Claude account, OpenAI for a ChatGPT login and an OpenAI key. A model matches its exact
id in its vendor's table, else its id with one trailing date suffix stripped (fact 26), else it is
unpriced:

| Vendor | Suffix stripped (Go `regexp`, anchored at the end) | Example |
|--------|-----------------------------------------------------|---------|
| Anthropic | `-[0-9]{8}$` | `claude-sonnet-4-5-20250929` is priced by the row `claude-sonnet-4-5` |
| OpenAI | `-[0-9]{4}-[0-9]{2}-[0-9]{2}$` | `gpt-5-2025-08-07` by `gpt-5`, `gpt-4.1-2025-04-14` by `gpt-4.1` |

Each vendor's pattern applies to its own ids only. No match by prefix: a row `claude-opus-4` would
price `claude-opus-4-5`, a row `gpt-5` would price `gpt-5.5`, other models at other prices and with
no counter to show it. One US dollar per million tokens is one micro-dollar per token, so a
request's cost per kind is tokens times price, rounded to whole micro-dollars and added to the
run's totals. The implementer fills the embedded tables from the two vendors' price pages on the
day of the work package and writes that day into the file (`"asOf"`); no price is written from
memory.

An unpriced model is counted at the highest price of its vendor's table, per column (the largest
`input` of all rows for its input, the largest `output` for its output, and so on). Its usage
total carries `"unpriced": true` in `runs.json`, one log line per model per start names it, and
`vibemon_usage_unpriced_tokens_total` grows. Its cost goes into the run's totals and a key
account's `spend` like any other, so a budget closes early rather than never, and holo's cost is
an upper bound, never 0. A key account is not shut because a model is new. The flag goes to holo: each usage entry
carries `"unpriced": true` for such a model from holo's release that accepts it (ask H3), so holo
shows the ticket's cost as an upper bound and keeps it out of its cost estimates; until that
release the field is left out, because whether holo refuses an unknown field is not verified
(6.3's 400 would refuse every run). A dated row that a price page lists separately, with a price
of its own, is copied into the table as its own row (OpenAI priced `gpt-4o-2024-05-13` above
`gpt-4o`), so stripping applies only to ids that have no row of their own (check of 02.12.2026,
VS13-N2).

For a subscription the cost is what the tokens would have cost at API list prices (`list`). For
an API key it is the same computation, marked `billed`: the key is charged per token at those
prices, and no answer names an amount (ask P6).

## 11. Code changes by file

New files (flat `package main`, no build tag: `serve` also builds on macOS, where it is not a
target):

| File | Holds |
|------|-------|
| `serve.go` | `serverConfig`, `loadServerConfig`, `cmdServe`, the two `http.Server`s (`ReadHeaderTimeout` 10 s, `IdleTimeout` 120 s, no read or write timeout: answers stream for minutes), SIGTERM drain, `serve.lock`, the admission handler of 8.1, `/healthz`, `/readyz`, the vault snapshot (5 s); it starts the monitor's loop (`newMonitor` with `server` true and auto-switch off) and, unless `VIBEMON_WEB=off`, the dashboard (`serveWeb`) |
| `runtoken.go` | `signRunToken`, `parseRunToken`, the refusal reasons, `cmdRunToken` |
| `runs.go` | the run table and its mutex, `pick` (8.2), live counts, spend per key account, load and save of `runs.json` |
| `serveproxy.go` | the `RoundTripper` of 8.3: credential per account, `freshOAuth`, URL, `Host` and headers per attempt, limit and 401 handling, the answer's header strip, usage standing from headers; the var `openaiAPI` (api.openai.com), beside `anthropicAPI` and `chatgptAPI` that exist |
| `meter.go` | the four parsers of section 10, `priceOf` (exact, the vendor's date suffix, else the vendor's highest prices and `unpriced`), `costMicroUSD`, the embedded `prices.json` |
| `holo.go` | `readGrants` (one pass over the endpoints, `GET <url>/api/v1/vibemon-endpoints/<endpointId>/grants`, `<url>` holo's base URL without a path), `reportUsage` (one pass, a batch per `endpointId`; the 404 and 400 of 6.3), the two loops, retention |
| `metrics.go` | the registry, counters and gauges, the text exposition |
| `prices.json` | the embedded price table |

Signatures that other files and the tests rely on:

```go
// runtoken.go
type runToken struct {
	KeyID, Worker string
	Expires       time.Time
}
func signRunToken(secret []byte, keyID, worker string, expires time.Time) string
// parseRunToken returns the token or the refusal reason ("missing", "malformed", "unknown-key",
// "mac", "expired"); secrets maps a key id to its secret.
func parseRunToken(header http.Header, secrets map[string][]byte, now time.Time) (runToken, string)

// runs.go
type run struct {
	KeyID      string       `json:"keyId"`
	EndpointID string       `json:"endpointId,omitempty"` // set at the first request; usage goes by it (6.3)
	Expires    int64        `json:"expires"`
	Account    string       `json:"account"`
	FirstAt    time.Time    `json:"firstAt"`
	LastAt     time.Time    `json:"lastAt"`
	Seq        int64        `json:"seq"`
	Acked      int64        `json:"acked"`
	Refused    bool         `json:"refused,omitempty"`
	Usage      []usageTotal `json:"usage,omitempty"` // usageTotal carries Unpriced bool `json:"unpriced,omitempty"` (10)
	inflight   int
}
// pick returns the account that answers worker now, never one in refused (8.2).
func (s *server) pick(worker, kind string, refused map[string]bool) (*Account, error)

// serveproxy.go
// freshOAuth returns a login's token, refreshed when it is stale (the token the caller saw
// expiring or rejected) and nobody refreshed it meanwhile. It holds vault.lock for the whole of it.
func freshOAuth(key, stale string, force bool) (OAuth, error)

// meter.go
type usage struct {
	Model                                                  string
	Input, Output, CacheRead, CacheWrite5m, CacheWrite1h   int64
}
func newMeter(kind, contentType string, body io.ReadCloser, done func(usage, bool)) io.ReadCloser
```

Seams the tests replace, as `newAuthProxy` and `newCodexProxy` have theirs: `server.upstream
func(kind string, a *Account) *url.URL`, `server.next http.RoundTripper`, `server.now func()
time.Time`, and the vars `tokenURL`, `codexTokenURL` that exist. The default `server.upstream`
reads the vars `anthropicAPI`, `chatgptAPI` and `openaiAPI` at each call, so `TestMain` can point
all three at a dead address (section 16).

```go
// fleet.go
var errVaultBusy = errors.New("vault.lock is held")
// vaultLock is lockVault that fails closed: an error when the file cannot be opened or locked,
// errVaultBusy when wait is false and another holder has it.
func vaultLock(wait bool) (unlock func(), err error)

// serve.go
// serverConfigPath is --config, else VIBEMON_CONFIG, else $VIBEMON_STATE/server.json.
func serverConfigPath(flag string) string
```

Changed files:

| File | Change | Existing behaviour |
|------|--------|--------------------|
| `accounts.go` | `Account.APIKey` (`json:"apiKey,omitempty"`), `Account.BudgetUSD` (`json:"budgetUsd,omitempty"`); `planLabel` answers `API key` for one; `(*Account).unsendable() string` (9.1); `refreshParked` splits into `refreshLogin(v, a)` (always refreshes) and itself (`if !a.OAuth.expiresSoon() { return nil }; return refreshLogin(v, a)`); `capture` splits into itself and `captureFrom(raw []byte)`, both ending in one `fileLogin(o OAuth, userID string, oauthAccount json.RawMessage)`; `addKey(v, kind, name, key string, budget float64)`; `captureFrom` lifts a bench whose reason starts with `login rejected`, as `addHeadlessToken` lifts `token rejected` | unchanged: `capture`, `refreshParked` and every caller behave as before |
| `api.go` | `usageURL` and `profileURL` become vars, as `tokenURL` is, so that a test can point them at a local server | the values are the same |
| `fleet.go` | `pickOptions.Server bool`; in `rank`, with `Server` the key accounts the configured list does not name move behind the others (9.2); after `excluded`: `case a.APIKey != "" && !o.Server` (reason above) and `case o.Server` (reason `a.unsendable()`, else the bench and usage checks); those checks move into a closure both `case o.Server` and `default` call; `vaultLock`, `errVaultBusy` | every existing call passes `Server: false` and takes the same branches; `lockVault` is unchanged |
| `monitor.go` | `(*monitor).stop()`: a flag that `loop` checks before each tick and `pollOnce` before each account (9.3, shutdown); `monitor.server bool`: `pollOnce` then takes the vault with `vaultLock(true)` and skips the tick with a notice when that fails, takes no account as active (no `activeUUID`), skips `autoRotate`, ranks with `Server: true`, refreshes a stale ChatGPT token before its poll (the home's lock under `vault.lock`, the lock order below), shows the cached usage of a token-only account and no error for a key account; `(*monitor).logNotices()` takes the closure out of `headless_linux.go` | a monitor with `server` false is today's |
| `headless_linux.go` | calls `m.logNotices()` | the same log lines |
| `codex.go` | `adoptCodexAuth(raw []byte, asked string) (home string, err error)`: writes stdin into a temporary home, asks `fetchCodexUsage` who it is, then renames it into place (`placeCodexHome`) or, for an account that has a home, replaces its `auth.json` under `.vibemon-refresh.lock` with `writeFileAtomic`, and releases that lock before it files the account under `lockVault` (never the home's lock then the vault's: the poll takes them the other way round); filing lifts a bench whose reason starts with `login rejected` (the prefix of the reason `codexProxy` gives today and of the server's, 8.3) | `codexLogin` and the browser path are untouched |
| `main.go` | the verbs of section 12, `usageText`, `var version = "dev"` | no existing verb changes |
| `justfile` | `build` passes `-ldflags "-X main.version=..."`; `check` fails when `gofmt -l .` prints a file (today it prints and passes); `image` builds the container | `check` is stricter, nothing else moves |
| `sandbox_test.go` | `runsPath()` and `serverConfigPath("")` join `TestEveryPathResolvesInsideTheSandbox`, `VIBEMON_CONFIG` joins `sandboxEnv`; `TestMain` points `usageURL`, `profileURL`, `codexUsageURL`, `codexTokenURL`, `anthropicAPI`, `chatgptAPI` and `openaiAPI` at a dead local address, as it does for `tokenURL`, and `TestNoTestReachesARealEndpoint` asserts all of them | a test that wants one of them brings its own server, as today |
| `README.md`, `CLAUDE.md` | sections 13 and 14 | |

Lock order, for everything `serve` runs:

1. `monitor.mu` (the poll), then
2. `vault.lock` (flock: the poll, `freshOAuth`, every CLI verb that writes the vault), then
3. `fleet.json.lock` (flock, inside `updateFleet`; taken alone or under 2, as today), and
4. a home's `.vibemon-refresh.lock` (flock, inside `refreshCodexAuth`): taken alone (the Codex
   request path, `adoptCodexAuth`'s replace) or under 2 (the server's poll refreshing a stale
   ChatGPT token), never with 2 taken after it. `adoptCodexAuth` releases it before `lockVault`.
   `refreshCodexAuth` takes no other lock while it holds it.

`server.mu` (the run table, the ranking cache, the in-flight counts) is a leaf: nothing else is
taken while it is held, and no file or network call happens under it; the writer of `runs.json`
copies under the lock and writes outside. The request path never takes `monitor.mu`; shutdown
takes 1 then 2 (9.3).

## 12. CLI surface after the change

```text
vibemon serve [--config <file>]            the hosted service
vibemon run-token --key <keyId> --worker <uuid> [--ttl 1h] [--config <file>]
                                           print a run token made with the configured secret: for
                                           checks and smoke tests, holo mints the real ones
vibemon add-key [--kind claude|codex] [--budget <usd per month>] <name>
                                           store an API key as an account; the key is read from
                                           stdin, never from an argument
vibemon capture --stdin                    file the login of a .credentials.json read from stdin
vibemon codex add --auth-stdin [<email>]   file the ChatGPT login of an auth.json read from stdin
vibemon order [--kind claude|codex] [<email|name|auto>...]
                                           print the order, or set it (resolved with findByEmail)
vibemon version
```

Rules of the new verbs:

- `add-key`: a name is `[a-z0-9][a-z0-9._-]{0,62}` and not `auto`. A Claude key must start with
  `sk-ant-api`; `sk-ant-oat` is answered with "that is a setup-token: vibemon add-token". A Codex
  key must start with `sk-` and not with `sk-ant-`. Run again with the same name it replaces the
  key and lifts a bench whose reason starts with `key rejected`, as `addHeadlessToken` does for a
  token.
- `capture --stdin`: reads at most 1 MiB, takes `claudeAiOauth` (`oauthFromBlob`), refreshes once
  when the access token is about to expire (nothing else holds this grant yet), asks
  `/api/oauth/profile` who it is and files it. `userID` and `oauthAccount` stay empty: a server
  never switches Claude Code. Filing lifts a bench whose reason starts with `login rejected`, so a
  login made again is used at once and not after the day's bench.
- `codex add --auth-stdin`: the same for a ChatGPT login (`adoptCodexAuth`), and it lifts the same
  bench.
- `serve` and `run-token` take `--config` as 7.1 resolves it.
- `order`: with no entry it prints the order of the kind, one per line, with what `rank` says
  about each. With entries it writes `prefs.json`; an entry that matches no account of the kind is
  an error and nothing is written. `auto` is refused for `--kind codex`.
- `remove`, `list`, `usage`, `add-token` work unchanged inside the container; `list` marks a key
  account `[key]` and its budget.

## 13. Operation

### 13.1 Getting accounts in without a desktop

Nothing interactive runs in the container. A credential is made on any machine and piped in;
`kubectl exec -i deploy/vibemon --` and `docker exec -i vibemon` are the two prefixes.

| Account | Procedure | Status |
|---------|-----------|--------|
| Claude setup-token (recommended when C1 holds) | on any machine with a browser: `claude setup-token`; then `<prefix> vibemon add-token you@example.com < token.txt`; delete the file | `add-token` from stdin: verified in the code (`cmdAddToken`). Upstream answering a login-free client on it: assumption, C1 |
| Claude login | on a Linux machine or container with `claude`: `CLAUDE_CONFIG_DIR=$(mktemp -d) claude auth login`; then `<prefix> vibemon capture --stdin < "$CLAUDE_CONFIG_DIR/.credentials.json"`; then delete that directory. Never `claude auth logout` there, never a second use of it | the file's place and form on Linux: verified by reading Claude Code 2.1.312 (`CLAUDE.md`); a real `claude auth login` on Linux followed by a capture: never run, C2. On macOS the login goes to the keychain, so this is done on Linux |
| ChatGPT login | on any machine with `codex`: `CODEX_HOME=$(mktemp -d) codex login`; then `<prefix> vibemon codex add --auth-stdin < "$CODEX_HOME/auth.json"`; delete the directory | adopting a home that was logged in by hand: verified (both of the owner's homes, `CLAUDE.md`); the upstream half: assumption, C3 |
| API key | `<prefix> vibemon add-key [--kind codex] [--budget 200] <name> < key.txt` | new; C7 |

Then `<prefix> vibemon order auto <name of a key>` and `<prefix> vibemon list`.

### 13.2 Image and its release

`Dockerfile`:

```dockerfile
FROM --platform=$BUILDPLATFORM golang:1.26 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/vibemon . \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/vibemon /usr/local/bin/vibemon
COPY --from=build --chown=65532:65532 /out/data /data
ENV HOME=/data/home VIBEMON_STATE=/data/state VIBEMON_CODEX_HOMES=/data/codex \
    VIBEMON_CONFIG=/config/server.json
VOLUME /data
EXPOSE 6661 6663
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/vibemon"]
CMD ["serve"]
```

The binary is on the base image's `PATH` (fact 24), so `kubectl exec -i deploy/vibemon -- vibemon
...` and `docker exec -i vibemon vibemon ...` find it, and `VIBEMON_CONFIG` gives `serve` and
`run-token` inside the container the mounted configuration without a flag.

The build stage cross-compiles, so `linux/amd64` and `linux/arm64` need no emulation (the owner's
cluster nodes are arm64: owner's notes). The base image brings CA certificates and time zones
(documented, distroless).

`.github/workflows/ci.yml`, the repository's first workflow:

| Job | On | Does |
|-----|----|------|
| `check` | every push and pull request | `just check` and `go test -race ./...` on `ubuntu-latest` with the Go of `go.mod`. Linux only: `secrets_linux_test.go` runs here, the macOS files are checked on the owner's Mac before a tag |
| `image` | every push and pull request | builds the image for both platforms without pushing |
| `publish` | a tag `v*`, after `check` | builds both platforms with the tag as `VERSION`, pushes `ghcr.io/mxcd/vibemon:<tag>` and `:latest` with `packages: write` |

Action versions: the ones the owner's other repositories moved to on 12.10.2026 (owner's notes:
`actions/checkout` v7, `actions/setup-go` v7, `docker/setup-buildx-action` v4,
`docker/login-action` v4, `docker/build-push-action` v7, `extractions/setup-just` v4); the
implementer confirms each is current. Two lessons from the owner's notes apply: the package's
first push must come from this workflow, never from a laptop, or the workflow can never write it;
and a package created by CI is private, making it public is a click in the package settings.

The tarballs of a release stay hand-made, as v0.1.0 to v0.4.0 were.

### 13.3 Kubernetes (one replica, a volume, the secrets, an ingress with TLS)

Plain manifests under `deploy/kubernetes/`, with a `kustomization.yaml`, and
`deploy/argocd-application.yaml` that points an ArgoCD `Application` at that directory at a tag.
What each must say:

| Object | Content that matters |
|--------|----------------------|
| `Deployment` | `replicas: 1`; `strategy: {type: Recreate}` (the old pod stops before the new one starts: one refresher); `terminationGracePeriodSeconds: 120`; `securityContext`: `runAsNonRoot`, `runAsUser: 65532`, `fsGroup: 65532`, `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, all capabilities dropped, seccomp `RuntimeDefault`; mounts `/data` (the claim), `/config` (the ConfigMap), `/secrets` (the Secret, `defaultMode: 0440`); liveness `GET /healthz` and readiness `GET /readyz` on 6663; requests 50m and 128Mi, memory limit 1Gi (enough for bodies of a few MiB; the bound is `maxInflight` times the largest body) |
| `PersistentVolumeClaim` | 1Gi, `ReadWriteOncePod` where the storage class has it, else `ReadWriteOnce`; a block or local volume, no NFS (flock) |
| `ConfigMap` | `server.json` |
| `Secret` (an example with placeholders; the owner's goes through SOPS) | one file per token secret and per holo API key |
| `Service` | port 6661 for the ingress, port 6663 for the scrape |
| `Ingress` | `ingressClassName: traefik`, `traefik.ingress.kubernetes.io/router.tls: "true"`, one host, path `/` to port 6661 only (the form of the owner's clusters: owner's notes). A comment for nginx: buffering off, read and send timeout 3600, body size 32m |
| `NetworkPolicy` | to 6661 from the ingress controller's namespace, to 6663 from the monitoring namespace |

That a stream of ten minutes and a request of 30 MiB pass Traefik with its default timeouts is an
assumption; check C9 sends both through the ingress and reaches the dashboard by port forward.

An upgrade is a new image tag in git: ArgoCD stops the pod and starts the next (about 10 to 20 s
without the proxy; waiting sessions retry). A rotation of a token secret is three steps: add the
new key id and secret to the Secret and to `server.json` and let the pod restart; switch holo to
it (ask P2); remove the old pair once the longest `maxRunSeconds` of the roles that use the
endpoint, plus one hour, has passed since "Activate" (at most 25 h: holo's `MaximumMaxRunSeconds`
86400 plus `WorkerKeyGrace`, phase 2 C5). A token signed just before "Activate" lives that long,
and A7.16 keeps it valid while the server holds the old secret.

### 13.4 A single server with Docker

```sh
docker volume create vibemon-data
docker run -d --name vibemon --restart unless-stopped \
  -p 127.0.0.1:6661:6661 -p 127.0.0.1:6663:6663 \
  -v vibemon-data:/data -v /etc/vibemon:/config:ro -v /etc/vibemon/secrets:/secrets:ro \
  --read-only --cap-drop ALL \
  ghcr.io/mxcd/vibemon:v0.5.0
docker exec -i vibemon vibemon add-token you@example.com < token.txt
docker exec vibemon vibemon list
```

A reverse proxy on the host terminates TLS and forwards to `127.0.0.1:6661`. `/etc/vibemon` holds
`server.json`; the secret files are owned by uid 65532 with mode 0400.

### 13.5 Dashboard, health, metrics, logs, alerts

- Dashboard: `kubectl port-forward deploy/vibemon 6660:6660`, then `http://localhost:6660`. Its
  `guard` (loopback `Host`, `HX-Request` on a POST) is unchanged. It shows what the monitor polled;
  no account is "active".
- `/healthz`: 200 while the process serves. `/readyz`: 200 when the configuration loaded and the
  vault can be read, else 503 with one line that holds no secret. "No account usable" does not
  make it unready: the 503 of 8.1 says more than a missing backend would.
- `/metrics`, all label values from closed sets (`harness`: `claude`, `codex`; `account`: an
  account of the vault; `model`: a model of the price table or `other`; no worker, run, token or
  key id is ever a label):

| Metric | Type | Labels |
|--------|------|--------|
| `vibemon_build_info` | gauge | `version` |
| `vibemon_proxy_requests_total` | counter | `harness`, `code` |
| `vibemon_proxy_refused_total` | counter | `harness`, `reason` (the reasons of 8.1) |
| `vibemon_proxy_inflight` | gauge | `harness` |
| `vibemon_runs` | gauge | `harness`, `account` (live runs) |
| `vibemon_account_usable`, `vibemon_account_needs_login` | gauges, 0 or 1 | `harness`, `account` |
| `vibemon_account_window_percent` | gauge | `harness`, `account`, `window` (`session`, `weekly`) |
| `vibemon_account_moves_total` | counter | `harness`, `reason` (`limit`, `login`, `removed`) |
| `vibemon_refresh_total` | counter | `harness`, `outcome` (`ok`, `rejected`, `failed`) |
| `vibemon_usage_tokens_total` | counter | `harness`, `account`, `model`, `kind` |
| `vibemon_usage_cost_usd_total` | counter | `harness`, `account`, `model`, `billing` |
| `vibemon_usage_unpriced_tokens_total`, `vibemon_usage_unreadable_total` | counters | `harness` |
| `vibemon_usage_unreported_runs` | gauge | none |
| `vibemon_usage_dropped_runs_total` | counter | none |
| `vibemon_holo_calls_total` | counter | `call` (`grants`, `usage`), `outcome` (`ok`, `failed`, `refused`: 6.2) |
| `vibemon_holo_grants_age_seconds` | gauge | none |

- Alerts worth having (the README lists them as rules): `vibemon_account_needs_login == 1`;
  no usable account of a harness; `vibemon_holo_grants_age_seconds > 120`;
  `vibemon_holo_calls_total{outcome="refused"}` growing (a configuration error, 6.2; while holo is
  before its release 2b the usage calls count here too, and the alert is right: no usage reaches
  it, 6.3);
  `vibemon_usage_unreported_runs` growing for an hour; `vibemon_usage_unpriced_tokens_total`
  growing.
- Logs go to stderr, one line per request whose token was valid (admitted, or refused at rows 9
  to 14 of 8.1): method, the escaped path without its query (`r.URL.EscapedPath()`, at most 200
  bytes: 8.1), status, worker id, account, the refusal's reason
  or what a move did. Never in a log: a token of any kind, an `Authorization` or `x-api-key`
  value, a request or answer body, a query string, anything of a request refused at rows 2 to 8.
  An upstream's limit message becomes a bench reason as today (`truncate` to 90).

## 14. README and `CLAUDE.md` text

`README.md` gets a section "Server mode (`vibemon serve`)" after "Linux (headless)". It carries
sections 13.1, 13.3 and 13.4 as commands, the table of 7.1, and these paragraphs verbatim:

> **One server, one volume, and the server alone holds its logins.** Refreshing a login ends the
> refresh token that was used. `vibemon serve` refreshes every login it holds, so nothing else may:
> run one replica, on one volume with one writer, and stop the old instance before the new one
> starts. A login you give to a server must exist nowhere else: not in the vault of the menu bar
> app, not in a Claude Code or codex home, not on a second server. Log in for the server in a
> throwaway directory, pipe the file in, delete the directory. The same account on your laptop is
> a login of its own.
>
> **A backup does not bring a login back.** The first refresh after a backup ended the token the
> backup holds. Setup-tokens and API keys survive a restore; logins are logged in again. A server
> that is down for four weeks loses its Claude logins.
>
> **Whoever holds a valid run token spends your accounts.** The server checks the token, the path
> and nothing else about a client. Keep the token secrets and the volume as you keep the logins.
>
> **A subscription is yours.** Anthropic's terms allow the real Claude Code on your own
> subscription and name API keys as the way for work on behalf of others. A factory that works
> tickets of more than one person belongs on API-key accounts: `vibemon add-key`, then put the key
> first in `vibemon order`.

`CLAUDE.md` gets: a sentence under rule 3 ("In server mode there is no active account: `serve`
never reads Claude Code's login, refreshes every login in its vault and is the only process that
may; `freshOAuth` re-reads the vault under `vault.lock` before it refreshes"); a sentence under the
Codex rules ("in server mode the poll refreshes a stale token too: no codex runs in a pooled home
there"); a section "Server mode" with the lock order of section 11 and the rule that the run token
never goes upstream; the new files in the layout table; `runs.json` in the state paragraph; and
the open checks of section 21 in the "Unverified" paragraph, each removed when its check is done.

## 15. Security

The service spends subscriptions and keys for anyone who holds a valid token. Threats and answers:

| Threat | Answer | What remains |
|--------|--------|--------------|
| A token is stolen from a sandbox | It is one run's: it expires with the worker's key, holo ends it within 10 s of the worker's stop (6.2), it opens the paths of its own harness only, at most `runInflight` requests at once, and everything it spends is counted on that run | Until the run ends the thief spends as the run does. The supervisor ends the session; the token only locks the door (S5) |
| A token is replayed after its run ended | The ended list, persisted across restarts | Up to five minutes and 10 s by contract (F3), and until the expiry while holo cannot be read |
| A token is forged or guessed | HMAC-SHA256 with a secret of at least 32 bytes, compared in constant time, MAC before expiry | A leaked secret mints any token: it is a file in a Secret, never in the image, an argument or the environment, and it rotates by key id |
| A token of one harness is used on the other's paths | Refused (`harness`): an endpoint's tokens open its own paths only | |
| A client asks for a path that reveals the account (`/api/oauth/profile`, `/api/oauth/usage`: readable today, fact 8) | The allow list of 8.1; everything else is 404 before anything goes upstream | |
| An answer reveals the account | Organisation headers and cookies are removed (8.3) | The rate limit headers of an answer and of a passed 429 show an account's utilisation and reset, not who it is |
| The client's credential reaches a provider | The handler removes `Authorization` and `x-api-key` and sets the account's; with no account nothing is sent (V10). `TestServeNeverForwardsTheRunToken` | |
| Request bodies and answers in logs | Never logged, never written. The meter keeps counts and the model name | A core dump or a debugger on the pod sees them, as on any proxy |
| Secrets in logs | Section 13.5; `TestServeLogsCarryNoSecret` searches the log for every secret of the test | |
| The admin surface | There is none on the network. Accounts change through commands in the container (`pods/exec` or `docker exec`); the ops port has health and metrics; the dashboard is loopback | Who may exec into the pod, read the Secret or mount the volume holds every login. That is the cluster's access control |
| The vault at rest | Mode 0600 on a volume one pod mounts | Plain JSON: a snapshot or backup of the volume is a copy of every login. Keep the volume out of backups that leave the cluster, or accept it |
| Memory exhaustion | `maxInflight`, 32 MiB per body, header timeout | 64 bodies of 32 MiB exceed the example's memory limit; the operator sizes one of the two |
| A stranger floods the port | Refusals before a token cost a MAC and are not logged; rate limiting is the ingress's | |
| A second refresher | `serve.lock`, `Recreate`, one writer on the volume | A copy of a login in another vault cannot be seen by the server; a rejected refresh says so in the log and the metric |
| The terms of a subscription | Stated in the README (section 14); API-key accounts are first-class | The owner's call (S5, "Not proven here") |

## 16. Tests

Assert-based `testing`, no framework, fixtures as string constants, every test in the sandbox of
`TestMain`. No test reaches a real endpoint: `tokenURL` already points at a dead address
(d589294), and `TestMain` now does the same for the four other endpoints vibemon calls by itself
(`usageURL`, `profileURL`, `codexUsageURL`, `codexTokenURL`) and for the three model upstreams
(`anthropicAPI`, `chatgptAPI`, `openaiAPI`), which the default `server.upstream` reads, so a serve
test that keeps the default sends a fixture credential nowhere; every upstream, holo included, is an
`httptest.Server` behind the seams of section 11. No sleeps: clocks are
`server.now`, the loops of `holo.go` are driven by calling their one-pass functions.

| File | Tests |
|------|-------|
| `runtoken_test.go` | `TestRunTokenRoundTrip`; `TestRunTokenRefusals` (table: no header, four parts, wrong version, a worker id that is not a UUID, an unknown key id, a MAC of another secret, one flipped character, an expiry in the past, a valid MAC over an expired token answers `expired` and a forged expired one answers `mac`); `TestRunTokenReadFromEitherHeader`; `TestRunTokenSharedVector` (the vector of 6.1, the same as holo's phase 2 C5: `signRunToken` gives the token byte for byte, and `parseRunToken` with a clock before `1796158257` accepts it) |
| `serve_test.go` | `TestServeAdmissionOrder` (each row of 8.1 with the status, the body's shape and the counter's reason; package 3 asserts rows 1 to 7, 9 to 12, and 14 with its stub; package 4 adds row 8 with an ended list the test sets and row 13, whose codex body has type and code `rate_limit_exceeded`: both need `runs.go`); `TestServeAllowList` (profile, usage, `/v1/models`, a path with `..`, a wrong method: 404, nothing reached upstream); `TestServeCodexUpgradeIs426` (`GET /backend-api/codex/responses` with `Upgrade: websocket` answers 426, not 404); `TestServeHelloAnswersLocally`; `TestServeHarnessOfTheToken`; `TestServeRefusesASecondInstance`; `TestServeConfigErrors` (a short secret, a world-readable secret file, a dashboard address off loopback, a duplicate key id, a `holo` block without `endpointId` or with one that is no UUID, two entries of one `endpointId` with another `keyFile`, a `holo.url` of `https://h/api/v1` or `https://h/x` or `ftp://h`, an empty key file, a key file with mode `o+r`; accepted: `https://h` and `https://h/` build the same request path `/api/v1/vibemon-endpoints/<id>/grants`, and a key file ending in a newline sends the key without it); `TestServeConfigPath` (`--config`, else `VIBEMON_CONFIG`, else the state directory); `TestServeDrainsOnShutdown` (a stream in flight finishes, `runs.json` is written, the process exits holding `vault.lock`; a poll over three accounts that is in progress at SIGTERM stops after its current account, and no tick starts during the drain); `TestServeLogsCarryNoSecret` (a refusal at row 11 logs its method and escaped path, `/v1/x%0Ay` stays one line with `%0A` in it and a path of 300 bytes is cut at 200; one at rows 2 to 8 logs nothing); `TestServeNeverReadsClaudeCodeCredentials` (a store that fails the test on `ccService` under a round trip, a limit move and a poll) |
| `runs_test.go` | `TestPickIsStickyPerRun`; `TestPickFillsAnAccountThenTheNext` (bound 3: runs 1 to 3 on the first, 4 on the second); `TestPickDoublesUpWhenAllAreFull`; `TestPickKeepsARunWhenABetterAccountReturns`; `TestPickSkipsBenchedSpentAndUnsendable`; `TestPickKeyAccountsLastInAuto` (a token-only `zed@example.com` without a reset and `key:anthropic-1` under `["auto"]`: the token account first; an empty Codex order with `codex:key:alpha` and `codex:max@example.com`: the login first; a key the order names keeps its place); `TestPickCodexRunKeepsItsSort` (a codex run on a login does not move to a key, and back); `TestPickBudget` (over the month's ceiling: skipped until the first of the next month; a new month clears it; an unpriced model answered is counted at its vendor's highest prices, so the ceiling is reached early and the account stays usable below it); `TestRunsSurviveARestart` (assignment, totals, ended list, the run's `endpointId`: a run whose key id was removed from `server.json` before the restart is still sent with its endpoint's key); `TestLiveRunsForgetIdleOnes` |
| `serveproxy_test.go` | `TestServeSendsWithTheRunsAccount` (two runs, two accounts, each upstream request carries its own token, and the stub receives its own host as `Host`, not the client's); `TestServeNeverForwardsTheRunToken`; `TestServeHeadersPerAccountKind` (the table of 8.3); `TestServeOpenAIKeyRewritesThePath`; `TestServeLimitMovesOnlyTheRunsOfThatAccount`; `TestServeLimitSendsAgainUntilAnAccountAnswers`; `TestServeLastAccountRefusedPassesThe429`; `TestServeNoAccountIs503`; `TestServeThrottlePassesThrough`; `TestServeRefreshesAnExpiringLogin`; `TestServe401RefreshesOnceAndSendsAgain`; `TestServeDeadLoginIsBenchedAndTheRunMoves` (a dead ChatGPT login is benched with `login rejected: vibemon codex add --auth-stdin <email>`); `TestFreshOAuthUsesWhatChangedUnderTheLock` (the twin of `TestRefreshCodexAuthUsesWhatChangedUnderTheLock`: two callers, one request at the token endpoint); `TestFreshOAuthDoesNotWaitForANearExpiry` (the lock held by the test: a token near expiry goes out as it is, an expired one waits); `TestFreshOAuthRefusesWithoutTheLock` (`vault.lock` unopenable: an error, no request at the token endpoint); `TestServeStripsAccountHeaders`; `TestServeStreamsIncrementally` (as `TestProxyStreamsIncrementally`, through the meter); `TestStandingFromHeaders` (a utilisation of `0.05` is stored as 5) |
| `meter_test.go` | `TestMeterAnthropicStream` and `TestMeterAnthropicJSON` (the recorded shapes of S5 d, with and without the `iterations` array; `cache-write` from the last `message_delta`); `TestMeterStreamCutAfterStart`; `TestMeterOpenAIStream`, `TestMeterOpenAIJSON`; `TestMeterCompactIsMetered`; `TestMeterLeavesTheBodyUntouched` (byte-identical); `TestMeterSkipsWhatItCannotRead` (also an answer with an empty model, and one with a model of 201 characters: nothing recorded, `vibemon_usage_unreadable_total` grows); `TestCost` (5 minute and 1 hour writes priced apart, and a table of ids against a fixture table with rows `claude-sonnet-4-5`, `claude-opus-4`, `gpt-5`, `gpt-4.1`: `claude-sonnet-4-5-20250929` priced by `claude-sonnet-4-5`; `gpt-5-2025-08-07` by `gpt-5`; `gpt-4.1-2025-04-14` by `gpt-4.1`; unpriced, at the vendor's highest prices with `unpriced` set: `claude-opus-4-5` (no prefix match), `gpt-5.5`, `gpt-5-20250807` (Anthropic's form on an OpenAI id), `claude-sonnet-4-5-2025-09-29` (OpenAI's form on an Anthropic id), `claude-sonnet-4-5-20250929-20250929` (one suffix only)) |
| `holo_test.go` | `TestGrantsAtHolosPath` (a stub of holo serves only `/api/v1/vibemon-endpoints/<id>/grants` with the endpoint's key: it answers the list, then fails; the listed worker is refused with `ended`, and after the failure still refused); `TestGrantsReplaceTheList`; `TestGrantsFailureKeepsTheLastList`; `TestGrantsConfigErrorIsTold` (a 404 counts `refused`, logs once, keeps admitting; a 503 counts `failed`); `TestGrantsOneListPerEndpoint` (two key ids of one `endpointId`: a worker listed ends tokens of either); `TestEndedRunIsRefusedAfterARestart`; `TestUsageGoesWithTheRunsEndpoint` (runs of a Claude and a Codex endpoint: two calls, each with its own key, each holding only its runs); `TestUsageReportsTotalsOnce` (a second pass with no change sends nothing); `TestUsageRetriesUntilAcknowledged` (a grants 404 together with a usage 404: kept and sent again; a 503 is sent again; a 404 is logged once, counted `refused` and acknowledged, so the next pass sends nothing); `TestUsageBadRequestIsolatesTheRun` (a stub that answers 400 to any call holding one worker: the next pass sends one call per run, the other runs are acknowledged, that one counts as refused and is not sent again); `TestUsageRefusedWorkerIsNotSentAgain`; `TestUsageBatchesOf500`; `TestRetention` (the rows of 6.3, a refused run deleted as an acknowledged one) |
| `metrics_test.go` | `TestMetricsExposition` (parses as the text format, no label value is a worker id or a token) |
| `sandbox_test.go` | `TestNoTestReachesARealEndpoint` (new: every URL var of section 11 points at the dead address under `TestMain`) |
| `accounts_test.go`, `fleet_test.go`, `codex_test.go`, `monitor_test.go` | `TestVaultRoundTripKeepsClaudeEntriesUnchanged` extended (no `apiKey`, no `budgetUsd` in a Claude entry); `TestAddKey` (prefix rules, name rules, replacing lifts the bench); `TestCaptureFromStdin` (profile from a local server; an expiring token is refreshed first; a `login rejected` bench is lifted); `TestRankServerOption` (a key account is skipped without `Server`, usable with it; a token-only and a login-only account both usable); `TestAdoptCodexAuth` (new home, existing home, a login that is not the email asked for, the `../../.codex` name, a `login rejected` bench lifted, the home's lock free when the vault's is taken); `TestMonitorServerModeHasNoActiveAccount`; `TestOrderVerb` |

The five tests `CLAUDE.md` names as the guards of the destructive paths stay green and untouched.

## 17. Gates

Per work package:

```sh
just check                 # tests, gofmt (now failing on a listed file), vet
go test -race ./...
```

Before the tag: `docker build` for both platforms; the image starts with the example
configuration mounted and answers `/healthz`; a request without a token gets 401 and one with a
token from `docker exec vibemon vibemon run-token ...` (no `--config`: `VIBEMON_CONFIG`) is
admitted; `just check` on the Mac (the macOS files are not built on
Linux). No new line in `go.mod`'s `require` blocks.

## 18. Work packages

Each is one pull request that leaves `just check` green and the desktop behaviour unchanged. The
order is the build order; 6 and 7 can swap. `metrics.go` comes with package 3, because its
admission test asserts the refusal counter, and each later package adds the counters of its own
call sites, so every check a package enables has its counter to read.

| # | Pull request | Content | Checks it enables |
|---|--------------|---------|-------------------|
| 1 | `ci: check on every push, a strict gofmt, vibemon version` | `.github/workflows/ci.yml` (job `check`), `justfile` (`check`, `build` with the version), `var version`, the verb `version` | |
| 2 | `feat(accounts): API keys, logins from stdin, the order verb` | `accounts.go` (fields, `unsendable`, `refreshLogin`, `captureFrom`, `fileLogin`, `addKey`, the lifted bench), `fleet.go` (`Server`, key accounts last), `codex.go` (`adoptCodexAuth`), `main.go` (`add-key`, `capture --stdin`, `codex add --auth-stdin`, `order`), their tests | |
| 3 | `feat(serve): the listener and admission by run token` | `runtoken.go` (with `TestRunTokenSharedVector`), `serve.go` (configuration with `endpointId` and `serverConfigPath`, listeners, timeouts, drain, `serve.lock`, admission, health), `run-token`, `metrics.go` (the registry, the exposition, `vibemon_proxy_requests_total` and `vibemon_proxy_refused_total`), `sandbox_test.go`; behind admission a handler that answers 503 `no-account`; `TestServeAdmissionOrder` for rows 1 to 7, 9 to 12 and 14 | |
| 4 | `feat(serve): an account per run, limits move a run, the server refreshes its logins` | `runs.go`, `serveproxy.go`, `fleet.go` (`vaultLock`), `monitor.go` (`server`, `logNotices`), `headless_linux.go`, `/readyz`, the counters of their call sites (`vibemon_refresh_total`, `vibemon_account_moves_total`), rows 8 and 13 of `TestServeAdmissionOrder` | C1, C2, C3 (upstream half), C7, C8, C12, C13 |
| 5 | `feat(serve): usage and cost per run` | `meter.go`, `prices.json`, totals and spend in `runs.go`, the budget in `pick`, standing from headers, the usage counters | C3 (usage fields), C10, C11, C15 |
| 6 | `feat(serve): ended runs from holo, usage to holo` | `holo.go` (holo's paths, `TestGrantsAtHolosPath`), retention, `vibemon_holo_calls_total` | against a stub at holo's paths until its phase 2 exists |
| 7 | `feat(serve): gauges` | the gauges of 13.5 (`vibemon_build_info`, `vibemon_proxy_inflight`, `vibemon_runs`, `vibemon_account_usable`, `vibemon_account_needs_login`, `vibemon_account_window_percent`, `vibemon_usage_unreported_runs`, `vibemon_holo_grants_age_seconds`), `TestMetricsExposition` | |
| 8 | `build: container image, publish on a tag, example deployment` | `Dockerfile`, `.dockerignore`, jobs `image` and `publish`, `deploy/` | C9 |
| 9 | `docs: server mode` and the tag | `README.md`, `CLAUDE.md` (section 14), the results of the checks, v0.5.0 | C4, C5, C6 stay open and say so |

A check's result is written into the pull request that enabled it and, when it holds, its line
leaves `CLAUDE.md`'s "Unverified" paragraph. C1 decides one line of code in package 4: when the
upstream refuses a setup-token from a login-free client without the beta `oauth-2025-04-20`, the
server appends that value to `anthropic-beta` for login and token accounts; when it refuses it
with the beta too, V6 falls and tokens are not sent with.

## 19. File tree after the plan

```text
.github/workflows/ci.yml          new
Dockerfile, .dockerignore         new
deploy/kubernetes/{kustomization,deployment,pvc,configmap,secret.example,service,ingress,networkpolicy}.yaml   new
deploy/argocd-application.yaml    new
deploy/server.example.json        new
serve.go, serve_test.go           new
runtoken.go, runtoken_test.go     new
runs.go, runs_test.go             new
serveproxy.go, serveproxy_test.go new
meter.go, meter_test.go           new
holo.go, holo_test.go             new
metrics.go, metrics_test.go       new
prices.json                       new
accounts.go, api.go, fleet.go, monitor.go, headless_linux.go, codex.go, main.go, justfile   changed
accounts_test.go, fleet_test.go, codex_test.go, monitor_test.go, sandbox_test.go    changed
README.md, CLAUDE.md              changed
proxy.go, codexproxy.go, web.go, prefs.go, exec.go, limits.go, history.go,
secrets*.go, keychain_darwin.go, gui.go, icon.go, frontend/, web/                   untouched
```

## 20. Risks

| Risk | Answer |
|------|--------|
| The server is a single point and holds every login (holo A9) | By decision. A restart is seconds; `Recreate` and the lock keep it single; alerts on the metrics of 13.5 |
| A login dies (a rotation lost to a copy elsewhere, 28 days down, revoked) | The account is benched, its runs move, the metric and the log say which; the others carry on. With setup-tokens (V6) the path that can fail this way is the usage poll only |
| A real usage limit behaves differently from the stand-ins | The classifier is the one the desktop proxy uses; C4 |
| A per-model limit benches the whole account, and every run on it moves and loses its cache | Today's documented ceiling (`proxy.go`). Upgrade path: a bench per account and model |
| The allow list is too narrow for a long session | Refusals with a valid token are logged with method and path, and counted (8.1, 13.5); C8 before the tag |
| A crash or SIGKILL between the token endpoint's answer and the vault's rename loses a login | The refresh token is spent and the new one not stored; a SIGTERM waits for the refresh (9.3). The account is benched with `login rejected` on its next refresh and is logged in again |
| holo's grants answer 401, 403 or 404 (a wrong `endpointId` or key) | Ended tokens stay valid to their expiry as in an outage, but the log names it, `outcome="refused"` counts it and an alert fires (6.2) |
| The price table goes stale or misses a model | Tokens are always right; an unpriced model is counted at its vendor's highest price, flagged and logged, so a cost is an upper bound and a budget closes early; `pricesFile` replaces the table without a release |
| A crash loses a second of counts | Named in 7.2; a SIGTERM loses nothing |
| The poll blocks a refresh on the request path | Named in 9.3 |
| `gofmt` now fails `just check` | Intended; the tree is clean at d589294 (verified) |
| Memory under large bodies | `maxInflight` and the limit are both in the operator's hand (7.1) |
| The vault is plain JSON on the volume | Section 15 |

## 21. Unverified, and the check that settles each

| # | Assumption | Check | Enabled by |
|---|------------|-------|-----------|
| C1 | A setup-token put on a login-free Claude Code's request is answered, with or without `oauth-2025-04-20` | `add-token`, a `run-token`, then S5's case a1 against `serve`; if refused, once more with the beta appended; read the `model` of the answer and confirm the table prices it (fact 26) | package 4 |
| C2 | `claude auth login` in a throwaway `CLAUDE_CONFIG_DIR` on Linux gives a `.credentials.json` that `capture --stdin` files, and the server refreshes it past one expiry | the procedure of 13.1, then a request after the token's `expiresAt` has passed; `vibemon_refresh_total{outcome="ok"}` grew and the request was answered | package 4 |
| C3 | chatgpt.com answers a login-free codex through a pooled account, interactive too, and its stream carries `response.usage` | `codex add --auth-stdin`, then S5's command e against `serve`; read the run's totals; read the `model` of the answer and confirm the table prices it (no `unpriced` in `runs.json`) | packages 4 and 5 |
| C4 | The rotation against a real usage limit: bench, next account, the resend answered | cannot be forced. Settled by the first real limit on the server: `vibemon_account_moves_total{reason="limit"}` grows and no session saw a 429; or by a week of the owner's own use of the desktop proxy | open after the tag |
| C5 | On an account with extra usage on, a proxied request is paid from the plan (S5 c) | the account's usage page before and after the first factory run: `claude_code` moved, the spend did not | open; holo's first run |
| C6 | OpenCode through the server | on a subscription it is expected to fail (S5 b.1: a request not shaped like Claude Code's was refused). On an API-key account: one OpenCode session against `serve`, reading the refused paths | holo's phase 2 (D32) |
| C7 | An Anthropic key answers Claude Code's request with `x-api-key` and the same usage fields; an OpenAI key answers codex's requests at `api.openai.com/v1/responses`, `/v1/responses/compact` and `/v1/models` in shapes codex reads; and whether a codex run may move to another account at all, which carries its encrypted reasoning items to an account that did not produce them: from a ChatGPT login to a key, and between two ChatGPT logins | one key each, S5's cases a1 and e against `serve`, a compaction, codex's model list; the `model` of each answer priced by the table (fact 26); then one codex run moved by hand from a login to a key, and one moved by hand between two ChatGPT logins. Until it holds, a codex run moves only between accounts of one sort (8.2). If the move between logins is refused, a codex run moves on no limit at all and the 429 goes back (V10); if only the move to a key is refused, the one-sort rule stays | package 4 |
| C8 | A long session needs no path beyond the allow list: tools, a subagent, a compaction, `count_tokens`, interactive mode, a session that waits for a person (`cache_touch`, fact 25) | one real session of each harness; the refused-path counter stays 0, or the log names the paths and the list grows (a model call among them is metered) | package 4 |
| C9 | Traefik passes a ten-minute stream and a 30 MiB body; the dashboard is reached by port forward | the deployment of 13.3 on a cluster | package 8 |
| C10 | What Claude Code does when a stream is cut by a restart, and that the meter's count for it is a lower bound | restart `serve` during a long answer; read the session and the run's totals | package 5 |
| C11 | The 5 hour window's header names (`anthropic-ratelimit-unified-5h-utilization`, `-5h-reset`) | read one answer of an account whose plan has that window | package 5 |
| C12 | How Claude Code and codex show the 503 `no-account` and the 429 `run-busy`; that codex retries a 429 with type and code `rate_limit_exceeded` and does not end its turn as a usage limit | bench every account by hand in `fleet.json`, send one request; set `runInflight` to 1 and run two of codex's requests at once | package 4 |
| C13 | A second login of the same account on another machine is a grant of its own (S5) | the account of C2 is also logged in on the owner's laptop, by a login of its own, for three days; neither side needs a new login | package 4 |
| C14 | Nothing of this ran on macOS | `just check` on the Mac before the tag; `serve` itself is not a macOS target | package 9 |
| C15 | An Anthropic key without credit answers 400 with `credit balance` in the message | seen when it happens; until then the pattern is the documented text | open |

Also open and not a check of this plan: the terms of a subscription for a factory that works for
more than one person (S5). The plan's answer is that keys are accounts from the first version.

## 22. Asks to holo

### 22.1 Asks to Part A (`holo-factory.md`): all folded

Part A took P1 to P10 with its review round 1 (its A10 row of this plan, its A11 record): A5
holds `token_key_id` and `next_token_key_id`, A7.16 holds the token's text, the vector, the
rotation, the routes, `billing` in the key of `worker_usage`, the two forms of `base_url`, the
limit's meaning and the kept list, A9 the backup. They stay here as the record. P3 is the text
holo's phase 2 asked for (its C19, ask V3), which A7.16 already has. Checked for consistency
against A7.16 on 02.12.2026: no difference to section 6.

| # | Where | Change |
|---|-------|--------|
| P1 | A7.16 "a run's token", F10 | The token is the text `vmr1.<keyId>.<workerId>.<expiry>.<mac>` of section 6.1: the key id of the secret, the worker's whole id in lower case, the expiry of the worker's key in unix seconds, and the unpadded base64url of HMAC-SHA256 over the text before the last dot, keyed with the bytes of the secret as it was answered |
| P2 | A5 `vibemon_endpoints`, A7.1 phase 2, A7.16 "endpoint" | A secret has a key id: columns `token_key_id`, and `next_token_key_id` with `next_token_secret` (sealed) for a rotation in two steps. `createVibemonEndpoint` answers the key id with the secret. New `rotateVibemonEndpointSecret` (answers a new pair once; holo keeps signing with the old one) and `activateVibemonEndpointSecret` (holo signs with the new one). The secret is at least 32 random bytes as base64url text; the key id is random, not derived from the endpoint's id. Reason: vibemon must hold a secret before the first token signed with it arrives |
| P3 | A7.1 row `vibemonGrants`, `reportVibemonUsage`; A7.16 | Their routes: `GET /api/v1/vibemon-endpoints/{id}/grants` answering `{"workers": [...]}`, for the endpoint's own key and an admin, and `POST /api/v1/vibemon/usage`, the endpoint resolved from the caller as `heartbeatHost` resolves the host. vibemon polls; it holds no socket (folded: Part A A7.16 has it so) |
| P4 | A7.16 "usage", A5 `worker_usage`, A7.17 "cost" | An entry carries `billing` (`list` or `billed`), set by vibemon from the account that answered, and `billing` joins the key of `worker_usage`. Reason: a run can move from a subscription to a key account, and D35 wants nothing typed in. `vibemon_endpoints.billing` then only says what an admin expects |
| P5 | A7.16 "usage" | The answer is 200 with `{"refused": [{"workerId", "reason"}]}`; an entry for an unknown worker or one of another endpoint is refused by itself and does not fail the call. At most 500 entries per call |
| P6 | D35, A7.16 "usage" and "an endpoint behind an API key", A7.17 "cost" | "the amount billed" becomes "the cost computed from the tokens at the provider's API prices, marked `billed`": no answer of a provider names an amount |
| P7 | A7.16 "endpoint" | The two forms of `base_url`: `https://<host>` for Claude Code, `https://<host>/backend-api/codex` for Codex; one vibemon server serves both on one host |
| P8 | A7.16 "the limit's meaning" | The server puts at most three live runs (`runsPerAccount`) on a subscription account before it uses the next and doubles up only when all are full, so `max_sessions` is that number times the subscription accounts; a key account has no such bound |
| P9 | A7.16 "a token that ends with its run" | While the read fails the server keeps its last list and admits by hash and expiry alone; the window for a replay then runs to the token's expiry |
| P10 | A9 "The vibemon server is a single point" | A backup of its volume does not bring a login back (a refresh ends the token a backup holds); setup-tokens and API keys survive a restore |

Not an ask, a contradiction to note: the task text of this plan describes "holo ends a run and
takes its usage in one call". Part A (A4, F10, A7.16) has vibemon dial holo for both, and this
plan follows Part A (V4).

### 22.2 Asks to holo (phase 2 `holo-factory-phase-2.md`, and Part A for H2)

Its asks V1 to V5 (C19) are folded: V1 in 6.2, V2 in 7.1, V3 in P3 above, V4 in 6.1, V5 in 16
(`TestRunTokenSharedVector`, `TestGrantsAtHolosPath`). The gaps review round 1 found after them
(VS2) are closed on this side to match its C5, C7.6 and C8 as they stand: usage goes with the key
of the run's own endpoint (6.3), the ended list is kept per `endpointId` (6.2, 7.2). Two changes
remain on holo's side, both open. H2 is the lead's decision on review round 2's V2-1; the lead
folds it on holo's side. The "Text now" is quoted from `plan/holo-factory` at 2d84bb9:

| # | Where | Text now | Asked text | Why |
|---|-------|----------|------------|-----|
| H1 | C10, the row "Endpoints tab (`Endpoints.vue`)", the parenthesis "`claude` for `claude-code`, `codex` for `codex`: the vibemon plan's 7.1" | "`claude` for `claude-code`, `codex` for `codex`: the vibemon plan's 7.1" | "`claude` for `claude-code`, `codex` for `codex`: the vibemon plan's 7.1; for an `opencode` endpoint the banner prints no entry and says that the vibemon server has no harness for OpenCode before its check C6, and P2-W15, which adds `opencode` to `SupportedHarnesses()`, asks the vibemon plan for its entry" | review round 1 of the vibemon plan, VS2.3: `vibemon_endpoints.harness` allows `opencode`, `serve` refuses any harness but `claude` and `codex`, and the banner had no mapping for it |
| H2 | phase 2 C9.2, the table row of `--base-url`, `--api-key` (root flags), last cell | "the API and the host's key (the one `createHost` answered)" | "the API's URL with its base path `/api/v1`, and the host's key (the one `createHost` answered). The vibemon server's `holo.url` is the other form: holo's base URL without a path (C10)" | review round 2 of the vibemon plan, V2-1: holo's `HOLO_BASE_URL` carries `/api/v1` (`cmd/holo/cli.go` line 35), and an admin who copies that form into `holo.url` gets a 404 on every grants read and usage push |
| H2 | phase 2 C10, the row "Endpoints tab (`Endpoints.vue`)", inside the banner's entry | `"url": "<holo's URL>"` | `"url": "<holo's base URL without a path>"`, and at the end of the parenthesis that holds "the vibemon plan's 7.1" (after H1's text): "; the `url` is the page's origin (`window.location.origin`, for example `https://holo.example.org`), never with `/api/v1`: the vibemon server appends `/api/v1/vibemon-endpoints/{endpointId}/grants` and `/api/v1/vibemon/usage` itself and refuses at start a `url` with a path" | the same; the banner is where the admin copies the value from |
| H2 | Part A A7.16, the row "a token that ends with its run", the sentence "The vibemon server knows each endpoint's id from its configuration, beside the endpoint's key file;" | "The vibemon server knows each endpoint's id from its configuration, beside the endpoint's key file;" | "The vibemon server knows each endpoint's id from its configuration, beside the endpoint's key file and holo's base URL (`holo.url`: scheme and host without a path, for example `https://holo.example.org`; unlike `HOLO_BASE_URL` it carries no `/api/v1`: vibemon appends `/api/v1/vibemon-endpoints/{id}/grants` and `/api/v1/vibemon/usage` itself and refuses at start a `holo.url` that has a path);" | the same; Part A is the contract both plans follow |

| H3 | phase 2 C8 `VibemonUsageEntry`, C4 migration `00196` (`worker_usage`), C7 `UpsertUsage`, the figures; Part A A5 `WORKER_USAGE`, A7.16 "usage", A7.17 "cost" | the entry has no `unpriced` | an optional `unpriced bool` on the entry, stored on `worker_usage`; a ticket with an unpriced entry shows its cost as "upper bound" and stays out of the cost reference class and the cost error ratio, as an unmeasured merge does | an upper bound is no measurement (holo's D35); without the flag holo keeps a 15 to 120 times cost as measured for good |

## 23. Review record

One self-review pass, 01.12.2026, then review rounds 1 and 2 (below). Findings of the self-review, all
folded in:

- A monthly budget stored as a usage gauge would have put a key account into the `auto` slot by
  its month's end, ahead of subscriptions. The budget is a check in `pick`, not a gauge (9.2).
- `rank` as it is would call an OpenAI key account "not logged in" and never offer a key account
  to the server. `Server` and `unsendable` are in `rank` itself, and a key account is skipped
  with its own reason everywhere else (9.2).
- A login captured from a desktop's Claude Code would be refreshed by that Claude Code and die on
  the server. Logins for a server are made in a throwaway directory that is deleted (13.1, 14).
- A stale `.credentials.json` on the server would have made that account "active" and never
  refreshed. The server's monitor reads no active account at all (9.3, the test of section 16).
- A rotation in one step would sign tokens with a secret vibemon does not hold yet; the rotation
  has two steps (13.3, ask P2).
- Usage totals without a billing class cannot describe a run that moved to a key account (ask P4).
- The upstream host depends on the account, so the URL is set per attempt, not in `Rewrite` (8.3);
  review round 1 (VS9) found that this alone keeps the client's `Host`, so each attempt also
  clears `req.Host`.
- `just check` passes on an unformatted file today; CI would not have caught one (package 1).
- A deleted run record must not reopen its token after a restart while holo is down: the ended
  list is persisted on its own (6.2, 7.2).

### Review round 1 (02.12.2026, `reviews/server-mode-round-1.md`): rejected, 1 blocker, 8 majors, 9 minors

Every finding was checked against the code at d589294 and holo's phase 2 before the fix. Run again
on `fsus-dev` on 02.12.2026: the HMAC vector (Go `crypto/hmac`, matches), the `Host` behaviour
(fact 23, both cases), the base image's `PATH` (fact 24), the strings of Claude Code 2.1.334
(fact 25). Read: `rankAccounts` and `accountOrder` (`prefs.go`), `pollOnce` (`monitor.go`),
`lockVault` (`fleet.go`), `refreshCodexAuth` (`codex.go`), `newCodexProxy` and `codexLimit`
(`codexproxy.go`), S5 c, d and e. All 18 hold; 17 are fixed as the reviewer proposed, one part of
VS1 is fixed another way.

| # | Severity | Finding | Fixed where |
|---|----------|---------|-------------|
| VS1 | blocker | old grants route, holo's V1 to V5 not folded | 6.1 (the vector), 6.2 (holo's route, `endpointId`), 7.1 (`holo.endpointId` required and a UUID, the banner's entry), 16 (`TestRunTokenSharedVector`, `TestGrantsAtHolosPath`, `TestGrantsConfigErrorIsTold`), 22 (P3 reworded, 22.2). A 401, 403 or 404 is told from an outage (log, `outcome="refused"`, alert, 6.2 and 13.5), but does not make `/readyz` fail as proposed: with one replica an unready pod leaves the Service, so one endpoint's wrong id, or a 404 of the ingress during a rollout of holo, would stop both harnesses. Admission stays as in an outage |
| VS2 | major | usage key, ended list key, `opencode` unsaid | 6.3 (a batch per `endpointId` with the run's endpoint's key), 6.2 and 7.2 (`ended` keyed by `endpointId`), 7.1 (`opencode` has no entry until C6), ask H1 (22.2) |
| VS3 | major | codex's WebSocket attempt got 404 | 8.1 rows 10 and 11 swapped; `TestServeCodexUpgradeIs426` |
| VS4 | major | C8 could not see which path; compact unmetered | 8.1 (a row 11 refusal is logged with method and path), 13.5 (log rule), 10 (`/responses/compact` metered, and any path C8 adds that carries `usage`), C8, fact 25, `TestMeterCompactIsMetered` |
| VS5 | major | a key could rank before a subscription and keep it idle | 9.2 and `fleet.go` in 11 (unnamed key accounts behind the others in `rank` with `Server`, both kinds), V13, 8.2; `TestPickKeyAccountsLastInAuto` with the reviewer's cases |
| VS6 | major | lock order missed the home lock under `vault.lock` | 11 (lock order item 4; `adoptCodexAuth` releases the home's lock before `lockVault`), 9.3 (near expiry: no wait on a busy `vault.lock`; the poll's hold stated for the whole tick); `TestFreshOAuthDoesNotWaitForANearExpiry` |
| VS7 | major | packages 3 and 4 needed package 7's counters | 18: `metrics.go` in package 3, counters with their call sites, package 7 the gauges and `TestMetricsExposition` |
| VS8 | major | binary off `PATH`, `--config` default wrong in the image | 13.2 (`/usr/local/bin/vibemon`, `VIBEMON_CONFIG`), 7.1 and 11 (`serverConfigPath`), `sandbox_test.go`, 17, fact 24, `TestServeConfigPath` |
| VS9 | major | the client's `Host` went upstream | 8.3 (`req.Host = ""` per attempt), fact 23, `TestServeSendsWithTheRunsAccount` asserts `Host` |
| VS10 | minor | `lockVault` fails open; a refresh could die at shutdown | 9.3 and 11 (`vaultLock`, `errVaultBusy`; shutdown takes `monitor.mu` then `vault.lock`), 20 (the crash window); `TestFreshOAuthRefusesWithoutTheLock`, `TestServeDrainsOnShutdown` |
| VS11 | minor | a new login kept its day's bench | 12, 11 (`captureFrom`, `adoptCodexAuth` lift `login rejected`); `TestCaptureFromStdin`, `TestAdoptCodexAuth` |
| VS12 | minor | header utilisation is a fraction | 9.2 (times 100); `TestStandingFromHeaders` |
| VS13 | minor | price by prefix misprices; unpriced model escapes a budget | 10 (exact, else without `-YYYYMMDD`, else unpriced; a budgeted key that answered an unpriced model is over budget; both replaced in round 2, VS13-N); `TestCost`, `TestPickBudget` |
| VS14 | minor | cache-write taken from `message_start` | 10 (total from the last `message_delta`, the 1 hour part from `message_start`), fact 4; `TestMeterAnthropicStream` |
| VS15 | minor | refused runs kept for 30 days | 6.3 (a refusal counts as acknowledged); `TestRetention` |
| VS16 | minor | a test could reach a real model upstream | 11 and 16 (`anthropicAPI`, `chatgptAPI`, `openaiAPI` read by the default `server.upstream`, pointed at a dead address by `TestMain`); `TestNoTestReachesARealEndpoint` |
| VS17 | minor | codex's `run-busy` read as a usage limit | 8.1 row 13 (`rate_limit_exceeded`), C12 |
| VS18 | minor | an OpenAI key answers `/models` in another shape; a move across organisations | 8.3, C7 (`/models`, `/responses/compact`, a move by hand), 8.2 (a codex run keeps its sort until C7); `TestPickCodexRunKeepsItsSort` |

### Review round 2 (02.12.2026, `reviews/server-mode-round-2.md`): rejected, 0 blockers, 2 majors, 10 minors

A fix check of round 1 (all 18 resolved, two fixes with a new defect) and an open round. Every
finding was checked before the fix. Read on `fsus-dev` on 02.12.2026: `monitor.go` (`loop`,
`pollOnce` iterates the accounts under `monitor.mu` and `vault.lock`), `codexproxy.go` line 202 and
`exec.go` line 409 (the bench reason `login rejected: vibemon codex add <email>`), vibemon's
`CLAUDE.md` (the encrypted reasoning items are unverified for every move between accounts), holo's
`cmd/holo/cli.go` line 35 and `cmd/holo/main.go` line 6 (fact 27), holo's phase 2 at 2d84bb9
(`VibemonUsageEntry` with `model` `required,max=200`, `MaximumMaxRunSeconds = 86400`,
`WorkerKeyGrace = time.Hour`, the banner of C10, the `--base-url` row of C9.2) and Part A A7.16
(grants from release 2a, usage from 2b). Anthropic's dated id form is documented (fact 26). All 12
hold; none is rebutted. VS13-N, V2-1 and V2-7 are fixed as the lead decided, the others as the
reviewer proposed, V2-3's 400 with a split per run instead of dropping the whole call.

| # | Severity | Finding | Fixed where |
|---|----------|---------|-------------|
| VS13-N | major | OpenAI's `-YYYY-MM-DD` ids went unpriced, and an unpriced model shut a budgeted key | 10 (a table per vendor; Anthropic strips `-[0-9]{8}$`, OpenAI `-[0-9]{4}-[0-9]{2}-[0-9]{2}$`; an unpriced model at its vendor's highest prices, flagged `unpriced`; the over-budget rule and `spend[<key>].unpriced` are gone), V14, fact 26, 7.2 (`unpriced` in a usage total), 11 (`priceOf`, `run`), 20, C1, C3, C7; `TestCost` (a table of ids), `TestPickBudget` |
| VS10-N | minor | a poll could start during the drain and be killed in a refresh | 9.3 (`monitor.stop()` before the drain; `loop` checks it per tick, `pollOnce` per account), 11 (`monitor.go`); `TestServeDrainsOnShutdown` |
| V2-1 | major | `holo.url` unsaid; holo's convention puts `/api/v1` in a base URL | 7.1 (`holo.url` is holo's base URL without a path; a path, query, fragment, user info or another scheme refused at start), 6.2, 11 (`holo.go`), fact 27; `TestServeConfigErrors`; ask H2 (22.2) for phase 2 C9.2 and C10 and Part A A7.16 |
| V2-2 | minor | every usage push 404s before holo's release 2b and piles up | 6.3 (a 404 is logged once, counted `refused` and acknowledged; the route is 2b's), 13.5 (the alert during 2a); `TestUsageRetriesUntilAcknowledged` |
| V2-3 | minor | one entry holo cannot validate fails the call for ever | 10 (an empty model or one above 200 characters records nothing), 6.3 (a 400 is logged with holo's code and field; the call's runs go one per call, and a run whose own call answers 400 counts as refused); `TestMeterSkipsWhatItCannotRead`, `TestUsageBadRequestIsolatesTheRun` |
| V2-4 | minor | a run found its endpoint through a key id a rotation removes | 7.2 and 11 (`run.EndpointID` stored at the first request), 6.3 (usage by it; a removed endpoint is dropped with a log line); `TestRunsSurviveARestart` |
| V2-5 | minor | "a day later" cut tokens that live 25 h | 13.3 (the old pair goes once the longest `maxRunSeconds` plus one hour has passed since "Activate", at most 25 h) |
| V2-6 | minor | `keyFile` not trimmed; a newline read as an outage | 7.1 (`keyFile` read as `secretFile`: trimmed, empty or `o+r` refused at start); `TestServeConfigErrors` |
| V2-7 | minor | the one-sort reason was incomplete: a move between two ChatGPT logins is as unverified | 8.2 step 2 (the rule kept, the reason stated in full: it makes no move safe, it adds no new kind of move before C7), C7 (a move by hand from a login to a key and one between two logins, and what follows from each) |
| V2-8 | minor | package 3's admission test needed packages 4 and 6 | 16 and 18 (package 3 asserts rows 1 to 7, 9 to 12 and 14; package 4 rows 8 and 13) |
| V2-9 | minor | a ChatGPT login's bench reason named a browser flow the image cannot run | 8.3 (`login rejected: vibemon codex add --auth-stdin <email>`), 11 (`codex.go`); `TestServeDeadLoginIsBenchedAndTheRunMoves` |
| V2-10 | minor | a decoded path could write lines into the log | 8.1 and 13.5 (`r.URL.EscapedPath()`, at most 200 bytes); `TestServeLogsCarryNoSecret` |

The side note of round 2 (`spend[<key>].unpriced` missing from the `runs.json` example) is void:
the field is gone with VS13-N.

### Check of the round 2 fixes (02.12.2026, `reviews/server-mode-round-2-check.md`)

Ten resolved, two with a new defect, none open; fixed by the lead:

| Finding | Fixed where |
|---------|-------------|
| VS13-N2 (MAJOR): an unpriced model's upper bound reached holo's figures unmarked | 10: `unpriced` goes to holo from its release that accepts it; ask H3 (22.2), taken by holo's lead on the same day; dated rows a price page lists separately are their own rows |
| V2-2N (MINOR): an ingress 404 during a rollout acknowledged ended runs' last totals | 6.3: a usage 404 counts as "before 2b" only while the endpoint's last grants read answered 200; the test case |
