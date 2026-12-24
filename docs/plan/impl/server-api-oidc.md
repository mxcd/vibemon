# Plan: vibemon serve as a multi-user server (OIDC, API keys, database, Vue dashboard)

Card `aso/vibemon/server-api-oidc`, branch `feat/server-api-oidc` off main 66061db, written
02.12.2026 by the implementer (no planner phase, MaPa's order). The phases below are the order of
work; each ends green (`just check`) and in its own commit. A deviation found while building is
edited into this file in the commit that makes it.

## Goal

`vibemon serve` (today: run tokens from holo, accounts per run, its own refresh, usage per run, a
loopback htmx dashboard) becomes a server several people use remotely:

1. Users are a first-class entity; they sign in to a web dashboard with OIDC.
2. Each user issues API keys bound to the user, with scopes `read`, `write` and `inference`.
3. With an `inference` key a client (Claude Code, codex) sends its requests through serve's proxy,
   on the accounts its user may use, with serve's ranking and rotation.
4. Owners share accounts with other users; admins configure the pool (order, reserves).
5. Persistence is pluggable: SQLite by default, PostgreSQL through `DATABASE_URL`.
6. The dashboard is a Vue 3 + TypeScript app after govengers/ui, built with bun and embedded.

The macOS menu bar app, its plain-HTML panel and settings window, a bare `vibemon` on Linux,
`vibemon proxy`, `exec` and every CLI verb keep their behaviour. The credential rules of
`CLAUDE.md` are not touched: the new code calls the functions the CLI calls.

## What exists, and one wrong premise

- The order said "SQLite stays the default (current local history)". There is no SQLite in
  vibemon: the history is `history.jsonl`, the rest JSON files and the keychain or vault file.
  SQLite is new here; the desktop app keeps its files. serve's history moved into the database
  with the scope additions (D13).
- The server-mode plan (`plan/server-mode` branch, section 2) ruled out an HTTP admin API, a
  dashboard login and a database. This plan reverses those three by MaPa's order of 02.12.2026.

## Decisions

| # | Decision | Why |
|---|----------|-----|
| D1 | Layout: `cmd/vibemon` (entry, explicit bootstrap of serve), `internal/core` (the existing flat package moved as it is: vault, keychain, accounts, usage API, codex, monitor, prefs, fleet, exec, the desktop proxies, serve's run proxy, holo, meter, the htmx dashboard, the Wails menu bar), and new packages after govengers/standards for everything new: `model`, `database`, `repository`, `service`, `controller`, `authentication`, `authorization`, `actor`, `server`, `web`. | The credential rules hold across `core`'s files; splitting it would rewrite them, which the order forbids. The new layers follow ARC-001: services declare narrow interfaces that `core` adapters implement, `main` wires them (ARC-002, ARC-006). ponytail: `core` stays one package of ~23k lines; upgrade path: peel off `pace`, `limits`, `meter`, `runtoken` (pure functions, no credential path) into own packages once something else needs them. |
| D2 | SQLite (modernc.org/sqlite, pure Go: Linux builds stay `CGO_ENABLED=0`) at `$VIBEMON_STATE/vibemon.db` by default; PostgreSQL when `DATABASE_URL` is set. Both through `database/sql` (pgx's stdlib for PostgreSQL). | MaPa's order. Deviates from DAT-015 (PostgreSQL only) and from pgx-native sqlc; `database/sql` gives both dialects one generated method set. |
| D3 | One sqlc package generated with the `sqlite` engine from portable SQL; on PostgreSQL a `database.DBTX` wrapper rebinds `?` and `?NNN` to `$n`. Goose migrations per dialect (`internal/database/migrations/{sqlite,postgres}`), embedded, forward only. Repository tests run on both: SQLite in a temp file, PostgreSQL through govengers/postgrestest. | Two generated packages cannot share one interface (their row and parameter types are package-local), so per-dialect generation would double every repository. The portable subset is the tax (no `ILIKE`, no casts, no `now()`: times come from Go). IDs are generated in Go (UUIDv7 or random), not by the database (deviates from DAT-007's id default; SQLite has no uuid function). |
| D4 | livewire on `database/sql`: `internal/database` implements `livewire.Transactor` (one `database/sql` transaction per unit of work, handle in the context) and `livewire.ChangeFeed` in process: repositories mark the tables a write touched on the transaction, commit publishes them; the monitor publishes the virtual table `pool` after every state change. `AuditStore` on the audit repository. No filter, presence or idempotency store, no `Resource` declarations (their `ListPage` is PostgreSQL only): objects, lists and mutations only. | livewire's core is driver-agnostic (D3 there), its postgresadapter is pgx and PostgreSQL only. serve is one process per state directory (`serve.lock`), so an in-process feed sees every write; a second replica is out of scope as before. |
| D5 | Auth through govengers/auth: `oidc` provider + `session.Store` + `session.Guard`; session backend `session/postgresbackend` on PostgreSQL (govengers/auth at a pseudo-version of its main, v1.4.1-0.20261202150744-112ad7e427ca, until a release tags it; review round 1, finding 27), `session.MemoryBackend` on SQLite (a restart asks for a new login). Users are provisioned in `OnLogin` by (issuer, subject); `VIBEMON_ADMIN_EMAILS` names the admins (verified email only); everyone else who passes the IdP is a user with no accounts. | The library is the standard. No first-user-is-admin: on a public URL the first stranger would win it. |
| D6 | API keys: `vmk_<32 hex id>.<43 char secret>`, own table on both dialects, the secret kept as its SHA-256 and compared in constant time, the key row read on every request (revocation, expiry, scope changes and a deactivated user act at once). `apikey.Authenticator` with a `Resolver` in front of the Guard. Changed in review round 1 (the coordinator's decision): first built with argon2id and a verification cache as ordered, which let unknown keys queue the 64 MiB verifications (review finding 6). | A 256-bit random secret needs no slow hash (govengers/auth's own `apikey/postgresstore` uses SHA-256 for that reason). |
| D7 | Scopes map to permissions: `read` = `vibemon:read`, `write` = `vibemon:write`, `inference` = `inference:write`. A browser session holds all three. Checks are `authorization.Check` compositions (`All`, `Any`, `Not`) in `internal/authorization`; key management is `Not(isAPIKey)`; admin settings are `All(isAdmin, canWrite)`. | One vocabulary for REST, the socket and the proxy. Keys cannot manage keys (and so cannot mint wider ones). |
| D8 | Ownership and sharing: an account added through the dashboard is owned by its user; an account in the vault without an owner row (added through the CLI) belongs to the admins. A user may use (and see) owned accounts, accounts shared with them, and, as an admin, every account. Only the owner (or an admin) shares or removes an account; a credential is written only into the writer's own account or, by an admin, into the admins' ownerless ones, never into another user's account, admins included (review round 2, B). Every owner and share row of a key the vault does not hold is dropped before the key is claimed (review rounds 2 and 3). The `addAccount` mutation claims a new key under vault.lock through `Database.Exclusive`: on PostgreSQL on a connection of its own whose claim commits before vault.lock is released, on SQLite in the one write transaction. On PostgreSQL that connection comes from a pool of Exclusive's own (two connections, `lock_timeout` 5 s, `statement_timeout` 30 s), never from the pool the mutation holds one of, and the wait for it ends after 10 s with "the server is busy: try again in a moment" (400: livewire's closed set has no 503 for a handler), so a burst of adds never wedges the pool; readiness pings the main pool within 3 s (review round 4, finding 1). On SQLite, where the claim is the mutation's own transaction's, an add whose transaction does not commit puts back what it replaced in the vault before the transaction ends (`OnRollback` with the `Undo` of the `model.Filing` core answers): a key it created goes, a key it merged away (the token-only entry a login absorbed) comes back, an account it existed for gets back only the field the add set (a setup-token, an API key and its budget), a ChatGPT login's `auth.json` is put back too, and nothing is put back while the vault no longer holds what the add brought (a login refreshed since stays); the rollback work unwinds the last registered first, so two adds of one key in a batch leave the vault as the first found it (review round 6). The server's path refuses a Claude login that expires within 5 minutes instead of refreshing it, so an add never spends a grant a rollback could not give back (review rounds 4 and 5, finding 2). A user is told why a write is refused ("not yours: ask an admin") without whose it is; an admin is told the owner. Pool settings (order, reserves) are admin only: they rank everybody's runs (enforced since review round 1). A user who is no admin sees the other users' names only. | The vault stays the one store of credentials (rule 1 to 6 untouched); the database holds who may use which vault key. |
| D9 | Inference: serve's public listener admits `vmk_` keys with `inference` scope next to run tokens. A key's run is `key:<key id>:<session>` (Claude Code's `x-claude-code-session-id`, else `default`), so each session keeps its account like a holo run; `pick` only offers the key user's accounts. Usage is metered per run as for holo runs and never reported to holo. Bounds (review round 7): one user's keys have at most `userInflight` requests in flight together (server.json, default 16, 429 `user-busy`), beside the server's `maxInflight` (64) and a session's `runInflight` (16); a key keeps at most 32 sessions (429 `key-runs`); every proxied request's body arrives within `bodySeconds` (default 60) of its headers or the request ends with 408, and a user without a usable account is answered before the body is read. | Reuses the admission, ranking, rotation and refresh of `serveproxy.go` unchanged. One user's slow bodies once held all 64 slots of the server. |
| D10 | One public listener: `/v1/`, `/backend-api/`, `/api/hello` go to the existing admission; `/api/v1`, `/auth`, `/assets` and the app go to the new router (gin). The loopback htmx dashboard (`VIBEMON_WEB`) stays as it is in serve and on the desktop. | V2 of the server-mode plan (one host, one port) holds; the desktop dashboard is not touched. |
| D11 | The dashboard: Vue 3 + TS + vue-router + vue-i18n + date-fns (govengers/ui D3), pieces copied from govengers/ui @ 9fe8ba1, quick mode, preset `neutral`, livewire's generated TypeScript client (`cmd/generate`). Built by `just web-build` with bun into `internal/web/dist`, embedded. The "no npm, no frontend build step" rule of `CLAUDE.md` now covers the Wails panel only. | The order. Charts reuse `webchart.go`'s server-side SVG (an object read answers them), so the rundown is not drawn twice. |
| D12 | New server config through govengers/config v2 (env, validated at start, no `.env` read: a CLI runs in any directory), wide events through govengers/wide-event-logger, metrics through client_golang on the ops listener next to serve's hand-written ones (both rendered on `/metrics`). `server.json` stays for the run-token endpoints and is optional with an IdP. | The standards for new code; converting the existing metrics and `server.json` is outside this order. |
| D13 | serve keeps its usage history in the database (`usage_samples`, 28 days), through a `HistoryStore` core consults; a `history.jsonl` in the state directory is moved in once at the start. The desktop keeps the file. | Scope addition 3. serve wrote its polls to `history.jsonl` until it had a database, so the import at the start keeps an upgraded server's charts; a Mac's history is loaded by SQL (D14). The charts read it beside the transaction of the read that asks for them (`Database.Aside`, review round 5). |
| D14 | Moving a Mac's accounts to a server is not part of the app (MaPa, 03.12.2026). An operator adds each account through the write API (`addAccount` with method `login`, `token` or `key`; `setReserve`, `setOrder` with an admin's key), checks that the server polls it, then removes it on the Mac with `vibemon remove`; the Mac's `history.jsonl` is loaded once into `usage_samples` by SQL. The README's "Moving accounts to a server" names the payloads, the order and the history mapping. The handover built in phase 9 and hardened in review rounds 1 to 3 is removed: `vibemon handover`, `POST /api/v1/handover` and `/handover/status`, the bundle with its transfer id and receipt, the transfer id on vault entries, and `exec`'s per-account turn lock with the re-read of the account under it, which only the handover took. What those rounds added to the write API stays: the admission under vault.lock (`writableBy`, `claimFresh` through `Database.Exclusive`), a removed ChatGPT login's `auth.json` deleted under its refresh lock, the server's removal failing closed without vault.lock. `vibemon remote` keeps the handover's https-only, no-redirect client. | A one-time move of a handful of accounts does not carry a protocol of its own with a lock in `exec`; the write API already decides ownership under vault.lock, and the operator holds the one-refresher rule by the order of the steps. |
| D15 | The Mac as a client: Claude Code and codex point at the server with an inference key (`vibemon remote env`), `vibemon remote status` reads the overview with a read key. The menu bar panel does not follow a server. | Works with phase 6 as built; the panel's remote mode is a change to the desktop app the order keeps unchanged. |
| D16 | The image: `docker/vibemon.Dockerfile` (bun, then Go cross-compiled with `CGO_ENABLED=0`, distroless nonroot 65532, `/data` volume, base images pinned by digest), `deploy/kubernetes/` as the example deployment (`deploy/vibemon.yaml` was folded into it at the release merge, below). Release on a tag `v*`: tests, the image to `ghcr.io/mxcd/vibemon` (version, tag, `sha-<short>`, `latest` for a release that is no pre-release, amd64 and arm64), linux and darwin binaries, the GitHub release. `release.yml` is the only workflow that pushes the image. | Scope additions 1 and 2. |

## Connections beside a transaction (review round 5)

On PostgreSQL every livewire read and mutation holds one connection of the main pool for its
transaction. Anything it needs a second connection for comes from a side pool (`Database.Exclusive`
for the claims of `addAccount`, `Database.Aside` for the history reads of the charts: two
connections each, a bounded wait answering busy, `lock_timeout` 5 s, `statement_timeout` 30 s,
Aside's read only), never from the main pool, or as many of them at once as the pool has
connections wait for ever (rounds 4 and 5 found two such paths). What the audit of round 5 checked,
each a path that holds a transaction's connection or a process-wide lock and what it waits for:

| Path | Waits for | Verdict |
|---|---|---|
| reads `me`, `overview`, `users`, `apiKeys`, `auditLog` | statements on the read's transaction; the overview's pool state is memory and prefs files | one connection |
| read `rundown` (REST and live subscriptions), the loopback dashboard's page and stream | the history under the charts' process-wide lock (`cachedCharts`) | fixed: `databaseHistory.Since` runs on `Aside` with the request's context; a failed read is not cached (`TestRundownReadsLeaveThePoolUsable`, `TestAsideNeverWaitsForAReadsConnection`) |
| mutation `addAccount` | the claim under vault.lock | fixed in round 4: `Exclusive` (`TestABurstOfAddsLeavesThePoolUsable`) |
| mutations `removeAccount`, `share`, `unshare`, `setReserve`, `setOrder`, `refreshUsage`, `createApiKey`, `revokeApiKey` | statements on the mutation's transaction; prefs files; `removeAccount` forgets the credential in the vault right before the commit (`BeforeCommit`): it waits for vault.lock with its rows locked, and an add of the same key that holds vault.lock waits for those rows 5 s at most and answers busy | one connection |
| mutations `setUserRole`, `setUserActive` | `InTransaction` joins the mutation's transaction; `LockAdmins` waits for a row lock another transaction holds, never for a connection | one connection |
| the audit entry | in the mutation's transaction; a failed call's entry after the rollback | one connection |
| rollback work (`OnRollback`) | vault.lock, before the rollback; vault.lock's holders (the poll, a claim) never wait for a main pool connection | no cycle |
| REST authentication (API key, session, `Member`), the socket's identification and re-validation | statements before any transaction begins | no connection held |
| the proxy's key admission (`Resolve`, `Usable`) | statements on the request's context, outside `server.mu` | no connection held |
| the history writer, the hourly sweep, the session sweep, `followAccessChanges`, `pumpPoolChanges` | goroutines that hold nothing while they wait | no cycle |
| core's locks: vault.lock, the monitor, `server.mu`, change hooks, the sessions book, fleet.json | no database call under them (the poll's history only queues) | no cycle |
| readiness | the main pool's ping within 3 s | reflects a wedged pool |
| SQLite | a read holds no connection of its transaction (no BEGIN); a write holds the write lock and its connection, and every statement of it runs on that transaction (`Exclusive` joins it); other writers wait for the lock within the busy timeout | no cycle |

The history import at the start (`UseHistory`, `Store`) runs on `context.Background()` before
anything is served.

## Configuration (new, all optional unless OIDC is wanted)

| Variable | Default | Meaning |
|---|---|---|
| `DATABASE_URL` | empty: SQLite at `$VIBEMON_STATE/vibemon.db` | PostgreSQL connection URL |
| `VIBEMON_PUBLIC_URL` | `http://127.0.0.1:6661` | the dashboard's origin (OIDC redirect, cookies, allowed origin) |
| `VIBEMON_OIDC_ISSUER`, `VIBEMON_OIDC_CLIENT_ID`, `VIBEMON_OIDC_CLIENT_SECRET` | empty: no dashboard login, API keys cannot be issued | the IdP |
| `VIBEMON_SESSION_KEY` | required with OIDC | 32 bytes base64 (`openssl rand -base64 32`) |
| `VIBEMON_ADMIN_EMAILS` | empty | admins by verified email |
| `VIBEMON_INSECURE_COOKIE` | false | plain http off loopback, development only |

## Phases

1. **Plan** (this file).
2. **Layout**: the root package moves to `internal/core` (package `core`), `cmd/vibemon/main.go`
   is the entry; justfile, CI, `CLAUDE.md` layout table follow. No behaviour change; every test
   green.
3. **Persistence**: `internal/database` (open, dialects, migrations, rebinding, transactor, change
   feed), `internal/repository` (users, API keys, account owners and shares, audit) with sqlc,
   `internal/model`. Tests on SQLite and embedded PostgreSQL.
4. **Users, keys, authorization**: services for users, keys (SHA-256), sharing;
   `internal/authorization` checks; `internal/authentication` (OIDC, sessions, keys,
   IdentitySource). Tests with an in-test OIDC issuer.
5. **API**: the livewire registry (`internal/controller`), the router (`internal/server`), the
   core adapters (pool state, charts, runs, account add and remove, order, reserves), the serve
   bootstrap in `cmd/vibemon` (config, wide events, metrics, database, services, engine, router).
   An authorization test per route.
6. **Inference with keys**: admission of `vmk_` keys in serve, runs per key and session, `pick`
   limited to the user's accounts. Tests against the stand-in upstream of `serveproxy_test.go`.
7. **Dashboard**: govengers/ui start-project in `web/`, pages Overview, Accounts, Sharing, API
   keys, Users, Audit; the generated client; embedded build; Playwright e2e against a test server
   with the in-test OIDC issuer.
8. **Docs**: README, CLAUDE.md, this plan's status.

## Release merge with main (03.12.2026, branch `release/v0.5.0`)

main got packages 8 (the image of the run tokens alone, its publish on a tag, `deploy/`, the alert
rules, and the serve fix a954ecb) and 9 (server mode docs) while this branch ran. The merge keeps:

- **The serve fix in the new layout.** `loadState` (a vault that does not parse refuses the start, a
  torn `runs.json` is set aside: `resetRuns`, `vibemon_state_reset_total`) is what `OpenServe`
  loads; `Serve.Run` reads every endpoint's ended runs once (`firstGrants`, 10 s) before the public
  listener admits. `cmdServe` stays removed. `TestOpenServeStartsFromItsState` and
  `TestServeRunReadsGrantsBeforeAdmitting` hold the path `cmd/vibemon` takes.
- **One image, one publish path.** `docker/vibemon.Dockerfile` and `release.yml`; main's root
  `Dockerfile` and ci.yml's `publish` job (the same `ghcr.io/mxcd/vibemon` tags on the same tag push)
  are removed. From them: the base images and the release's actions pinned by digest and commit,
  `latest` only for a release, ci.yml's `image` job (both platforms, never pushed) now on
  `docker/vibemon.Dockerfile`. The image sets `VIBEMON_CONFIG=/config/server.json` (optional with an
  IdP) and keeps `VIBEMON_WEB=off`.
- **One example deployment.** `deploy/kubernetes/` (kustomize, network policy, the claim ArgoCD
  never prunes, `deploy/argocd-application.yaml`) with the branch's environment as a Secret
  `vibemon-env`; `deploy/vibemon.yaml` is gone. `deploy/server.example.json` stays: `server.json`
  still holds holo's endpoints.
- **The docs.** README "Server mode" is one section for both clients (holo's run tokens and the
  dashboard's users); CLAUDE.md keeps main's server rules beside the branch's layers.

## Out of scope (named so nobody assumes them)

- A Claude or ChatGPT login flow inside vibemon: accounts come in as a pasted
  `.credentials.json`, `claude setup-token` token, API key or codex `auth.json` (as
  `capture --stdin`, `add-token`, `add-key`, `codex add --auth-stdin` do on the CLI).
- A second serve replica, a shared session store across replicas on SQLite.
- Moving `history.jsonl`, `runs.json`, `fleet.json` or `prefs.json` into the database.
- The desktop dashboard's move to the Vue app.

## Scope additions (02.12.2026, during the run)

MaPa added through the coordinator: the k3d deployment (image, env-only config, probes,
non-root), the release workflow, the handover of a Mac's accounts and history to the server, and
the Mac as a client of the server. They are D13 to D16 and phases 8 to 10. The handover was removed
again on 03.12.2026 (D14): accounts move through the write API, the history by SQL.

## Status (02.12.2026, end of the run)

| Phase | State |
|---|---|
| 1 plan | done |
| 2 layout (`internal/core`, `cmd/vibemon`) | done |
| 3 persistence (SQLite, PostgreSQL, sqlc, goose, both dialects in the tests) | done |
| 4 users, keys, checks, OIDC | done |
| 5 API (livewire registry, router, serve bootstrap) | done |
| 6 inference with keys on serve's proxy | done |
| 7 dashboard (Vue, govengers/ui, embedded, browser test) | done |
| 8 image, env config, CI and release workflows | done; the workflows have not run on GitHub yet |
| 9 history in the database | done; the handover built here was removed on 03.12.2026 (D14) |
| 10 the Mac as a client | `vibemon remote` and the client setup; the menu bar panel's remote mode is open |
| docs | README, CLAUDE.md, this plan |

Open, by design or for later:

- The menu bar panel and the local auth proxy do not follow a remote server (D15).
- Sessions live in memory on SQLite (a restart asks for a new login); on PostgreSQL they are in the
  database through govengers/auth's untagged main (pseudo-version), to move to a tag once released.
- No idempotency, filter or presence store for livewire; the clients' Idempotency-Key is not
  checked, so a retried mutation runs again.
- A newly added account shows up once the poll it triggers has published (a second or two); until
  then sharing or removing it answers 404.
- Not run against the real world: a real Keycloak login, a real move of MaPa's accounts through the API, the
  image on the k3d cluster, the release workflow, the CI `web` job (bun and the Playwright browser
  download on a runner).
