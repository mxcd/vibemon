# vibemon

A macOS menu bar monitor for Claude Code usage limits — and a switcher for juggling several Claude
accounts.

Claude Code enforces a 5-hour session limit and a 7-day weekly limit, but the only way to see where
you stand is to type `/usage` inside a running session. vibemon puts those numbers in the menu bar,
watches every account you own — not just the one you are signed into — and swaps the active account
in a click.

On Linux it runs headless: the same CLI, proxies, usage monitor and dashboard, without the menu bar
(see [Linux](#linux-headless)), and `vibemon serve` runs it as a hosted service for an agent factory
whose sessions hold no login (see [Server mode](#server-mode-vibemon-serve)).

<p align="center">
  <img src="docs/panel.png" alt="The vibemon panel: session, weekly and per-model gauges over a list of accounts" width="360">
</p>

## What it does

- **Live gauges** for the 5-hour session window, the 7-day weekly window, and the per-model weekly
  limit when one is in play, each with its reset countdown.
- **Every account at once.** Parked accounts keep reporting usage in the background, so you know
  which one has room before you switch to it.
- **Every session on its own account.** Each Claude Code session on the
  [auth proxy](#switching-running-sessions-the-auth-proxy) stays on one account for as long as it
  can, so it keeps its prompt cache, and parallel sessions spread over the accounts.
- **One-click switching** of Claude Code's own login, which sessions off the proxy pick up on their
  next start.
- **Your own codex on pooled ChatGPT accounts** through the [Codex proxy](#your-own-codex-on-the-pooled-accounts-the-codex-proxy),
  moving to the next account when a limit hits, mid-session.
- **Limits handled in flight.** When an account hits a usage limit on the auth proxy, vibemon benches
  it and moves the session to another account, and the refused request goes out again on that one
  before the session sees it.
- **Usage balancing.** The `auto` slot draws on every account at the pace that brings each one to
  its limit just before the window that binds it resets, keeps a [reserve](#account-order-the-auto-slot-and-reserves) back on
  the accounts the phone or coworkers use, and auto-switch (optional) moves Claude Code's login on
  when its account runs out. Running sessions are never moved for balance.
- **Re-auth warnings** when an account's refresh token dies.

### Dashboard

While the menu bar app runs it also serves a dashboard at <http://127.0.0.1:6660> (tray menu:
*Open dashboard*), live as long as it is open:

- **Accounts**: every account as a table, with a column picker for what to show (plan, status,
  session and weekly windows with their reset countdowns and reserve markers, per-model limits,
  headless turns, sessions, credentials, fetch time, errors). Under each account sits its crew: one
  small pixel mascot per session the auth proxy runs on it, hopping while a request is in flight,
  standing when the last request is under 5 minutes old, dozing (dimmed, with a "z") up to an
  hour; older sessions, still pinned to the account, are only counted. Beside the crew, how many
  there are ("3 sessions, 1 working"); point at a mascot for its session's short id, state and last
  request. The Codex proxy's sticky account gets one mascot while it is in use; an API key has none.
- **Session detail** (collapsed; a crew opens it): per account the sessions by the first 8
  characters of their id, a mark while a request is in flight, the last answer's status and when
  each was last seen; requests without a session id, and the Codex proxy's sticky account. When a
  separate `vibemon proxy` holds the port, it shows what that proxy's `sessions.json` says, which
  knows nothing in flight.
- **Rundown**: a chart of each limit over the last 1 hour to 14 days (the switch above the charts),
  grouped by kind like the table, so you can see a window climb and reset rather than only its
  current number. An account's reserve
  is the line labelled "keep", with the share above it shaded; the dashed line is the current
  window's schedule, from 0 at its start to that budget at its reset, so usage above it runs ahead
  and below it behind, which is what the pace beside the title says. Point at a chart (or tap it)
  for the value and time.

The page is server-rendered; the server pushes the parts that changed over Server-Sent Events as
polls land and requests pass the proxy, and the page swaps only those, so a menu you opened stays
open. The header says whether the stream is live or reconnecting. The selections are saved; nothing
leaves your machine.

Set `VIBEMON_WEB` (for example `127.0.0.1:8080`) to move it. It deliberately is not on 6666, which
Chrome, Firefox and Safari all refuse as an unsafe port.

### Menu bar

The label beside the icon has three densities, set from the tray menu:

<p align="center">
  <img src="docs/menubar.png" alt="Menu bar label in condensed, extended and extra extended density" width="560">
</p>

## Install

Requires macOS, Go 1.26+, and [just](https://github.com/casey/just). Claude Code must already be
installed and logged in.

```sh
git clone git@github.com:mxcd/vibemon.git
cd vibemon
just install      # builds and copies to ~/.local/bin
vibemon           # run the menu bar app
```

Install while no `vibemon exec` turn is running: a turn started by the old binary rewrites
`fleet.json` in its own format when it ends, which drops what the new one keeps there.

To start it at login:

```sh
just autostart    # installs a LaunchAgent; logs land in ~/Library/Logs/vibemon.log
just no-autostart # undo
```

## Linux (headless)

Everything but the menu bar: `capture`, `list`, `switch`, `usage`, `remove`, `add-token`, `token`,
`pick`, `exec` (including `--kind codex`), `codex add` and `proxy` work as on the Mac, and a bare
`vibemon` runs what the menu bar app runs behind its tray, in the foreground: both auth proxies, the
usage monitor that keeps `fleet.json` and the history fresh, and the dashboard on
<http://127.0.0.1:6660>. It needs Go 1.26+ and just to build, no cgo and no GTK.

Claude Code has no keychain on Linux, so neither does vibemon:

| | macOS | Linux |
|---|---|---|
| Claude Code's login | keychain item `Claude Code-credentials` | `~/.claude/.credentials.json` |
| vibemon's accounts | keychain item `vibemon-accounts` | `~/.config/vibemon/vault.json`, 0600 |
| prefs, fleet ledger, history | `~/Library/Application Support/vibemon/` | `~/.config/vibemon/`, 0700 |

`VIBEMON_STATE` moves the state dir on both, the vault with it on Linux. With `CLAUDE_CONFIG_DIR`
set, Claude Code keeps `.credentials.json` and `.claude.json` in that directory, and vibemon follows
it there; set it for the unit too if you use it. The vault holds every stored account's refresh
token, protected by its mode like Claude Code's own file: keep `~/.config/vibemon` out of dotfile
repos and backups that leave the machine.

Setting up a headless box over SSH:

```sh
git clone git@github.com:mxcd/vibemon.git && cd vibemon
just autostart              # build, install to ~/.local/bin, enable a systemd --user unit
loginctl enable-linger      # once, so the unit starts at boot rather than at your first login

claude auth login           # sign in as an account; it prints a URL to open on any machine
vibemon capture             # repeat both lines per account
vibemon list

journalctl --user -u vibemon -f   # the proxies, the monitor and every notice an auto-switch raises
```

Then start Claude Code on the box through the auth proxy, as on the Mac:

```sh
export ANTHROPIC_BASE_URL=http://127.0.0.1:6661
```

`just install` swaps the binary and restarts the unit, `just no-autostart` removes it,
`just reset-vault` deletes the vault file. The dashboard is loopback only; reach it with
`ssh -L 6660:127.0.0.1:6660 <box>` and <http://localhost:6660>.

What the menu bar's windows set lives in `~/.config/vibemon/prefs.json` instead, edited by hand:
`autoSwitch` (restart the unit after changing it), `order`, `codexOrder` and `projects`
(`[{"path": "~/github.com/org/repo", "accounts": [...]}]`, read on every poll). Accounts are named by
their vault key, which `jq 'map_values(.email)' ~/.config/vibemon/vault.json` lists, and a list may
hold `"auto"` (see [Account order](#account-order-the-auto-slot-and-reserves)). Reserves are set with `vibemon reserve`,
headless tokens with `vibemon add-token`.

## Server mode (`vibemon serve`)

`vibemon serve` runs vibemon as a hosted service for an agent factory
([govengers/holo](https://github.com/govengers/holo)). The factory's sessions run in containers
that hold no login, only the server's URL and a run token holo issued for that one run.

- **Admission without a call to holo.** A request goes through only with a valid run token
  (`vmr1.<keyId>.<workerId>.<expiry>.<mac>`, an HMAC with a secret the server shares with holo).
  The token never goes upstream.
- **One account per run.** Each run keeps one of the server's accounts for its whole life, at most
  `runsPerAccount` live runs per subscription account. When a usage limit refuses the request, the
  run moves to the next account before the session sees the limit.
- **Three kinds of account in one ranking.** Subscription logins, setup-tokens and API keys. The
  server is the only process that refreshes the logins it holds.
- **Tokens and cost per run.** Counted per run, model and billing, priced from an embedded table
  (`prices.json`), and reported to holo every 60 s. Every 10 s the server reads from holo which
  runs have ended, and refuses their tokens.
- **Endpoints and ports.** One public listener (`:6661`) carries both harnesses: Claude Code's
  paths at the root, codex's under `/backend-api/codex`. Health and metrics are on `:6663`. The
  dashboard stays on the pod's loopback. TLS belongs to the ingress or a reverse proxy in front.

The menu bar app, a bare `vibemon` on Linux and `vibemon proxy` are not changed by it.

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

### Configuration: `server.json`

Read once at start from `--config`, else `VIBEMON_CONFIG` (the image sets `/config/server.json`),
else `$VIBEMON_STATE/server.json`. It holds no secret, only paths to them, so it can be a
ConfigMap. [`deploy/server.example.json`](deploy/server.example.json) is a full example.
`serve` exits with a message that names the field when anything in it is wrong.

| Field | Default | Meaning |
|-------|---------|---------|
| `listen` | `:6661` | the public listener: both harnesses |
| `ops` | `:6663` | `/healthz`, `/readyz`, `/metrics`; never behind the ingress |
| `runsPerAccount` | 3 | live runs per subscription account before the next one is used; 0 means no bound; a key account has none |
| `runInflight` | 16 | requests of one run in flight at once; above it 429 with `Retry-After: 1` |
| `maxInflight` | 64 | requests in flight on the listener; above it 503. Times the largest body (32 MiB) it bounds memory |
| `drainSeconds` | 100 | how long SIGTERM waits for streams before it closes them |
| `usageKeepDays` | 30 | how long a run's totals holo never acknowledged are kept and sent again |
| `pricesFile` | empty | replaces the embedded `prices.json` |
| `endpoints[].keyId` | required | the token secret's key id; two entries share one `holo` block during a rotation |
| `endpoints[].harness` | required | `claude` or `codex`: which paths its tokens open |
| `endpoints[].secretFile` | required | the token secret, at least 32 bytes; a file readable by others is refused |
| `endpoints[].holo` | absent | `url`, `endpointId`, `keyFile`, all three required; without it no grants are read and no usage is pushed |
| `endpoints[].holo.url` | required | holo's base URL **without a path** (`https://holo.example.org`, not `.../api/v1`): vibemon appends `/api/v1/vibemon-endpoints/{endpointId}/grants` and `/api/v1/vibemon/usage` itself |
| `endpoints[].holo.keyFile` | required | the API key of the endpoint's machine user in holo; trimmed, never readable by others |

holo's "Add endpoint" dialog prints the entry of `endpoints[]` with the paths left to you. The
environment variable `VIBEMON_WEB` must be a loopback address or `off` in server mode.

### Getting accounts in without a desktop

Nothing interactive runs in the container: there is no shell, no `claude` and no `codex` in the
image. Make a credential on any machine and pipe it in. The prefix is `kubectl -n vibemon exec -i
deploy/vibemon --` or `docker exec -i vibemon`.

| Account | Procedure |
|---------|-----------|
| Claude setup-token | `claude setup-token` on any machine with a browser; then `<prefix> vibemon add-token you@example.com < token.txt`; delete the file |
| Claude login | on a Linux machine or container with `claude`: `d=$(mktemp -d); CLAUDE_CONFIG_DIR=$d claude auth login; <prefix> vibemon capture --stdin < "$d/.credentials.json"; rm -rf "$d"`. Never log out there and never use the directory again. On macOS the login goes to the keychain, so do this on Linux |
| ChatGPT login | `d=$(mktemp -d); CODEX_HOME=$d codex login; <prefix> vibemon codex add --auth-stdin < "$d/auth.json"; rm -rf "$d"` |
| API key | `<prefix> vibemon add-key [--kind codex] [--budget 200] <name> < key.txt` (`--budget`: US dollars per month, counted by vibemon) |

The directory goes into a variable of its own on purpose: `CLAUDE_CONFIG_DIR=$(mktemp -d) claude
...` sets it for that one command only, so a later `$CLAUDE_CONFIG_DIR` is your shell's own value,
your live login when you have one exported: piped into the server, it would be refreshed there and
log you out.

Then `<prefix> vibemon order auto <name of a key>` (the order; an order without a Claude account
reads as `auto`, and a key the order does not name goes after every subscription account) and
`<prefix> vibemon list`. A login whose capture could not be filed after its refresh is kept, and
`<prefix> vibemon capture --pending` files it. `vibemon run-token --key <keyId> --worker <uuid>`
prints a token for a smoke test.

### Docker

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
`server.json`. The secret files are owned by uid 65532 with mode 0400. `just image` builds the
image locally.

### Kubernetes

[`deploy/kubernetes/`](deploy/kubernetes) holds plain manifests with a `kustomization.yaml`, and
[`deploy/argocd-application.yaml`](deploy/argocd-application.yaml) points an ArgoCD `Application`
at them at a tag.
- **Deployment:** one replica, `strategy: Recreate` (the old pod stops before the new one starts:
  one refresher), non-root, a read-only root, no service account token.
- **Mounts:** `/data` (the claim), `/config` (the ConfigMap), `/secrets` (a Secret named
  `vibemon-secrets`, shaped as `secret.example.yaml` shows and put in place by your own means; it is
  not in the kustomization).
- **Claim:** ArgoCD never prunes or deletes it (`Prune=false,Delete=false`), because it holds every
  login.
- **Network:** the Ingress routes `/` to port 6661 only. The NetworkPolicy admits 6661 from the
  ingress controller and 6663 from monitoring.

Adjust before the first deploy:

- **NetworkPolicy namespaces:** `traefik` and `monitoring` are placeholders. On k3s, Traefik runs in
  `kube-system`, and a Traefik on `hostNetwork` is not matched by a namespace selector at all: allow
  its nodes with an `ipBlock`.
- **`ReadWriteOncePod`** is enforced only for CSI volumes. On a non-CSI storage class (k3s
  `local-path`) use `ReadWriteOnce`. Never use NFS: every lock is `flock`.
- **The image:** the first tag's `publish` job creates `ghcr.io/mxcd/vibemon` as a private
  package. Make it public in the package settings, or give the cluster a pull secret. The package's
  first push must come from that workflow, never from a laptop, or the workflow can never write it.

An upgrade is a new image tag. With `Recreate`, the old pod closes its public listener at SIGTERM
and drains the streams in flight for up to `drainSeconds` (100 s), then the next pod starts (10 to
20 s). So new requests get no answer for up to about two minutes. Claude Code retries for about
three; lower `drainSeconds` for a shorter gap at the cost of cutting long streams. A rotation of a token secret takes three steps:
1. Add the new key id and secret to the Secret and to `server.json`, and let the pod restart.
2. Activate the new secret in holo.
3. Remove the old pair once the longest `maxRunSeconds` of the endpoint's roles plus one hour has
   passed (at most 25 h).

**Recovery.** There is no shell in the image, so every way in is a verb of the binary on stdin
(above).
- **`runs.json` that does not parse** (a crash while it was written): `serve` moves it to
  `runs.json.corrupt-<unix time>`, logs the path and the key accounts whose month's spend restarts
  at 0, counts `vibemon_state_reset_total{file="runs.json"}`, and starts with an empty run table.
  Before it admits the first request it reads the ended runs from holo, for at most 10 s.
- **`vault.json` that does not parse** refuses the start, because it holds every login. The pod
  crash-loops and the message names the file. Mending it needs a shell, so mount the claim
  elsewhere:

  ```sh
  kubectl -n vibemon scale deploy/vibemon --replicas 0
  kubectl -n vibemon run fix --rm -it --restart Never --image busybox:1.37 --overrides \
    '{"spec":{"securityContext":{"runAsUser":65532},"volumes":[{"name":"d","persistentVolumeClaim":{"claimName":"vibemon-data"}}],
      "containers":[{"name":"fix","image":"busybox:1.37","stdin":true,"tty":true,"volumeMounts":[{"name":"d","mountPath":"/data"}]}]}}'
  kubectl -n vibemon scale deploy/vibemon --replicas 1
  ```

  With Docker: `docker run --rm -it -v vibemon-data:/data busybox:1.37`.
- **Logins after a restore from a backup:** log in again (see the boxed paragraph above).

### Dashboard, health, metrics, alerts

- **Dashboard:** `kubectl -n vibemon port-forward deploy/vibemon 6660:6660`, then
  <http://localhost:6660>. No account is "active" on a server.
- **`/healthz`:** 200 while the process serves.
- **`/readyz`:** 200 when the vault can be read. "No usable account" does not make it unready; the
  admission's 503 says more.
- **`/metrics`:** Prometheus text format. Label values come from closed sets: the harness (`claude`,
  `codex`), an account's email or a key's name, a model of the price table or `other`. Never a
  worker, run, token or key id.

| Metric | Type | What it says |
|--------|------|--------------|
| `vibemon_build_info{version}` | gauge | the running build |
| `vibemon_proxy_requests_total{harness,code}`, `vibemon_proxy_refused_total{harness,reason}` | counters | requests, and admission's refusals by reason (`missing`, `mac`, `expired`, `ended`, `path`, `run-busy`, `no-account`, ...) |
| `vibemon_proxy_inflight{harness}` | gauge | requests in flight |
| `vibemon_runs{harness,account}` | gauge | live runs per account |
| `vibemon_account_usable{harness,account}` | gauge | 1 when the account can take a new run now **for some model** (an account full on one model's window still serves the others) |
| `vibemon_account_needs_login{harness,account}` | gauge | 1 when the account's **credential must be renewed or replaced**: a dead login, or a login, setup-token or key upstream rejected |
| `vibemon_account_window_percent{harness,account,window}` | gauge | `session` and `weekly` utilisation |
| `vibemon_account_moves_total{harness,reason}` | counter | runs moved (`limit`, `login`, `removed`) |
| `vibemon_refresh_total{harness,outcome}` | counter | the server's login refreshes |
| `vibemon_usage_tokens_total`, `vibemon_usage_cost_usd_total` | counters | metered tokens and cost |
| `vibemon_usage_unpriced_tokens_total{harness}`, `vibemon_usage_unreadable_total{harness}` | counters | tokens of a model without a price (counted at the vendor's highest price), answers the meter could not read |
| `vibemon_usage_unreported_runs` | gauge | runs whose totals holo has not acknowledged |
| `vibemon_usage_dropped_runs_total` | counter | run records deleted after `usageKeepDays` without holo's acknowledgement |
| `vibemon_holo_calls_total{call,outcome}` | counter | grants and usage calls: `ok`, `failed` (holo unreachable), `refused` (401/403/404/400: a configuration error) |
| `vibemon_holo_grants_age_seconds` | gauge | age of the oldest endpoint's last answered grants read (from the start until the first) |
| `vibemon_state_reset_total{file}` | counter | state files set aside at start because they did not parse |

Alert rules: [`deploy/prometheus/rules.yml`](deploy/prometheus/rules.yml), tested by
`rules_test.yml` with promtool (`just rules-test`, needs Docker).
- **`VibemonDown`:** the scrape target is down for 5 minutes (`up{job="vibemon"}`; the job name is
  your scrape configuration's).
- **`VibemonCredentialDead`:** `needs_login`, any dead credential.
- **`VibemonNoUsableAccount`:** no account of a harness usable for any model for 5 minutes.
- **`VibemonNoAccount`:** a harness without accounts at all. There is one rule per harness; delete
  the codex one on a server without a codex endpoint. It fires too while the target is down.
- **`VibemonHoloGrantsStale`:** the grants age is above 120 s.
- **`VibemonHoloConfigError`:** `refused` calls (before holo's release 2b the usage 404s count here
  too).
- **`VibemonUsageUnreported`:** totals are waiting and holo answered no usage call (`ok` or
  `refused`) for an hour, for 15 minutes: holo unreachable.
- **`VibemonUnpricedModel`:** the unpriced tokens grew in the last hour, or their series appeared.
- **`VibemonStateReset`:** `vibemon_state_reset_total > 0`, until the next restart.

The server's counters start again at every restart, and a counter whose first sample is already
above 0 shows no `increase()`. The rules on rare counters are written for that.

**Logs** go to stderr. A request gets one line when it is admitted, or refused after its token
checked out (rows 9 to 14 of plan 8.1: harness, websocket, path, body, run-busy, no-account): method,
the escaped path cut at 200 bytes, status, worker id, account, and a refusal's reason. An ended
run's refusal is counted only. A token, an `Authorization` or
`x-api-key` value, a body or a query string never appears in the log. Requests refused before their
token checked out are counted, not logged.

### What has been checked, what is open

Everything below `serve`'s admission ran against local stand-ins and an `httptest` holo at holo's
exact paths. The image was built for amd64 and arm64 and run as above, read-only with every
capability dropped. It answered `/healthz`, refused a request without a token, admitted one from
`vibemon run-token`, and took a key over `docker exec -i`. An image built from the tree of a954ecb
also started on a volume holding a torn `runs.json` and logged the set-aside (`TestCorruptRunsAreSetAside`
covers it in the tests). None of the
checks that need a real upstream, a real session or a cluster has run yet:

| Check | Open: what settles it |
|-------|-----------------------|
| C1 a setup-token answers a login-free Claude Code | `add-token`, a `run-token`, one `claude -p` against `serve`; if refused, once more with `anthropic-beta: oauth-2025-04-20` appended (one line in `serveproxy.go`) |
| C2 a login from `claude auth login` in a throwaway dir is filed and refreshed by the server | the procedure above, then a request after the token's `expiresAt`: `vibemon_refresh_total{outcome="ok"}` grows and the request is answered |
| C3 chatgpt.com answers a login-free codex through a pooled login, with `response.usage` | `codex add --auth-stdin`, one codex session against `serve`; its run's totals in `runs.json` have no `unpriced` |
| C4 the move on a real usage limit | the first real limit on the server: `vibemon_account_moves_total{reason="limit"}` grows and no session saw the 429 |
| C5 extra usage is paid from the plan | an account's usage page before and after holo's first factory run |
| C6 OpenCode | holo's phase 2; on a subscription expected to fail, on a key one session against `serve` |
| C7 API keys answer both harnesses; whether a codex run may move between accounts | one Anthropic and one OpenAI key: a Claude Code session, a codex session with a compaction and its model list; then one codex run moved by hand login to key and login to login |
| C8 a long session needs no path beyond the allow list | one real session per harness (tools, subagent, compaction, a wait for a person): `vibemon_proxy_refused_total{reason="path"}` stays 0, or the log names the paths to add |
| C9 Traefik passes a ten-minute stream and a 30 MiB body; the dashboard by port forward | the `deploy/kubernetes` manifests on a cluster |
| C10 a stream cut by a restart: what the session does, and that the count is a lower bound | restart `serve` during a long answer; read the session and the run's totals |
| C11 the 5 hour window's header names | one answer of an account whose plan has a 5 hour window |
| C12 how Claude Code and codex show the 503 `no-account` and the 429 `run-busy` | bench every account by hand, send one request; `runInflight` 1 and two codex requests at once |
| C13 a second login of the same account elsewhere is a grant of its own | the account of C2 also logged in on a laptop for three days, neither side needs a new login |
| C14 the macOS build | `just check` on a Mac before the tag |
| C15 an Anthropic key without credit answers 400 with `credit balance` | seen when it happens |

## Getting your accounts in

vibemon never performs a login itself — it captures whatever Claude Code is already signed into.

```sh
claude auth login       # sign in as the account you want to add
vibemon capture         # or press Capture in the panel
```

Repeat per account. Then switch whenever you like:

```sh
vibemon list                    # * marks the active account
vibemon switch you@example.com
vibemon usage                   # usage for every stored account
vibemon remove you@example.com  # forget an account
vibemon token you@example.com   # print the account's headless token, for scripts
vibemon reserve you@example.com 30   # keep 30% of every window for the phone (see Reserves)
```

**Restart Claude Code after a switch** when it does not run through the auth proxy below. Running
sessions hold their token in memory and keep using the old account until they exit; `vibemon
switch` tells you how many are running. To carry on the same conversation afterwards, `claude -c`
continues where you left off. A session on the auth proxy is not moved by a switch: it runs on its
own account (below).

### Switching running sessions: the auth proxy

The menu bar app also runs a local proxy on `127.0.0.1:6661` (`vibemon proxy` runs it in the
foreground without the app; `VIBEMON_PROXY_ADDR` moves it). Start Claude Code through it:

```sh
export ANTHROPIC_BASE_URL=http://127.0.0.1:6661
claude
```

**Each session on one account.** Claude Code names its session on every request
(`x-claude-code-session-id`), and the proxy keeps each session on one account:

1. A session's first request is assigned an account the
   [order](#account-order-the-auto-slot-and-reserves) ranks usable (a captured login, not benched,
   under its budget). Accounts named in the list are taken in list order, as everywhere else. Among
   the accounts the `auto` slot holds, of those whose pace is within 1.25 times the first one's, the
   one with the fewest sessions in the last hour wins, so parallel sessions spread before any usage
   number has moved.
2. Later requests of that session go to the same account, however long the session was silent,
   so it keeps its prompt cache and its reasoning: thinking blocks of the current models (Fable 5.2,
   Mythos 5.2, Sonnet 5.5, Haiku 5.5) are bound to the organization that produced them, every
   account is one, and on another account the API drops them without an error
   ([preserved thinking](https://platform.claude.com/docs/en/build-with-claude/preserved-thinking)).
3. It leaves that account only when the account cannot run: refused for a usage limit (below),
   benched, needs a login, or at its reserve's budget (the reserve is hard, so a running session
   moves too). It stays on the account it moved to, also once the old one is back. With nothing in
   the order to move to, it runs on Claude Code's login, and stays there too. When the vault or the
   keychain cannot be read for a moment, a session that has an account gets a 503 from the proxy,
   which Claude Code retries, rather than going out on another account.
4. A request without a session id goes out as Claude Code's own login, as before.

Assignments survive a restart (`sessions.json` beside `prefs.json`, written when one changes and at
most every 10 minutes per session otherwise) and are forgotten 30 days after the session was last
seen, so a session resumed days later lands on its account again. The panel and the dashboard show how many
sessions each account served in the last hour, and an account serving sessions is polled every 3
minutes like the active one. When a separate `vibemon proxy` holds the port, the app reads that
proxy's `sessions.json` for both.

Credentials: the active login's token comes from the keychain, or the credentials file on Linux
(cached for 5 seconds, re-read after a 401), and the proxy never refreshes it; any other account's
comes from the vault, refreshed there when it is about to expire, never written into Claude Code's
own credentials. If the keychain read fails, the session's own credentials go through unchanged.
`/status` inside a session still shows the email it started with, because Claude Code reads the
profile once at startup. `vibemon exec` strips this base URL from its children, which run under their
own account on purpose.

**A usage limit moves the session on.** When upstream refuses an account with a usage limit (a
429 whose `anthropic-ratelimit-unified-status` is `rejected`, the 5-hour, weekly or a per-model
window), the proxy

1. benches that account in `fleet.json` until the reset the response names (plus two minutes, and
   at least a minute ahead), so `exec`, `pick` and the panel see it too;
2. when the refused account is Claude Code's own login, switches that login to the first account
   the [order](#account-order-the-auto-slot-and-reserves) ranks usable: a captured login that does
   not need re-auth, not benched, not at 100% or past its reserve on any window; a parked token about
   to expire is refreshed first. A limit on any other account leaves the login alone;
3. sends the refused request again before the session sees anything, on the account the session is
   placed on next (or the new login, for a request without a session id); the account's other
   sessions move on with their own next request. When that one is refused too (a parked account's
   numbers can be 20 minutes old), it goes back to step 1, each account at most once per request.

This runs whether or not auto-switch is on: a refused account is of no use until its reset. Requests
refused together cause one switch, not a walk through every account: the first moves off the
account, the rest find it moved and bench it again. A 429 without that status (a plain throttle)
passes through for Claude Code to retry. With no usable account left, the last 429 goes back and
the panel (the journal on Linux, the log under `vibemon proxy`) says why. A login vibemon has not
captured is never switched away from, because its refresh token exists nowhere else. The usage
numbers are judged by the model the request asks for: an account whose window for one model is spent
(Fable at 100%, its week at 10%) still takes and keeps sessions asking for another, and a model the
proxy does not recognise is judged as before, every per-model window counting. A per-model limit
refused upstream, though, still benches the whole account, since a bench names no model. Request
bodies above 32 MiB are not kept for a second attempt, and their model is not read.

## Several projects, several accounts: `vibemon exec`

Switching the global login is the wrong tool when you work on three projects at once with three
accounts. `vibemon exec` runs `claude` under a per-project account instead, without touching Claude
Code's own login and without a restart:

```sh
claude setup-token                    # once per account: a one-year, inference-only token
vibemon add-token you@example.com     # paste it; stored in the keychain vault next to the login

cd ~/github.com/org/repo
vibemon exec                          # interactive claude, under this project's first available account
vibemon exec -p "run the tests"       # headless turn, same account choice
vibemon pick                          # which account would run here, and why the others would not
```

Which accounts a project may use, and in which order, is set on the **Settings** page (tray menu
or the panel's Settings button): a default order, plus one ordered list per project path. The
longest matching path wins, so git worktrees under a project inherit its accounts. Order is
priority: exec takes the first account that is neither benched by a limit nor over the usage ceiling
(90%, `--ceiling`, lower where the account keeps a reserve), and moves down the list only when that
one is out. Where a list holds the [`auto` slot](#account-order-the-auto-slot-and-reserves), the accounts it stands
for are balanced instead, and an empty default list is that slot alone.

Headless (`-p`) runs get the runner logic that a 27-hour multi-agent build once had to reinvent in
bash:

- **Limit hit:** the account is benched until the reset time named in the message, and the same
  session is resumed under the next account (transcripts are local, so the work so far survives).
- **Per-model cap** ("You've reached your Fable limit"): same account, next model down
  (`--fallback fable,opus,sonnet,haiku`).
- **Missing transcript** ("No conversation found with session ID"): the id never got a transcript,
  so a fresh session restarts from the original prompt instead of retrying the resume.
- **Empty output:** a launch hiccup, retried on the same account five times.
- **Context exhausted** ("Prompt is too long"): terminal, exit 3, so a runner starts over with a
  compact brief instead of looping.
- **Locks:** one turn per session id and one per working directory at a time; a second `exec`
  queues behind the first. A crashed holder's lock evaporates with its process.
- Exit codes: 0 done, 1 failed, 2 no account has headroom (earliest return printed; `--wait`
  sleeps until then instead), 3 context exhausted. `--json` wraps the child's result with the
  account, model, session and every attempt.

Every turn lands in `~/Library/Application Support/vibemon/fleet.json`, so the panel shows how many
headless turns each account ran in the last hour and which ones a limit has benched. Neither
auto-switch nor the auth proxy ever moves the interactive login onto an account the fleet has
benched.

**What a setup-token cannot do.** Those tokens carry the `user:inference` scope only, so the usage
and profile endpoints answer 403. vibemon therefore identifies a token by the email you type, and
gets its usage numbers from the *login* you captured for the same email, polled by the menu bar app.
Capture the login too and exec skips spent accounts before they fail; without it, an account is
assumed fresh until a limit says otherwise. Interactive runs under a token lose the features Claude
Code ties to a full login (`/usage`, Claude in Chrome, Remote Control).

## Codex (ChatGPT) accounts

The same rotation for `codex`. A ChatGPT login lives in its own `CODEX_HOME`, so several accounts
coexist without ever logging each other out, and vibemon picks between them exactly as it picks
Claude accounts.

```sh
vibemon codex add you@example.com     # adopts ~/.vibemon/codex/you@example.com when it is already
                                      # logged in, else runs `codex login` there (browser)
vibemon codex add                     # log a new account in and name its home after the reported email
vibemon list                          # Claude rows, then the Codex ones (ChatGPT · pro)
vibemon usage                         # both kinds; Codex rows append their per-model limits
vibemon pick --kind codex             # which ChatGPT account a review would run under
vibemon exec --kind codex -- codex exec --skip-git-repo-check -o review.md "review this diff"
vibemon remove --kind codex you@example.com   # forget it; the login in the home stays
```

Usage comes from `GET https://chatgpt.com/backend-api/wham/usage`, read with the access token in
that home's `auth.json`. The poll never refreshes those tokens: codex does it itself inside the
same home, and so does the Codex proxy below for a home it sends with. Windows are mapped by their length, not by the slot they arrive in, so a plan that reports
only a weekly window lands in the weekly gauge. Per-model limits are shown, never acted on.

A Codex review is a single turn, so a limit reruns the whole command under the next account with
headroom rather than resuming anything; `--model` and `--session` are refused with `--kind codex`
(codex takes `-m` in its own argv). The child gets `CODEX_HOME` and loses any inherited
`CODEX_HOME` and `OPENAI_API_KEY`, which would bill the API instead of the plan.

Order is set per kind on the **Settings** page, next to the Claude one. As there, an empty Codex
list is the `auto` slot, every account balanced; `vibemon codex add` appends a new account only to a
list that names its accounts without the slot. `~/.codex` stays your own interactive login: vibemon
never moves, links or registers it.

### Your own codex on the pooled accounts: the Codex proxy

The menu bar app also runs a second proxy on `127.0.0.1:6662` (`vibemon proxy` runs both in the
foreground; `VIBEMON_CODEX_PROXY_ADDR` moves it). Point codex's model traffic at it, and your own
`codex`, with your own `~/.codex` login and config, runs on the pooled ChatGPT accounts:

```sh
codex -c openai_base_url="http://127.0.0.1:6662/backend-api/codex"
```

or as a profile, which codex 0.163 keeps in a file of its own:

```sh
echo 'openai_base_url = "http://127.0.0.1:6662/backend-api/codex"' > ~/.codex/vibemon.config.toml
codex -p vibemon
```

Keep it out of the top level of `~/.codex/config.toml`: a home made by `vibemon codex add` links
that file, and the `vibemon exec` runs in it would then leave through the proxy instead of under
their own account.

Every request leaves with a pooled account's access token and `ChatGPT-Account-Id`, picked in the
Codex order exec uses (benched and logged-out accounts skipped, ones over the 90% ceiling only when
nothing else is left, one past its reserve never). The account is sticky while requests keep coming,
so a conversation keeps its prompt cache and is never moved to balance the usage: whether
chatgpt.com accepts a conversation's encrypted reasoning under another account is unverified. Only
after 10 minutes with nothing in flight (a stream counts until it ends) does the next request pick
again by pace, and even then the sticky account stays unless another is clearly further behind its
schedule (the Codex proxy's own margin, 1.25 times its pace). In between, only a failure moves it:

- **A usage limit** (a 429 from upstream) benches the account in `fleet.json` until the reset it
  names, as exec does, and the same request goes out again on the next account before codex sees
  anything. A plain throttle (`rate_limit_exceeded`) passes through; codex backs off by itself.
- **A rejected token** (401) is refreshed and the request sent again. A refresh the auth server
  rejects benches that account for a day (`vibemon codex add <email>` logs it in again) and the
  proxy moves on.
- **An expiring token** is refreshed before it goes out: within five minutes of its expiry, as
  codex itself does it, under a lock in that home, re-reading `auth.json` first in case codex
  already did. `~/.codex` is never refreshed or sent.

Only a request that has not started answering is sent again, and only once; a request body above
32 MiB is not kept for it. WebSocket upgrades get a 426, which codex answers by using HTTP for the
rest of the session: a WebSocket stays on the account it opened with and carries a limit inside its
frames, where no switch reaches it. Only model traffic (`/backend-api/codex/...`) goes through the
proxy; codex's account check, plugins and MCP calls still use your own login, so `/status` shows
your own account. With no usable account left the proxy answers 503 and says so; it never falls
back to your own login.

`vibemon pick --json` carries a `kind` on every row (`claude` or `codex`), so a driver can group
them:

```json
{"runnable": [{"kind": "codex", "email": "you@example.com", "usage": {"session": {}, "weekly": {}, "extra": []}, "pace": 1.42}],
 "skipped":  [{"kind": "codex", "email": "old@example.com", "pace": -0.3, "reason": "Weekly at 100%", "until": "2026-09-15T19:59:30+02:00"}]}
```

## Account order, the `auto` slot and reserves

One ranking decides which account comes next everywhere: for Claude `exec` and `pick` (on headless
tokens, stopping at the 90% ceiling), the auth proxy on a limit and auto-switch (on captured logins,
up to the account's limit); for ChatGPT `exec --kind codex` and the Codex proxy. The order is the
default list of that kind on the Settings page, or a project's list for `exec` in that project.

A list may hold one `auto` entry (the **AUTO** row in Settings), and an empty default list is that
entry alone:

- accounts listed **before** it are tried first, in their order;
- the slot holds **every account of the list's kind that the list does not name**, balanced (below).
  A newly added account lands in it by itself;
- accounts listed **after** it are tried last, in their order.

A list without `auto` works as it always did: those accounts in that order, nothing else. A project
list is one list for both kinds; its `auto` stands for the Claude accounts, and a Codex run in that
project uses the ChatGPT accounts the list names, else the default Codex order.

**Balancing.** The slot ranks its accounts by *pace*: for a window, how many times its even rate it
has to be used from now on to reach its budget exactly at the reset, `(headroom / budget) / share of
the window still ahead`. 1 is on schedule, above 1 behind (quota is about to be lost at the reset),
below 1 ahead. An account's pace is the lowest over its windows (the session while it has one, the
week, the per-model window for the model asked for), so an account whose 5-hour window is ahead of
schedule waits even when its week is behind: an account with a session window is spread over its 5
hours, an Ultra account, which has none, over its week. The slot takes the highest pace first; as an
account is used its pace falls and another takes over, and one whose reset is close with quota left
rises by itself. A window without a reset, or whose reset has passed, counts as fresh (pace 1).
`vibemon pick` shows every account's pace.

**Reserves.** Some accounts are shared: the Claude app on the phone, coworkers. A reserve keeps a
share of every window of an account back for them:

```sh
vibemon reserve phone@example.com 30                # nothing vibemon picks goes past 70%
vibemon reserve shared@example.com 50 --kind codex
vibemon reserve                                     # list them; a reserve of 0 removes one
```

or tick *keep* next to the account in either default list in Settings (25 % to start). Nothing
vibemon picks (exec, both proxies, auto-switch) takes the account past `100 - reserve`, and its pace
is measured against that budget. Their usage counts as used, so the pool's share shrinks when they
use the account and grows when they do not, and what they leave over is used before the reset
instead of lost. Listing an account after the slot still makes it a last resort on top of that.

The reserve is hard. When no account is left under its budget, `exec` exits 2 and the Codex proxy
answers 503. The Claude proxy answers the request itself with a 429 shaped like a real usage
refusal (Claude Code shows it as a limit with its reset), whose message says that every account is
at its limit or its reserve and when the first one comes back (`dd.MM.yyyy HH:mm`), and the panel
shows the same notice. A request without a session id runs on Claude Code's login, so it gets
that answer whenever the login itself is past its reserve, listed in the order or not. Two cases
still go upstream as before: Claude Code's login is an
account you switched to by hand, which runs to its real limit (working on a reserve account yourself
is what the reserve is for), or no reserve is involved because the accounts are simply at 100%,
where upstream's own 429 comes back.

**Staying put.** Balancing decides where new work starts, never where running work goes. A session
on the auth proxy keeps its account (above). Claude Code's login is left only when it cannot go on
([Auto-switch](#auto-switch)), since every session off the proxy follows it. The Codex proxy keeps
its account for as long as a conversation runs (above), and after an idle gap stays unless another
account is more than 1.25 times as far behind its schedule. `exec` and `pick` have no account in use
and take the highest pace.

Settings shows the accounts the slot holds right under it, numbered in the order they are tried; the
panel and the dashboard number each Claude account by its place in the order auto-switch and the
auth proxy pick from, and mark a reserve on its bars.

## Auto-switch

Off by default: enable *Auto-switch when the account runs out* in the tray menu. Each poll (every 3
minutes) then moves Claude Code off its login when the login cannot go on: it ran out, is benched,
needs a login, or reached its reserve. It goes to the first usable account in the default order, at
most once every 5 minutes. A login that can go on is never left for balance, however far behind its
schedule another account is: the sessions off the proxy and the requests without a session id
follow the login, and a switch costs them their reasoning (see
[each session on one account](#switching-running-sessions-the-auth-proxy)). A session on the proxy
keeps its own account either way. It also means the login does not return to an account listed ahead
of it once that one can run again, and that after a limit it can land on an account listed after the
`auto` slot, a last resort, and stay there until that one is spent: give such an account a reserve,
and the login leaves it at its budget. A switch you make by hand (panel, tray or `vibemon switch`) holds until that
account is no longer usable, listed in the order or not, up to its real limit even past a reserve;
turning auto-switch on hands the choice back to the order. Every switch records who made it in
`fleet.json`, so a hold survives a restart of the app and a separate `vibemon proxy` honours it too;
a login vibemon did not make (`claude auth login`) counts as one by hand once a poll has seen it.

The hard case, an account refused mid-session, does not wait for a poll: the auth proxy handles it
on the spot, auto-switch or not. A session off the proxy keeps its account until it restarts.

On Linux there is no tray menu: set `"autoSwitch": true` in `prefs.json` and restart the unit. The
preferred account of earlier versions is gone: put that account first in the order instead (a
leftover `"preferred"` in `prefs.json` is ignored).

## How it works

Usage comes from `GET https://api.anthropic.com/api/oauth/usage`, the same endpoint `/usage` renders
from, authenticated with the OAuth token Claude Code already holds. Account identity comes from
`/api/oauth/profile`.

Accounts live in your login keychain under `vibemon-accounts`. Switching rewrites the `claudeAiOauth`
key inside Claude Code's own keychain item (`Claude Code-credentials`) and patches `oauthAccount` and
`userID` in `~/.claude.json`. On Linux the two items are files (see [Linux](#linux-headless)), written
the way Claude Code writes its own: a temp file in the same directory, synced, renamed over the old
one, keeping its mode.

Properties this is careful about, because getting them wrong is silent and expensive:

- **MCP tokens are preserved.** That keychain item also holds every MCP server token you have
  authorised. Only the `claudeAiOauth` key is ever replaced; everything else passes through
  untouched, and a test asserts it.
- **Every keychain write is verified.** `security(1)` reports success even when it stored nothing
  useful, so each write is read back and compared before it counts. The Linux files are read back
  too.
- **The active account's token is never refreshed by vibemon.** Claude Code owns it; refreshing it
  from outside risks invalidating the session you are sitting in. Only parked accounts get refreshed.

The usage endpoint rate limits per account, so the active account is polled every 3 minutes and
parked ones every 20 — the countdowns tick locally in between. A failed fetch benches that account
with exponential backoff (2 minutes doubling to 30, or whatever `Retry-After` asks for) and the last
known numbers stay on screen. A 429 is never mistaken for a dead account.

Nothing leaves your machine except the two Anthropic API calls above, the ChatGPT usage call for
each Codex account, and what you send through the two proxies (plus the Codex proxy's token
refresh at `auth.openai.com`). Preferences live in
`~/Library/Application Support/vibemon/prefs.json` (`~/.config/vibemon/prefs.json` on Linux) and
contain no secrets.

## Development

```sh
just check   # test + gofmt + vet
just run     # build and launch
just icon    # render the tray glyph and open it
just web-preview  # the dashboard with sample data, as a static page
just web-e2e      # the live dashboard in a headless browser, against sample data
```

`just web-e2e` needs bun and an installed Playwright (`PLAYWRIGHT_DIR`, a `node_modules/playwright`
directory); pass a directory to keep screenshots: `just web-e2e /tmp/shots`.

The panel is a single `frontend/index.html` — markup, CSS and JS in one file, embedded with
`go:embed`. No npm, no build step. See `CLAUDE.md` for the rules around the credential paths.

The screenshots above are rendered from the real panel markup with sample data, so no account of
mine ends up in the repo.

## Caveats

- macOS, and Linux without the menu bar. Not Windows.
- Built against Claude Code 2.1.219 and codex-cli 0.153.4, the Codex proxy against codex-cli
  0.163.0; the Linux credentials file was read off the Claude Code 2.1.312 linux-x64 build. Neither
  usage endpoint is public API, and the keychain and file layouts are not either; both could change
  under you.
- Wails v3 is still alpha.

## License

MIT
