# vibemon

macOS menu bar app that shows Claude Code usage limits and switches between Claude accounts; on
Linux the same binary runs headless (CLI, proxies, monitor, dashboard; no menu bar). `vibemon
serve` is the same accounts as a multi-user server: OIDC users, user-bound API keys, a database and
a Vue dashboard (`web/`).
Go + Wails v3, single binary. The menu bar's panel and settings window are plain HTML/CSS with no
npm and no frontend build step; that rule covers the Wails panel only. The server's dashboard in
`web/` is a Vue 3 + TypeScript app built with bun into `internal/web/dist` (committed, embedded).

## Read this before touching credentials

Six rules, each learned the hard way or close to it. Breaking any of them silently damages the
user's setup.

**1. Never overwrite the Claude Code keychain blob wholesale.**
`service="Claude Code-credentials"` holds `claudeAiOauth` *and* `mcpOAuth` — every MCP server token
the user has authorised. Only ever read-modify-write the `claudeAiOauth` key and pass everything
else through as the raw bytes it arrived as (`swapOAuth` in `accounts.go`). Losing `mcpOAuth`
silently breaks every connector, and the user only finds out the next time one fails.

**2. Every keychain write must be read back and verified.**
`/usr/bin/security` exits 0 even when it stored nothing useful. Its stdin prompt truncates secrets
at 128 bytes without complaint — it once stored a 1562-byte vault as 128 bytes and reported success.
`keychainWrite` writes, reads back, and compares. Do not "simplify" that away.

**3. Never refresh the active account's token.**
Claude Code owns those tokens and keeps them fresh. If Anthropic rotates refresh tokens, refreshing
from here invalidates the running session's token and logs the user out. `usageFor` reads the active
account's token straight from the keychain and only ever refreshes *parked* accounts. `takeOver`
(the auth proxy on a limit, auto-switch) refreshes the account it is about to switch to while that
one is still parked, under `vault.lock`, and never the one it leaves.
In server mode there is no active account: `serve` never reads Claude Code's login, refreshes every
login in its vault and is the only process that may; `freshOAuth` re-reads the vault under
`vault.lock` before it refreshes.

**4. Classify HTTP failures before acting on them.**
`/api/oauth/usage` rate limits per account. A 429 means "ask later"; only 400/401/403 mean the grant
is dead. Treating every 4xx as re-auth once told the user to log in again on a healthy account. Every
failed fetch benches that account (`monitor.penalise`) instead of retrying on the next tick, and a
transient error never clears an existing `NeedsReauth` flag. For the active account a 401 means a
dead login only while the token it went out with is still the keychain's and has not expired:
Claude Code refreshes its token only with its next request, so after a night idle the keychain
holds an expired one. That one is not polled at all, and the poll answers "ask later"
(`usageFor`, `activeLoginDead`). Flagging it once moved every session off the login account.

**5. A `claude setup-token` token is inference-only.**
`/api/oauth/usage` and `/api/oauth/profile` answer 403 `oauth_scope_insufficient` for it, and
`apiKeyHelper` rejects it outright (401). It works only as `CLAUDE_CODE_OAUTH_TOKEN` on a child
process, which is what `exec` does. Never write one into the Claude Code keychain blob (`switchTo`
refuses), and never expect to poll usage with it: usage comes from the captured login of the same
email. `exec` never refreshes tokens either; several runners refreshing one parked refresh token
concurrently would race the rotation, so usage numbers for picking come from the monitor via
`fleet.json`.

**6. Session affinity never writes Claude Code's credentials and never refreshes the active account.**
The auth proxy keeps each session on an account (`sessions.go`), mostly one that is not Claude
Code's login. That account's token comes from the vault and is refreshed through `refreshParked`
under `vault.lock`, only after checking under that lock, from one keychain read, that the account
is still parked (`refreshForSession`): an unreadable keychain, or a login the vault does not hold,
refreshes nothing. A failed refresh is not asked again before the shared backoff (`backoffs`). When
the session's account is the active one, its token is read from the keychain exactly as rule 3 says
(`activeCreds`). Which account is active is re-read through the 5 s cache on every request, and a
read a switch may have torn (the token held by one account while ~/.claude.json names another, or a
token the vault does not hold) is read again before it decides (`activeKey`). The keychain login is switched by a limit only when the refused account is the active one
(`moveOn`, `moveOffLimit`); a limit on any other account benches it and nothing else, because
sessions off the proxy and requests without a session id still run on the login. When the keychain
cannot be read at all, nothing is placed and nothing refreshed: the client's own credentials go out.

**Never move running work for balance.** Thinking blocks of Fable 5.2, Mythos 5.2, Sonnet 5.5 and
Haiku 5.5 are bound to the organization that produced them, and every Claude account is its own
organization: on another account the API drops them without an error and Claude answers without that
reasoning (https://platform.claude.com/docs/en/build-with-claude/preserved-thinking; MaPa got "Claude
can't use thinking from another organization" in a running session on 02.12.2026, right after an
install re-placed it). So a session on the proxy keeps its account for as long as that account can
run, however long it was silent, and auto-switch leaves Claude Code's login only when it cannot go
on, since the sessions off the proxy follow the login. Balancing decides where new work starts.

Related: shell out to `/usr/bin/security` rather than calling `SecItem*` via cgo. Claude Code
created the keychain item through that same binary, so its ACL already trusts it and reads/writes
never prompt. A native call from our own binary is a different app and may raise a prompt.

## Linux: files instead of the keychain

Both secrets go through `secretStore` (`secrets.go`): the keychain on macOS, `fileSecrets` on Linux.
What Claude Code does there was read off its 2.1.312 linux-x64 build, not guessed: the store is
file-only, `<config dir>/.credentials.json` with the config dir `CLAUDE_CONFIG_DIR` or `~/.claude`,
the same JSON as the keychain value (`claudeAiOauth`, `mcpOAuth`, ...), written 0600 through a temp
file and a rename, and dropped from its cache when the file's mtime changes.

- **Rules 1 and 3 hold unchanged**: same blob, same read-modify-write of `claudeAiOauth` only.
- **Rule 2 becomes**: write a temp file in the same directory, sync, rename, read back and compare.
  `.credentials.json` keeps its mode (0600 when new), the vault is always 0600. No single-line rule:
  that was `security -w` printing a multi-line secret as hex, and `switchTo`'s restore must be able
  to put back the exact bytes Claude Code wrote, pretty-printed or not.
- **A symlinked `.credentials.json` is not supported**: the rename replaces the link with a regular
  file.
- **Missing means empty, nothing else does**: only `fs.ErrNotExist` reads as "no vault yet".
- **`CLAUDE_CONFIG_DIR` moves both files** (`.credentials.json` and `.claude.json`), so Linux follows
  it for both; macOS ignores it, where it would also rename the keychain item.
- The vault is `stateDir()/vault.json` (`~/.config/vibemon`, created 0700). Nothing but vault.lock
  guards the files: every read-modify-write of either secret already runs under it (so does the
  Linux `just reset-vault`, through flock(1)), and the rename keeps readers whole. Claude Code's own
  lock (`<config dir>/.storage-write.lock`, proper-lockfile) is not taken, so a token refresh
  landing inside a switch's read-to-write window can still lose one of the two writes, as on macOS.
- A bare `vibemon` is `headless_linux.go`: `monitor.run()` without Wails, notices to the journal.
  Wails needs cgo and GTK on Linux, so `gui.go` and `icon.go` are `//go:build darwin`.
- **Tests never resolve a real path**: `TestMain` (`sandbox_test.go`) points HOME,
  `CLAUDE_CONFIG_DIR`, `XDG_CONFIG_HOME`, `VIBEMON_STATE` and `VIBEMON_CODEX_HOMES` into a temp dir
  and puts files in place of the macOS keychain; a test that writes a path calls `sandbox(t)`. A
  resolver that reads a new variable adds it to `sandboxEnv` and itself to
  `TestEveryPathResolvesInsideTheSandbox`.

## Codex accounts

ChatGPT logins are a second account kind and share none of the Claude machinery.

- **One `CODEX_HOME` per login**, at `~/.vibemon/codex/<email>` (`VIBEMON_CODEX_HOMES` overrides the
  parent). The directory is the whole identity; `vibemon codex add <email>` adopts one that is
  already logged in and only runs `codex login` when there is none. That login runs in a temporary
  home and reaches the account's home through `adoptCodexAuth`, which compares the name first.
- **Only the Codex proxy writes `auth.json`, and only like this** (`refreshCodexAuth`). A pooled
  home codex is not running in is never refreshed otherwise, so the proxy refreshes the homes it
  sends with:
  - only when the access token is expired or within 5 minutes of its JWT `exp`, or after an
    upstream 401 for that account;
  - under an exclusive flock on `.vibemon-refresh.lock` in that home, re-reading `auth.json` inside
    the lock first: when the token changed meanwhile (codex refreshed), that one is used and nothing
    is refreshed;
  - exactly as codex 0.163.0 does it (`login/src/auth/manager.rs`): `POST
    https://auth.openai.com/oauth/token`, JSON `{client_id, grant_type: refresh_token,
    refresh_token}`, client id `app_EMoamEEZ73f0CkXaXp7hrann`;
  - written atomically (temp file in the same directory, 0600, rename) as a read-modify-write that
    keeps every field it does not own exactly as it was and sets only the tokens the endpoint
    returned and `last_refresh`;
  - a 400, 401 or 403 from the refresh is re-auth (rule 4): that account is benched for a day and the
    proxy moves on.

  `serve`'s test prompt (`startWindow` in `spread.go`) sends with a pooled login and refreshes
  nothing: a token about to expire waits for the poll's refresh.

  The usage poll and `exec` still never refresh: the poll runs every tick for every account, and
  codex itself neither locks nor writes atomically, so every refresh is a rotation a running codex
  could race. The email and plan always come from the usage endpoint, never from what the user
  typed. In server mode the poll refreshes a stale token too: no codex runs in a pooled home there.
- **`~/.codex` is MaPa's interactive login and is never moved, symlinked, registered or
  refreshed.** It is not a pooled account: the proxy never sends with it, and `refreshCodexAuth`
  refuses it outright. Only `config.toml` is shared into a newly created home, by symlink, which is
  why the proxy's `openai_base_url` belongs in a profile (`~/.codex/vibemon.config.toml`), never at
  the top of that file.
- Rule 4 applies unchanged: a 401 or 403 from `wham/usage` is re-auth, a 429 is back off.
- `remove` forgets the vault entry and keeps the home; deleting the directory is what logs the
  account out, and the message says so.
- The Codex path never touches `keychain.go`'s Claude Code item, so rules 1 to 3 hold by
  construction. The vault (`vibemon-accounts`) does hold the Codex rows, which carry no secret.

## Layout

The account engine is one package, `internal/core` (every file in the table below sits there;
splitting it would rewrite the credential rules above). `cmd/vibemon/main.go` is the entry.

| File | Holds |
|---|---|
| `secrets.go` | `secretStore`, and `fileSecrets`, the Linux store: atomic, mode-keeping, verified writes |
| `keychain_darwin.go` | `security(1)` wrapper, verified writes: the macOS store |
| `store.go`, `login.go` | `state.Store` with files (the vault through `secrets`, `fleet.json`, `prefs.json`, `runs.json`, each Codex `auth.json`) and the engine's way to the logins: every document, run table and login goes through it, a refresh only through `Refresh`. A Claude login is part of the vault document and is written with it |
| `splitlogins.go` | `splitLogins`, around a store that keeps the logins apart from the vault document: Read puts them into their entries, Write takes them out and refuses one that differs from the stored one |
| `locks.go` | The locks around a document's read-modify-write: a flock in the state directory with files, a mutex with any other store, which needs no writable directory |
| `requests.go` | The requests written down before they are sent: a process that is not active writes their usage into the rows, the next active one counts them as in flight until it has taken the usage in |
| `replica.go` | What a replica of a shared serve is driven through: it passes requests on until it admits, loads the state, works, retires, saves or relinquishes, drains |
| `secrets_linux.go` | Linux paths: `.credentials.json`, `.claude.json` (both after `CLAUDE_CONFIG_DIR`), the vault file |
| `accounts.go` | vault, account kinds, Claude Code state, switch/capture/forget, plan labels |
| `api.go` | `/api/oauth/usage`, `/api/oauth/profile`, token refresh |
| `codex.go` | Codex homes, `auth.json` read and refresh, wham usage, the `codex login` wrapper, child env |
| `monitor.go` | the poll loop (accounts serving proxied sessions every tick, like the active one), auto-switch (leaves the login only when it cannot go on, judged by itself whether the order lists it or not (`runsAlone`), for the first usable in the order, at most once per `autoSwitchCooldown`; a login made by hand holds up to the real limit, `noteLogin` records one vibemon did not make), backoff and the state every view renders |
| `gui.go` | macOS only: systray, panel and settings windows around a monitor |
| `headless_linux.go` | a bare `vibemon` on Linux: proxies, monitor and dashboard in the foreground |
| `prefs.go` | prefs.json: display, auto-switch, the account orders, reserves (and the minimum each runs down to, `ReserveMin`) and per-project policies; `rankAccounts` expands the `auto` slot (by pace, highest first; `stayPut` keeps the account in use first within `switchMargin`, for the Codex proxy's sticky account); an empty order is the slot alone |
| `pace.go` | the one place a limit window is judged: the gating windows, `spentGauge` against the budget (the ceiling, never past what `keep` holds back: the reserve, run down per window from the poll that saw it reach the reserve to its minimum at the reset), a window's pace and an account's `standing` |
| `exec.go` | `vibemon exec`: interactive pass-through or the headless limit-and-resume loop |
| `fleet.go` | `fleet.json` ledger (turns, benches, usage cache, `InReserve`: when each running window reached its account's reserve, noted by `cacheUsage` on every poll, `loginRecord`: who made the login and whether by hand, the one source of a hold for the app and a separate proxy), flock-based locks, account ranking (`rank`, one function for exec, pick, auto-switch and both proxies: `judgeAll` gives every account its verdict and standing, then the order places them; `switchPick` is auto-switch and the auth proxy, `codexPick` the Codex proxy) |
| `internal/replica` | serve as one of several replicas: stands by until active, renews, hands over on SIGTERM or steps down, waits for what would be lost before it exits, says whether it is ready and writes its metrics |
| `cmd/vibemon/shared.go` | shared mode: `VIBEMON_SEAL_KEYS` turns it on; the sealed store, the peer port (`VIBEMON_PEER_LISTEN`, `VIBEMON_POD_IP`) and the replica around the engine and the dashboard |
| `history.go` | `history.jsonl`: one usage sample per account per poll, feeds the dashboard charts |
| `web.go` | the dashboard on `127.0.0.1:6660`: the page, its sections and the stream that keeps an open page current (`webEvents`: rendered fragments over SSE, only what changed, `<time>` text ignored), the sessions view, the routes behind `guard` |
| `webchart.go` | the rundown charts as server-side SVG: ranges and ticks, downsampling, the reserve's budget line, the window's schedule and pace and reset, drawn as of the last poll; the range's series cached (`chartHistory`), the charts too |
| `webpool.go` | the pool chart of `vibemon serve`'s dashboard: per kind and window every account's headroom stacked as a share of the pool (`planWeight`), the range behind the poll and one window ahead with nothing more spent, resets seen and ahead; drawn per viewer (`uses`) from the cached series |
| `sessionwatch.go` | what passes the auth proxy in this process, per session id: in flight (a counter `wrap` decrements in a `defer`, so no request is left in flight) and last status, for the dashboard; idle entries go after an hour, at most `sessionBookCap`, pruned beside the request path at most once a minute |
| `websessions.go` | the sessions as the dashboard shows them: each account's crew (a session's state from its in-flight count and last request: working, awake, idle, resting), the collapsed detail, the Codex proxy's sticky account |
| `mascot.go` | the crew's pixel mascot, one pose per state as ASCII art, turned into SVG symbols the page reuses |
| `proxy.go` | the auth proxy on `127.0.0.1:6661`: a request with a Claude Code session id leaves with its session's account (`sessions.go`), any other with the active account's token (read-only, 5 s cache, dropped on a 401); a usage-limit 429 (`anthropic-ratelimit-unified-status: rejected`) benches the account and, when it is the active login, switches to the first usable one in the order (`moveOffLimit`, one switch per burst, never back to an account the same request was refused on, at most as many passes as accounts) and sends the request again, until an account answers; inside the proxy an account is its token, never its uuid; the replay pieces both proxies share. A switch writes the keychain first and `~/.claude.json` second, and the proxy takes no lock, so a read can tear: `activeCreds` re-reads the identity around the token, which only rules out an old token with a new identity; a new token with the old identity passes, and `moveOffLimit` catches it by deciding under vault.lock, by the refused token, which account was refused. That token decision is load-bearing: do not drop it as redundant with the uuid |
| `sessions.go` | session affinity on the auth proxy: `sessionBook` (session id to account, `sessions.json`, written when an assignment changes and at most every 10 minutes per session otherwise, 30 days without the session forget it, capped at `sessionBookCap`; a session keeps its account for as long as it can run, however long it was silent), `assignSession` (named accounts in list order; among the auto slot's, the fewest sessions seen within `sessionLoadWindow` within `switchMargin` of the first), `parkedCreds` and `refreshForSession` (rule 6, refreshes backed off by `backoffs`), `renewRejected` (a 401 on a parked token gets one refresh, or the same token when none comes of it, and a resend on the same account before the session moves), `activeKey` (a read a switch may have torn is read again), `loginCreds` (the hard reserve: 429 from the proxy), `loginServes` (the login as the place of last resort, recorded like any move), `sessionUnavailableError` (503 instead of an unrecorded change of account when the vault or keychain cannot be read); requests are judged by their model (`requestModel`, `modelFamily`, `poolView.forModel`) |
| `codexproxy.go` | the Codex auth proxy on `127.0.0.1:6662`: codex's model traffic leaves with a pooled ChatGPT account (exec's Codex order, sticky while requests keep coming; only after `codexIdleRepick` with nothing in flight does the next request pick by pace, so a conversation is never moved for balance), a limit benches and sends the request again on the next account, a reserve is never the last resort, WebSockets get 426 |
| `serve.go` | `vibemon serve`: `server.json` (`loadServerConfig`, `serverConfigPath`; `removedFields` refuses the run token endpoints of v0.5), the admission of a request (an API key or a lease token, else 401), the two listeners, `serve.lock`, the drain on SIGTERM, `loadState` (a vault that does not parse refuses the start) |
| `servekeys.go` | the proxy's two credentials, both a user's: `KeyAdmission` (cmd/vibemon wires it to the database), `serveKey` (a key's session is a run; `userInflight`, `keyRuns`), `serveLease` (a lease token is one run whose id is the token's; only `runInflight`; a lapsed lease 503, a revoked or unknown token 401), `runToken` (the run an admitted request carries in its context), `placeable` |
| `runs.go` | the run table under `server.mu` (a leaf lock): `pick` (an account per run, `runsPerAccount`, a codex run keeps its sort), the ranking cache, totals and spend, a lease run's usage not yet in the database (`Pending`), the unmetered answers, `retain` (lets the runs that are over go, once a minute), `runs.json` (a torn one is set aside: `resetRuns`) |
| `spread.go` | `vibemon serve` spreading the weekly windows of its ChatGPT logins across the week: `weeklyIdle` (no window runs: wham reports a whole window from the poll), `planStart` and `planWindows` (a start apart from the other accounts' resets, kept in `fleet.json` as `WindowStart`), `windowHeld` (rank puts a held account of the auto slot behind the others, `pickFor` takes it only when no other is left), `spreadLoop` once a minute, `startWindow` (the test prompt; never refreshes a login) |
| `serveproxy.go` | the server's `RoundTripper`: the credential per account kind, `freshOAuth`, URL and `Host` per attempt, limit and 401 handling, the answer's header strip, standing from headers |
| `meter.go` | the usage parsers (Anthropic and OpenAI, stream and JSON), `priceOf`, `costMicroUSD`, the embedded `prices.json` |
| `metrics.go` | the hand-written Prometheus registry, its counters, and the gauges set at each scrape (`collectGauges`) |
| `limits.go` | limit message classifier and reset-time parser |
| `icon.go` | macOS only: the CRT tray glyph, drawn in code |
| `cli.go` | CLI subcommands and the app entrypoint (`Main`, called by `cmd/vibemon`) |
| `frontend/index.html` | the whole panel: markup, CSS and JS in one file |
| `frontend/settings.html` | the settings window: tokens, default order, per-project account lists |
| `web/index.html` | the dashboard template (`page`, `view` and one template per section and fragment), CSS and the page's script included; `web/htmx.min.js` is vendored |

State lives in four places: Claude Code's keychain item (its own credentials), `vibemon-accounts`
(our vault of stored accounts, including headless tokens), and under
`~/Library/Application Support/vibemon/` (`~/.config/vibemon/` on Linux, where `vault.json` sits
too; `VIBEMON_STATE` overrides it): `prefs.json` (display,
auto-switch, exec policies, reserves, the dashboard's column selection, never secrets), `fleet.json` (turns,
benches, usage cache, written under a flock by every exec and by the monitor), `sessions.json`
(which account each proxied session runs on, written by the auth proxy) and `history.jsonl` (usage
samples, appended by every poll, compacted by size to 14 days). `vibemon serve` adds `runs.json` (the
run table, 0600, written at most once a second and at shutdown) and `serve.lock` beside them, and
reads `server.json` (`--config`, `VIBEMON_CONFIG`, else the state directory).

The dashboard is loopback only and not on port 6666: every browser refuses that port (IRC
blocklist). `VIBEMON_WEB` overrides the address. It is read-only apart from the column and chart
selection (`POST /view`), the range (`POST /range`) and a poll on demand (`POST /refresh`); each
answers 204 and the change reaches every open page over its stream (`GET /events`). POSTs require
htmx's `HX-Request` header and every request a loopback `Host`, which is what keeps a cross-site
page or a DNS-rebound one out. Nothing it renders is a secret: a session id shows as its first 8
characters, never more, and no token is ever in the state it renders.

## Server mode

`vibemon serve` (README "Server mode"; plans `docs/plan/impl/server-mode.md` on branch
`plan/server-mode`, `docs/plan/impl/server-api-oidc.md` and `docs/plan/impl/lease-tokens.md`)
serves the dashboard's users' credentials: API keys (`vmk_`) and the lease tokens (`vmt_`) a client
mints with a key of the scope `lease` per unit of work. It knows nothing of any client beyond a
token's opaque label and never calls one. Its rules on top of the six above:

- **The client's credential never goes upstream.** `Authorization` and `x-api-key` (a `vmk_` key or
  a `vmt_` token) are removed and the account's credential set per attempt; with no account nothing is
  sent. Nothing of a request refused before its token or key checked out is logged.
- **One server per state directory** (`serve.lock`), one replica, `Recreate`: each login has
  exactly one refresher. Shared mode (below) keeps that with several replicas. The server never calls `switchTo`, `takeOver`, `moveOffLimit`,
  `activeCreds` or `ccOAuth`, and never reads or writes Claude Code's credentials.
- **Lock order:** `monitor.mu` (the poll), then `vault.lock` (`vaultLock`, which fails closed:
  without the lock nothing is refreshed), then `fleet.json.lock` (also taken alone, as by a bench on the request path), and a Codex home's
  `.vibemon-refresh.lock` alone or under `vault.lock`, never with `vault.lock` taken after it.
  `server.mu` is a leaf but for `metrics.mu`, itself a leaf, taken under it to count: nothing
  else is taken while it is held, and no file or network call happens under it.
- **Lease usage moves once:** the proxy adds a lease run's usage to `Pending` (kept in `runs.json`);
  `LeaseService.Flush` (every 30 s) takes a batch (`TakeLeaseBatch`: in `runs.json` before it is
  answered, answered again until `AckLeaseBatch`), applies it under its id in `lease_batches` (an id
  seen before adds nothing) and acknowledges it after the commit. A usage read shares a lock with the
  flush, which the flush takes before its connection (a read waits 5 s at most). The read takes the
  database first and what is in flight second, and a lease request checks its token again once it is
  in flight, so `final` never misses it. Once the exit wrote `runs.json` for the last time, nothing
  more is taken.
- **A request of a pool never reaches an account outside it** (README "Named pools"), in the first
  attempt, after a refresh, a limit or a move. A pool refers to an account by the id of its filing
  (`Account.ID`, given by `saveVault`, new after a removal), never by vault key or email, and the
  proxy compares it again wherever it takes something by name (the ranking is cached): under the lock
  before a refresh, after the credential is read and before it is sent, before a bench or a standing is
  written (`mustBeFiled`). Keys, pools and members are read from the database on every request, never
  cached, a pool's accounts and whether the key or lease may still use them in one statement.
  An exhausted pool answers 503, never the provider's 429 or 401, on which a harness drops its key; a
  database that is away is 503 too, only a refused key is 401. A deleted pool leaves its id on its
  lease tokens (no foreign key), so that they are refused and never read as "no pool".
- **The start:** `OpenServe` loads the state (`loadState`: a vault that does not parse refuses the
  start, a torn `runs.json` is set aside). `serve` without an IdP refuses to start: keys and lease
  tokens are the only credentials, and the IdP is how the first admin gets in (local users are made
  by an admin).

### Shared mode (`VIBEMON_SEAL_KEYS`, README "Several replicas")

Several replicas on one PostgreSQL, one of them active. Four rules carry it; keep them.

1. One row (`leadership`) says who is active. Every write of state, and every request before it is sent to a
   provider, is checked against it in the database.
2. A refresh is written down before it is sent, and nobody but its holder may end it.
3. A request is written down before it is sent, so nothing about it depends on the process that sent it staying alive.
4. A process is active once at most, then it exits.

Each kind of change has one place. Code that goes another way breaks a rule above.

- **A write to the database by the API** is fenced at its commit: in shared mode every writing transaction of
  `internal/database` ends with a statement that reads the leadership row for the own epoch `FOR SHARE`, and without the
  row rolls back. At the end, not the start: a share lock held as long as a provider's answer would stop the renewal.
- **A call to a provider** goes through one of the two functions every call passes (the one for `httpClient`, the one
  for the proxy's transport), which ask `store.Active()` right before it goes out. No other way out.
- **A write of the engine's state** goes through `sharedstate.write`, with `StillActive`.
- **A read before a write** returns its error. Only "it is not there" is an empty document or no login.
- **No election without the state:** this process opened and parsed all of it less than a minute ago, and looks again
  after winning, before it admits.

Two versions run next to each other at every rollout: a migration, and a field of a stored document, has to work with
the version before it.

## The server's layers (`vibemon serve`)

Everything new for the multi-user server follows govengers/standards around the engine
(`docs/plan/impl/server-api-oidc.md` holds the decisions D1 to D16):

| Path | Holds |
|---|---|
| `cmd/vibemon/` | `main.go` the entry; `serve.go` the bootstrap of serve in order (config from env, engine, database, repositories, services, authentication, livewire engine, router) |
| `cmd/generate/` | writes the dashboard's TypeScript client and `openapi.yaml` from the registry |
| `internal/model` | domain types and errors: users, keys, scopes, owners, shares, audit, pool views, usage samples |
| `internal/database` | SQLite (default, `$VIBEMON_STATE/vibemon.db`) or PostgreSQL (`DATABASE_URL`), goose migrations per dialect, `?` to `$n` rebinding, livewire's transactor and in-process change feed; on PostgreSQL `Exclusive` (claims) and `Aside` (history reads) run on side pools of their own (two connections each, bounded wait, lock and statement timeouts): nothing that runs while a livewire transaction holds a connection may take a second one of the main pool (the audit in the plan, "Connections beside a transaction") |
| `internal/repository` | one repository per object; queries in `queries/*.sql`, generated by sqlc (`just generate`) against the SQLite schema and run on both dialects |
| `internal/service` | users (provisioned at the OIDC login, or created by an admin as local users who sign in with a username and password through govengers/auth's `password` provider: issuer `local`, the username as subject, the hash in `local_logins`), API keys (the secret as SHA-256, compared in constant time, the row read on every request), the pool (who sees, owns, shares which account; core behind the `Pool` interface), the named pools (`NamedPoolService`: managed by admins in a browser session, asked by keys and leases; `model.NamedPool` is not the pool of all accounts), the audit log, the lease tokens (mint, extend, revoke, usage by label, the proxy's admission, the flush of its usage; core behind the `LeaseMeter` interface) |
| `internal/authentication`, `internal/authorization`, `internal/actor` | govengers/auth wiring (OIDC, sessions, keys, the socket's identity source), the scope checks (`All`, `Any`, `Not`), the acting user |
| `internal/controller`, `internal/server`, `internal/api` | the livewire registry, the gin router, the wire types |
| `internal/web` | the embedded dashboard |
| `internal/core/serveapi.go`, `servekeys.go`, `remote.go` | what core shows the server: the pool as views, account operations through the CLI's own functions, the lease usage it holds (`TakeLeaseUsage`, `ReturnLeaseUsage`, `HeldLeaseUsage`), users' keys and lease tokens on the proxy, `vibemon remote` |

The credential rules above hold unchanged: the server's account operations call the functions the
CLI verbs call (`captureFrom`, `addHeadlessToken`, `addKey`, `adoptCodexAuth`, `forget`). Moving an
account from a Mac to a server is not part of the app (MaPa, 03.12.2026): an operator adds it through
the write API and then removes it on the Mac with `vibemon remove`, and loads its history into
`usage_samples` by SQL (README, "Moving accounts to a server"). Keeping one refresher at every
moment is that procedure's job; the server's `addAccount` refuses an expired Claude login rather
than refresh a grant before it knows whose account it is.

## Dashboard UI (govengers/ui, ICM routing)

The dashboard of `vibemon serve` (`web/`) is built from govengers/ui copies (no Quasar, no
Tailwind). The procedure for every UI task is a workbook under `web/docs/ui/workbooks/`; load
only the workbook and the stage you are in. The contract is `web/DESIGN.md`.

| Task shape | Workbook | Entry stage |
|------------|----------|-------------|
| "copy X", `ui-copy` | `web/docs/ui/workbooks/copy-piece/` | `01-resolve` |
| "new page", `ui-page` | `web/docs/ui/workbooks/build-page/` | `01-recipe` |
| "review the UI", `ui-review` | `web/docs/ui/workbooks/review-ui/` | `01-scope` |
| "change the design direction / preset" | `web/docs/ui/workbooks/design-direction/` | `01-brief` |
| anything else UI | `web/DESIGN.md`, `web/src/ui/INDEX.md`, the piece's code |

Rules: no component outside `web/src/ui/`; scoped CSS with `var(--ui-*)` only (`just web-check`
runs ui-lint); data through the generated client in `web/src/api/` (`just web-generate`, never
edited by hand); dates German through `web/src/dates.ts`; after a change to `web/`,
`just web-build` and commit `internal/web/dist`.

## Conventions

- Comments explain *why*, never restate the code. Deliberate shortcuts are marked `ponytail:` with
  the ceiling they hit and the upgrade path.
- `Usage` is the normalised UI-facing shape; parse `limits[]` from the API in preference to the flat
  `five_hour`/`seven_day` windows, because it carries severity and per-model scoping.
- Anything touching `~/.claude.json` re-reads immediately before writing (live sessions rewrite it
  constantly) and replaces it atomically via a temp file + rename.
- The panel talks to Go over Wails events only (`panel:*` and `settings:*` in, `state` out). No bindings.
- `exec` classifies a child's outcome from its output alone (`classify` in `limits.go`); it never
  carries a verdict from one attempt into the next. A stale signal once benched five healthy accounts.

## Commands

```sh
just check      # test + gofmt + vet
just run        # build and launch the menu bar app
just icon       # render the tray glyph and open it — the only way to judge icon.go
just web-preview # render the dashboard with seeded data and open it in the browser
just web-e2e    # drive the live dashboard in a headless browser against the seeded fixture
just install    # build to ~/.local/bin
just autostart  # LaunchAgent for login start; on Linux a systemd --user unit (Restart=always)
just generate   # sqlc: the repository's queries
just web-generate # the dashboard's TypeScript client and openapi.yaml from the API
just web-build  # the dashboard into internal/web/dist (commit it)
just web-check  # vue-tsc, ui-lint, the dashboard's unit tests
just dashboard-e2e # drive the server's dashboard in a headless browser (fake pool, in-test IdP)
just generate-check # fails when sqlc's output is not what the queries make
just image      # the server's image from docker/vibemon.Dockerfile (Apple container on a Mac, else docker)
just rules-test # deploy/prometheus's alert rules against their promtool tests, in a container
test/kind/run.sh # deploy/kubernetes-ha on a kind cluster of its own: import, delete, drain, power off, rollouts (Linux, Docker, about 8 min)
```

`install`, `autostart`, `no-autostart` and `reset-vault` have a `[linux]` twin; `icon` and
`web-preview` are `[macos]` only. Check a Linux change from the Mac with
`GOOS=linux CGO_ENABLED=0 go vet ./...` and run the tests in a container (`secrets_linux_test.go`
only runs there):

```sh
docker run --rm -v "$PWD":/src -w /src golang:1.26 go test -race ./...
```

## Testing

Tests are assert-based `testing`, no frameworks. The ones that matter guard the destructive paths:
`TestSwapOAuthPreservesEverythingElse` (MCP tokens survive a switch),
`TestFileSecretsSwitchKeepsMCPOAuth` (the same through the whole Linux file path, on any OS),
`TestPatchClaudeJSONTouchesOnlyIdentity` (the 500KB config keeps its 178 project entries),
`TestRefreshCodexAuthWritesLikeCodex` (a refresh keeps every `auth.json` field it does not own) and
`TestRefreshCodexAuthUsesWhatChangedUnderTheLock` (no second rotation of a refresh token).
Keep those green. `exec_test.go` drives the headless loop against a fake `claude` script; it asserts
the resume-under-next-account path and that `ANTHROPIC_API_KEY` never reaches a child.

The dashboard is judged against `webShowcase` in `web_test.go` (two weeks of history, a reserve,
sessions, one in flight): `just web-preview` renders it to a file, `just web-e2e` serves it from
the test binary on a random loopback port with sandboxed state (`TestWebE2EServer`) and drives it
with an installed Playwright through bun (`hack/web-e2e.ts`; no package.json, nothing JS in the
repo). Neither ever starts the app, binds 6660 to 6662 or reads real state: a running vibemon
holds those.

Unverified in the real world, treat as such until confirmed: a real `vibemon codex add` (both of
MaPa's homes were adopted from a manual `codex login`, and the browser flow inside `codexLogin` has
never run); a real limit under `exec --kind codex` (the classifier's Codex patterns come from one
recorded runner line); the time zone of codex's `try again at <clock time>`, which is read as local;
what a Codex account idle for more than five days does on the next poll (the access token is a
5-day JWT that only codex refreshes, so the poll may answer 401 and raise `NeedsReauth` although a
plain `codex exec` in that home would have refreshed it, and `codex add <email>` would then run a
browser login that was not needed); a live account switch followed by
`/mcp` reconnecting; a parked account surviving past its ~12h token expiry; `exec` against a real
limit (the classifier's patterns come from the Paloma One runner logs, the fake script in the tests
replays them); interactive `vibemon exec` behaviour of features that need a full-scope login;
the auth proxy against the real API (a Claude Code session on `ANTHROPIC_BASE_URL`, SSE through it,
a switch reaching that session, and whether the session's own refresh of its startup account writes
that account back over a switch: read from the code, not observed, it should not, because in the
2.1.312 bundle the refresh save, the function that logs `OAuth refresh CAS save failed` and takes
`postedRefreshToken`, writes only while the stored `claudeAiOauth.refreshToken` is empty or still
the one it posted, and otherwise keeps what is stored);
how Claude Code shows the proxy's own 429 for a hard reserve (Anthropic's error shape with the
`anthropic-ratelimit-unified-*` headers of a usage refusal, status rejected, reset and claim, read
off the same bundle as `claudeLimit`; whether it shows the body's message or only its own "limit ·
resets" line is not known); the auth proxy's limit handling against a real limit: the classifier reads the headers the way the
2.1.316 bundle does (`shouldRetry`, the unified-header parser) and matches one real 429 as a session
recorded it on 31.10.2026 (status rejected, reset, claim seven_day), but the switch and the resend
onto the next account have only run against local stand-ins, and so has a per-model or 5h refusal
(assumed to carry status rejected too); the `auto` slot's tie handling, which assumes the API's
jitter in a reset time stays sub-second (seen so, not documented); pace balancing against real usage
(the 1.25 margin and the 10 minute Codex idle gap are judgement, not measured;
a reserve was only ever exercised against cached numbers); session affinity against the real API:
the session header was seen on Claude Code 2.1.334 requests against a capture server, but a
session on a parked account's vault token, its refresh through the proxy, the spread of parallel
sessions and a limit on a non-active account have only run against local stand-ins;
and the Codex proxy against the real API. Its routing was checked
with codex 0.163.0 against local stand-ins only (`openai_base_url` sends `/models` and `/responses`
to the proxy, `chatgpt_base_url` traffic stays on the own login, a 426 moves codex to HTTP for the
session); unverified are a real 429 body and the retry on the next account, a refresh at
auth.openai.com, and whether upstream accepts a conversation's encrypted reasoning items under an
account other than the one that produced them, which every switch mid-session asks of it (a limit
does that; balance does not, unless a tool call keeps a conversation silent past the idle gap).
Linux has only run in a `golang` container (tests, and an offline smoke of the CLI round trip and a
headless start): unverified are a real `claude auth login` plus `capture` on a Linux box, the systemd
unit under linger, and when a session off the proxy notices a switched `.credentials.json` (the
bundle drops its cached token on an mtime change, but when a running session checks is not known,
so the restart advice stands). The spread of the ChatGPT windows (`spread.go`) has run against local stand-ins only, but for the
test prompt's shape, which chatgpt.com answered on 10.12.2026 (200, 18 tokens in): that the prompt
starts an idle account's window is read from real requests doing so, and the README's C19 settles
it. `vibemon serve` has run against local stand-ins and in its image (both platforms, read-only, every capability dropped) only; its checks C1 to C15
are open, each with what settles it, in the README's "What has been checked, what is open", and a
line leaves that table when its check holds.
