# vibemon

A macOS menu bar monitor for Claude Code usage limits — and a switcher for juggling several Claude
accounts.

Claude Code enforces a 5-hour session limit and a 7-day weekly limit, but the only way to see where
you stand is to type `/usage` inside a running session. vibemon puts those numbers in the menu bar,
watches every account you own — not just the one you are signed into — and swaps the active account
in a click.

On Linux it runs headless: the same CLI, proxies, usage monitor and dashboard, without the menu bar
(see [Linux](#linux-headless)), and `vibemon serve` runs the accounts as a hosted server: for an agent
factory whose sessions hold no login, and for people who sign in with your IdP and send through it
with API keys (see [Server mode](#server-mode-vibemon-serve)).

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
  and below it behind, which is what the pace beside the title says. Under the title, when the
  window resets ("resets Sa 05.12. 03:00 · in 1 d 7 h"). Point at a chart (or tap it) for the
  value and time.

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
                                      # logged in, else runs `codex login` (browser) and files that
                                      # login there, only when it is that account's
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

**A reserve that runs down.** A reserve nobody claims is lost at the reset. `--min` lets the pool
spend it carefully instead:

```sh
vibemon reserve phone@example.com 25 --min 5   # 75% until a window reaches it, then down to 5% by the reset
```

Nothing changes until a window's usage first reaches `100 - reserve`. From the poll that sees it
there, that window's reserve runs down in a straight line to the minimum at its reset, so the pool
may use a little more of it as the reset nears, and the next window starts with the whole reserve
again. Each window (5h, weekly, per-model) runs down on its own. The moment is kept in `fleet.json`,
so a restart does not lose it. Without `--min` the reserve stays whole (a minimum set before stays
when you change the reserve; a minimum at the reserve removes it). On a server the Accounts page
has the same field beside the reserve. The charts draw the keep line sloped from that moment and
label it "keep 17% → 5%"; the bars mark what is kept now.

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

## Server mode (`vibemon serve`)

`vibemon serve` runs vibemon's accounts as a hosted server. People sign in to its dashboard with
your IdP (OIDC), or as a local user an admin created, add their accounts, share them with each other and issue API keys. Two kinds of
client send through it, both with a credential of a user, on the accounts that user may use:

- **Claude Code and codex with an API key** of the scope `inference`.
  An admin can bind such a key to [named pools](#named-pools), a chosen set of accounts.
- **A client that runs units of work** (an agent factory) with a [lease token](#lease-tokens) per
  unit: it mints the token with a key of the scope `lease`, extends it while the work lives, revokes
  it at the end and reads its usage. Its sessions hold no login, only the server's URL and the token.

What the server does for both:

- **Admission.** A request goes through with an API key with the `inference` scope (`vmk_...`) or a
  lease token whose lease runs (`vmt_...`); both are read on every request, so a revoked one stops at
  once. Neither goes upstream.
- **One account per run.** Each run keeps one of the server's accounts for its whole life, at most
  `runsPerAccount` live runs per subscription account. A key's run is one Claude Code session, so
  each session keeps its account; a lease token is one run. When a usage limit refuses the request,
  the run moves to the next account before the session sees the limit.
- **Three kinds of account in one ranking.** Subscription logins, setup-tokens and API keys, ranked,
  rotated and refreshed as described above. The server is the only process that refreshes the logins
  it holds.
- **Tokens and cost per run.** Counted per run, model and billing, priced from an embedded table
  (`prices.json`). A lease token's usage is kept in the database and read by its label.
- **The pool on the dashboard.** Above the per-account charts, a chart per kind (Claude, Codex) and
  window (weekly, the per-model window, 5h) of what the whole pool has left: every account's
  headroom stacked, from the chosen range behind the last poll to one window length ahead. Ahead of
  the poll nothing more is spent, so each reset is a step up; resets seen in the history are hollow
  marks on top, resets ahead filled ones, and the title names the next one. The unit is a percent
  of the pool, since the usage APIs report percents, not tokens: accounts count by plan (Ultra 20,
  Max 5, Pro and every ChatGPT plan 1; the API's tiers are max_20x and max_5x), reserves come off
  the budget, and the 5h and per-model windows never offer more than the account's week has left.
  A user sees the pool of the accounts they may use.
- **Endpoints and ports.** One public listener (`:6661`) carries both harnesses (Claude Code's
  paths at the root, codex's under `/backend-api/codex`), the dashboard and its API. Health and
  metrics are on `:6663`. TLS belongs to the ingress or a reverse proxy in front.

The menu bar app, a bare `vibemon` on Linux and `vibemon proxy` are not changed by it.

> **One server, and it alone holds its logins.** Refreshing a login ends the
> refresh token that was used. `vibemon serve` refreshes every login it holds, so nothing else may:
> run one replica, on one volume with one writer, and stop the old instance before the new one
> starts, or run [several replicas](#several-replicas-shared-mode), of which one is active. A login you give to a server must exist nowhere else: not in the vault of the menu bar
> app, not in a Claude Code or codex home, not on a second server. Log in for the server in a
> throwaway directory, pipe the file in, delete the directory. The same account on your laptop is
> a login of its own.
>
> **A backup does not bring a login back.** The first refresh after a backup ended the token the
> backup holds. Setup-tokens and API keys survive a restore; logins are logged in again. A server
> that is down for four weeks loses its Claude logins.
>
> **Whoever holds a live lease token or an inference key spends the accounts it opens.** The server
> checks the token or key, the path and nothing else about a client. Keep the keys, the tokens and
> the volume as you keep the logins. A lease key's tokens are bounded by their lease: an hour at most
> without an extension.
>
> **A subscription is yours.** Anthropic's terms allow the real Claude Code on your own
> subscription and name API keys as the way for work on behalf of others. A factory that works
> tickets of more than one person belongs on API-key accounts: `vibemon add-key`, then put the key
> first in `vibemon order`.

### Run it

The image is `ghcr.io/mxcd/vibemon:<version>` (linux/amd64 and linux/arm64, distroless, user 65532,
no shell), built from `docker/vibemon.Dockerfile` with the dashboard in it; a tag `v*` publishes it
(`.github/workflows/release.yml`), `just image` builds it locally. [Docker](#docker) and
[Kubernetes](#kubernetes) below show a deployment. The server is configured by environment, and
the proxy's bounds by [`server.json`](#configuration-serverjson):

| Variable | Default | |
|---|---|---|
| `VIBEMON_PUBLIC_URL` | `http://127.0.0.1:6661` | the dashboard's origin as browsers reach it, `https://vibemon.example.com` |
| `VIBEMON_OIDC_ISSUER`, `VIBEMON_OIDC_CLIENT_ID`, `VIBEMON_OIDC_CLIENT_SECRET` | none | the IdP, required: keys are made in the dashboard, and keys and lease tokens are the only credentials |
| `VIBEMON_SESSION_KEY` | none | 32 bytes, `openssl rand -base64 32`; changing it signs everyone out |
| `VIBEMON_ADMIN_EMAILS` | none | the admins, by the email the IdP verified |
| `DATABASE_URL` | SQLite at `$VIBEMON_STATE/vibemon.db` | PostgreSQL, `postgres://user:password@host:5432/vibemon` |
| `VIBEMON_STATE` | `/data/state` in the image | the vault (`vault.json`), prefs, fleet, runs |
| `VIBEMON_CODEX_HOMES` | `/data/codex` in the image | the pooled ChatGPT logins |
| `VIBEMON_CONFIG` | `/config/server.json` in the image | `server.json`, the proxy's bounds (optional); `--config` replaces it |
| `VIBEMON_LISTEN`, `VIBEMON_OPS_LISTEN` | `:6661`, `:6663` | the public listener (proxy, dashboard, API) and the ops listener (`/healthz`, `/readyz`, `/metrics`, never behind the ingress) |
| `VIBEMON_INSECURE_COOKIE` | `false` | plain http off loopback, for a local trial only |
| `VIBEMON_WEB` | `off` in the image | the desktop's loopback dashboard; `127.0.0.1:6660` turns it on for a port forward, any other address than loopback or `off` is refused |

At the IdP, make a confidential client with the redirect URI `<VIBEMON_PUBLIC_URL>/auth/oidc/sso/callback`
(Keycloak: client authentication on, standard flow, that redirect URI, the web origin). Without an
issuer `serve` refuses to start.

On macOS `serve` never opens the login keychain. It keeps its vault in `$VIBEMON_STATE/vault.json`, as on Linux, and
starts only with `VIBEMON_STATE` and `VIBEMON_CODEX_HOMES` both set, neither to the desktop app's own directory
(`~/Library/Application Support/vibemon`, `~/.vibemon/codex`). So it shares no login with the app. It has no login of
Claude Code, and the command line's verbs do not reach its vault: add accounts in the dashboard or through the API.

### Configuration: `server.json`

The proxy's bounds. Read once at start from `--config`, else `VIBEMON_CONFIG` (the image sets
`/config/server.json`), else `$VIBEMON_STATE/server.json`; a missing file means the defaults below.
It holds no secret, so it can be a ConfigMap. [`deploy/server.example.json`](deploy/server.example.json)
is a full example. `serve` exits with a message that names the field when anything in it is wrong,
and a file that still names `endpoints` or `usageKeepDays` (the HMAC run tokens of v0.5 and their
reports) is refused with what replaced them.

| Field | Default | Meaning |
|-------|---------|---------|
| `listen` | `:6661` | the public listener: both harnesses, the dashboard and its API; `VIBEMON_LISTEN` replaces it (the image sets it) |
| `ops` | `:6663` | `/healthz`, `/readyz`, `/metrics`; never behind the ingress; `VIBEMON_OPS_LISTEN` replaces it (the image sets it) |
| `runsPerAccount` | 3 | live runs per subscription account before the next one is used; 0 means no bound; a key account has none |
| `runInflight` | 16 | requests of one run (a key's session, a lease token) in flight at once; above it 429 with `Retry-After: 1`. In [shared mode](#several-replicas-shared-mode) the bounds count the requests of the answering process only |
| `userInflight` | 16 | requests of one user's keys in flight together (not its lease tokens'); above it 429 |
| `keyRuns` | 32 | live sessions one API key keeps (a session is live for 30 minutes after its last request); a new one above it gets 429 "too many sessions of this API key" |
| `maxInflight` | 64 | requests in flight on the listener; above it 503. The memory limit follows from it ([below](#memory)) |
| `drainSeconds` | 100 | how long SIGTERM waits for streams before it closes them. With several replicas: when it is lowered, the usage of requests that outlast the new value can be counted as unmetered during that rollout |
| `bodySeconds` | 60 | how long a request's body may take to arrive after its headers; then 408 |
| `pricesFile` | empty | replaces the embedded `prices.json` |
| `spreadWindows` | true | spread the weekly windows of the ChatGPT logins across the week ([below](#spreading-the-weekly-windows-of-chatgpt-logins)) |
| `spreadModel` | empty | the model the spread's test prompts ask; empty asks upstream's model list and takes its first |

Their defaults need no file. A user keeps at most 256 live lease tokens.
Above the server's bound a request gets 503, above the others 429, and the client retries. A request's body has `bodySeconds` (60) from its headers to
arrive, or the request ends with 408; the answer then streams for as long as it takes.

#### Memory

Bodies are kept for a resend, so the memory limit follows from `maxInflight`:

    limit = maxInflight x 40 MiB + 512 MiB

(32 MiB is the largest body, the rest is what Go needs to read it), with `GOMEMLIMIT` at about 90 % of the limit. For
the default of 64 that is 3 GiB with `GOMEMLIMIT=2700MiB`, as the manifests set it. A smaller machine needs a smaller
`maxInflight`: 1 GiB goes with 12. It matters beyond the restart: a process killed for lack of memory during a refresh
of a login can lose that login. The figures are calculated, not measured.

### Spreading the weekly windows of ChatGPT logins

A ChatGPT account's weekly window starts with the first request after the last one ran out and
resets seven days later. Accounts that become fresh together (OpenAI reset every account on
03.12.2026; one busy morning does the same) reset together from then on. Such a pool is dry for days
once it is spent, and a quiet stretch's allowance is lost in one reset.

So `serve` places the windows itself, once a minute:

- A window that ran out gets a start: at once when its reset then lies a week's share per account
  (a third of a week with three logins) from every other account's reset, otherwise as early as it
  does, at most a week less that share later. A start is only pushed back while four hours of wait
  buy at least one hour more distance.
- At its start the account gets one test prompt (one word, the first model upstream lists, about
  20 tokens), which is what makes the window run. A window whose reset already lies apart is so
  started the minute it ran out, and no allowance waits for the first request.
- Until its start the account is held: it comes behind every account that is not held and answers
  only when none of them can, however many runs they carry. No request is refused for the spread; a
  request a held account answers starts its window early. An account the order names keeps its
  place.
- The log names every hold and every prompt, `vibemon_window_prompts_total` counts the prompts.
  `"spreadWindows": false` turns it off and drops the planned starts.

Claude accounts are not spread: their week resets at a fixed slot per account whatever is sent.
[`hack/sim/reset_stagger.py`](hack/sim/reset_stagger.py) is the simulation behind this: evenly
spread resets serve the same in steady weeks and 5 to 6 points more of the demand when quiet and
busy stretches alternate near the pool's limit, and the longest stretch without any allowance drops
from about four days to under two.

### Users, accounts and keys

- Whoever passes the IdP is a user; `VIBEMON_ADMIN_EMAILS` makes admins, and admins make more in the
  dashboard. A user who is deactivated loses every session and key at the next request.
- **Local users** are for people without an account at the IdP. An admin creates one under Users
  ("New local user": a username of a-z, 0-9, `.`, `_`, `-`, stored lower case, a name, an optional
  email, the role); vibemon generates a 128-bit password and shows it once. The user signs in under
  "Sign in with a password" (username only, no email, no second factor) and changes it under
  "Password" (at least 12 characters), which signs them out everywhere. "Reset password" gives a new
  generated one and ends their sessions; their API keys keep working. The IdP stays required: it is
  how the first admin gets in. At most 4 password checks run at once (each is a 64 MiB Argon2id
  hash, also for an unknown user); more answer 503. There is no per-client limit: put one in front
  of a public listener when people pick their own passwords. Through the API: `POST /api/v1/users`,
  `POST /api/v1/users/{id}/password` (admins), `PUT /api/v1/me/password` (a session, never a key).
- An account added in the dashboard (a Claude Code `.credentials.json`, a `claude setup-token`, a codex
  `auth.json` or an API key) belongs to who added it; accounts from before (the CLI) belong to the
  admins. The owner shares an account with other users, who may then send with it; only owners and
  admins replace or remove it, and only admins set the order and the reserves. Users who are no
  admins see the other users' names only.
- On a server, remove accounts through the dashboard or the API, not with `vibemon remove`: the CLI
  forgets the vault entry and leaves its owner and shares behind until the key is claimed again.
- A change the dashboard sends needs the dashboard's origin (`VIBEMON_PUBLIC_URL`) and JSON; keys
  carry no cookie and are not asked for either. In development through vite, set
  `VIBEMON_PUBLIC_URL` to the vite origin.
- API keys (`vmk_...`) act as their user, capped by their scopes: `read` (usage, runs, history,
  accounts), `write` (accounts, reserves, shares; includes read), `inference` (send model requests
  through the pool), `lease` (the [lease tokens](#lease-tokens)' four routes and `GET /pools`, nothing
  else). A key never manages keys. Every change is in the audit log.
- **An API key with `write` of an admin can create an admin and reset a local admin's password.** Give
  it to nobody who may not be one.

### Named pools

An admin groups accounts into named pools on the dashboard (Pools) and makes API keys for them
(Keys). Such a key reaches the accounts of its pools and no others, through every request, retry and
move after a limit.

- **A key is pooled or not from its making.** A pooled key is made by an admin with at least one pool;
  its pools can change later. A key made without pools never gets one.
- **A pooled key without a pool left reaches nothing** (403), never all accounts of its user.
- **A pooled key holds only the scopes `inference` and `lease`,** so it can neither list nor change
  accounts. `vibemon remote status` needs `read` and is not for such a key; `GET /api/v1/pools` says
  what it reaches.
- **A lease is its user's.** It uses its pool while any key of its user that is not revoked and has
  the scope `lease` is on that pool. So a key is replaced without ending a run: make the new one with
  the same pools, save it at the client, revoke the old one. An expired key still counts.
- Pools change neither ownership nor sharing; an admin may put any account into a pool. A pool holds
  an account as it was filed: one removed and added again, also under the same name, is not in it.

A key with one pool needs to say nothing. A key with several names the pool of a request in the header
`X-Vibemon-Pool`, which the server removes before it sends the request on:

```sh
export ANTHROPIC_CUSTOM_HEADERS="X-Vibemon-Pool: fast"   # Claude Code
codex -c 'model_providers.vibemon={name="vibemon",base_url="https://vibemon.example.com/backend-api/codex",env_key="VIBEMON_SERVER_KEY",wire_api="responses",http_headers={"X-Vibemon-Pool"="fast"}}' -c model_provider=vibemon
```

`GET /api/v1/pools` (scope `inference` or `lease`) says which pools the calling key may use:

```json
{"pooled": true, "items": [{"name": "fast", "title": "Fast", "kinds": [
  {"kind": "claude", "accounts": 3, "ready": 2}, {"kind": "codex", "accounts": 0, "ready": 0}]}]}
```

`pooled` true with no items is a key that lost its last pool; false is a key without pools. `ready`
counts the accounts that can take a run now. A server without named pools answers 404.

What the proxy refuses (a lease may send the header too, and it must then name the lease's pool):

| Answer | When |
|--------|------|
| 400 `invalid_request_error` | the key has several pools and names none, or the request has two such headers |
| 403 `permission_error` | the pool is not open to this key or lease, or the key has none left |
| 401 `authentication_error` | the lease's pool may not be used any more (checked before the lapse of the lease) |
| 503 `overloaded_error` | no account of the pool can take the request (never the provider's 429 or 401) |
| 503 `api_error`, `Retry-After: 5` | the key or its pool could not be read: send it again in a moment |

A change holds from the next request on: an account taken out of a pool moves its runs to another one
of the pool; a pool deleted or withdrawn ends what was opened by it. A pool shows an account that a
manual order does not name as not ready, since it is not used, here as elsewhere.

Admins manage pools in a browser session only, never with a key: `GET /api/v1/pools/settings`,
`POST /api/v1/pools` `{name, title}` (a name is 1 to 63 of a-z, 0-9 and `-`), `PUT` and `DELETE
/api/v1/pools/{id}`, `PUT` and `DELETE /api/v1/pools/{id}/accounts/{accountId}` and
`.../keys/{keyId}`. The ids are in the answer of `settings`: a pool made again under an old name is
another pool. A new key names its pools the same way, by id: `POST /api/v1/keys` `{name, scopes, pools}`.

#### Going back to a version without named pools

**Such a version opens pooled keys and leases of a pool to every account of their user,** since it does
not know the pools. Revoke them first. Stop the server, run this on its database (PostgreSQL, or the
SQLite file `$VIBEMON_STATE/vibemon.db`), and only then start the old version. Lapsed leases are
included.

```sql
BEGIN;
UPDATE api_keys SET revoked_at = CURRENT_TIMESTAMP WHERE pooled AND revoked_at IS NULL;
UPDATE lease_tokens SET revoked_at = CURRENT_TIMESTAMP WHERE pool_id IS NOT NULL AND revoked_at IS NULL;
COMMIT;
SELECT (SELECT count(*) FROM api_keys WHERE pooled AND revoked_at IS NULL)
     + (SELECT count(*) FROM lease_tokens WHERE pool_id IS NOT NULL AND revoked_at IS NULL);
```

Start the old version only if the last line says 0.

**Coming forward again, every pool is empty.** The old version writes the vault back without the filing
ids of the accounts. The pools and their titles stay, but no pool holds an account. Put the accounts
back into their pools (Pools), and make new pooled keys in place of the revoked ones.

### Lease tokens

A client that runs units of work (an agent factory) holds an API key of a user with the scope
`lease` and asks for a token per unit, with a label it chooses (opaque to vibemon, typically its own
id of the unit). The token is the unit's credential on the proxy (`ANTHROPIC_AUTH_TOKEN`,
`ANTHROPIC_API_KEY` or codex's `CODEX_API_KEY`); the key itself never sends model requests. All
routes are under `/api/v1` with `Authorization: Bearer <key>`:

| Route | Answers |
|-------|---------|
| `POST /tokens` `{label, leaseSeconds, pool}` | 201 `{id, token, label, leaseUntil, pool}`: the token's text once. `label` 1 to 200 of `A-Za-z0-9._:-`; `leaseSeconds` 60 to 3600, 900 when absent. `pool`: a [pooled key](#named-pools)'s lease stays in the pool it names, or in the key's only one; `""` in the answer of a key without pools. 400 when the key has several and names none, 403 for a pool the key may not use. 409 when the user holds 256 tokens whose lease runs and that are not revoked |
| `POST /tokens/{id}/extend` `{leaseSeconds}` | 200 `{id, leaseUntil}`: the lease from now, also for a token whose lease ran out (it is revived, outside the bound of 256). 409 for a revoked token, 404 for an unknown one or another user's. The body is required (`{}` takes the default). By an API key only: a key without pools extends a lease without a pool, a pooled key one of a pool it is on, else 403 |
| `DELETE /tokens/{id}` | 204, also for a token revoked or lapsed before: the proxy refuses it from its next request on; requests in flight end with their client and are counted. 404 for an unknown one or another user's |
| `GET /usage?label=<label>` | `{label, final, unmetered, entries: [{model, kind, billing, tokens, costMicroUsd, unpriced}]}`: the totals of every token of the user with that label, whatever account answered |

- **A token is its user's, not its key's:** any `lease` key of the user manages it, and revoking the
  minting key ends no token. A deactivated user's tokens are refused at once.
- **Its form** is `vmt_`, the id as 32 lowercase hex digits, a dot and 43 base64url characters.
- **On the proxy** a token is one run (its id is the run's), bound by `runInflight` and `maxInflight`,
  not by `userInflight`. A revoked or unknown token, or a deactivated user's, gets 401; a token whose
  lease ran out and that is not revoked gets a retryable 503 (`overloaded_error`, `Retry-After: 30`),
  so a harness waits while its client revives it.
- **Usage:** `kind` is `input`, `output`, `cache-read` or `cache-write`; `billing` is `list` (a
  subscription answered) or `billed` (an API key did); `unpriced` marks a model without a price (its
  cost is an upper bound). `final` is true while every token of the label is revoked or lapsed and
  none has a request in flight. `unmetered` counts requests whose usage is not complete (an answer
  cut before its usage event); the totals are complete only when it is 0. An unknown label answers no
  entries, `final` true. The usage is written to the database at least every 30 s and read together
  with what the server holds unwritten, so every request that completed before the read is in it,
  once (each write is a batch applied under its id). A read waits for a write in progress, 5 s at
  most, then answers 400 "the server is busy: try again in a moment". That 400 is transient: a
  client asks again (a 409 would read as a gone token, as on the extend route).
- **Kept** 90 days after the lease ran out (a revocation ends it), then deleted with their usage.

### Getting accounts in without a desktop

With an IdP, the dashboard (Accounts) and the API take the same credentials. The binary takes them
on stdin too, with an IdP or without; accounts added this way belong to the admins. Nothing
interactive runs in the container: there is no shell, no `claude` and no `codex` in the image. Make
a credential on any machine and pipe it in. The prefix is `kubectl -n vibemon exec -i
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
`<prefix> vibemon capture --pending` files it.

### Docker

```sh
docker volume create vibemon-data
docker run -d --name vibemon --restart unless-stopped \
  -p 127.0.0.1:6661:6661 -p 127.0.0.1:6663:6663 --env-file /etc/vibemon/env \
  -v vibemon-data:/data \
  --read-only --cap-drop ALL \
  ghcr.io/mxcd/vibemon:v0.5.0
docker exec -i vibemon vibemon add-token you@example.com < token.txt
docker exec vibemon vibemon list
```

A reverse proxy on the host terminates TLS and forwards to `127.0.0.1:6661`, the host of
`VIBEMON_PUBLIC_URL`. `/etc/vibemon/env` holds the environment of [Run it](#run-it) as `NAME=value`
lines. To change a bound of `server.json`, mount a directory holding it at `/config`. `just image`
builds the image locally (Apple's `container` on a Mac, else docker).

### Kubernetes

[`deploy/kubernetes/`](deploy/kubernetes) holds plain manifests with a `kustomization.yaml`, and
[`deploy/argocd-application.yaml`](deploy/argocd-application.yaml) points an ArgoCD `Application`
at them at a tag.
- **Deployment:** one replica, `strategy: Recreate` (the old pod stops before the new one starts:
  one refresher), non-root, a read-only root, no service account token.
- **Configuration:** the environment from a Secret named `vibemon-env` (the IdP, the session key,
  the admins, `DATABASE_URL`), shaped as `secret.example.yaml` shows and put in place by your own
  means; it is not in the kustomization. `server.json` is optional: mount a ConfigMap at `/config`
  to change a bound.
- **Mounts:** `/data` (the claim: the vault, the run table and, without `DATABASE_URL`, SQLite).
- **Claim:** ArgoCD never prunes or deletes it (`Prune=false,Delete=false`), because it holds every
  login.
- **Network:** the Ingress routes `/` to port 6661 only (its host is `VIBEMON_PUBLIC_URL`'s). The
  NetworkPolicy admits 6661 from the ingress controller and 6663 from monitoring.

Adjust before the first deploy:

- **NetworkPolicy namespaces:** `traefik` and `monitoring` are placeholders. On k3s, Traefik runs in
  `kube-system`, and a Traefik on `hostNetwork` is not matched by a namespace selector at all: allow
  its nodes with an `ipBlock`.
- **`ReadWriteOncePod`** is enforced only for CSI volumes. On a non-CSI storage class (k3s
  `local-path`) use `ReadWriteOnce`. Never use NFS: every lock is `flock`.
- **The image:** the first tag's `release` workflow creates `ghcr.io/mxcd/vibemon` as a private
  package. Make it public in the package settings, or give the cluster a pull secret. The package's
  first push must come from that workflow, never from a laptop, or the workflow can never write it.

An upgrade is a new image tag. With `Recreate`, the old pod closes its public listener at SIGTERM
and drains the streams in flight for up to `drainSeconds` (100 s), then the next pod starts (10 to
20 s). So new requests get no answer for up to about two minutes. Claude Code retries for about
three; lower `drainSeconds` for a shorter gap at the cost of cutting long streams. A lease token's
usage not yet written to the database is kept in `runs.json` across the restart.

**Recovery.** There is no shell in the image, so every way in is a verb of the binary on stdin
(above).
- **`runs.json` that does not parse** (a crash while it was written): `serve` moves it to
  `runs.json.corrupt-<unix time>`, logs the path and the key accounts whose month's spend restarts
  at 0, counts `vibemon_state_reset_total{file="runs.json"}`, and starts with an empty run table.
  The lease usage it held unwritten (at most 30 s of it) is lost.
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

### Several replicas (shared mode)

With `VIBEMON_SEAL_KEYS` set, `serve` keeps its state sealed in PostgreSQL, needs no volume and runs as several
replicas. **Exactly one is active**: it alone admits requests, refreshes and polls. The others stand by and pass every
request on to it. When it ends or dies, another one becomes active. Without the variable `serve` works on files, as
described above. More replicas add no throughput.

#### Setting up

You need:

- **PostgreSQL** (tested with 18) with a **synchronous standby**: a failover that loses a commit can lose a login.
- **At least two nodes.** The replicas spread over them; with a single node both run on it, and a lost node takes both.
- **The environment** of [Run it](#run-it) without `VIBEMON_STATE` and `VIBEMON_CODEX_HOMES`, plus:

| Variable | Default | |
|---|---|---|
| `VIBEMON_SEAL_KEYS` | none | turns shared mode on: `id:base64`, several separated by commas, the first seals and all open. A key is `openssl rand -base64 32` |
| `VIBEMON_PEER_LISTEN` | `:6664` | the port the replicas pass requests to each other on |
| `VIBEMON_POD_IP` | none | required: the address the other replicas reach this one at |
| `DATABASE_URL` | none | required, PostgreSQL |

Keep the sealing keys apart from the database's backup: whoever has both has every account, and without the keys
every account has to be signed in again.

[`deploy/kubernetes-ha/`](deploy/kubernetes-ha) holds the manifests: two replicas, a disruption budget, the spread
over nodes, a NetworkPolicy that opens the peer port between the replicas only, the memory limit that goes with
`maxInflight` ([Memory](#memory)) and the Secret's shape. Adjust the
image tag, the host and the two namespace names, put the Secret `vibemon-env` in place, then
`kubectl apply -k deploy/kubernetes-ha`. Scrape every pod, not the Service's address.

#### Importing an installation with files

The import takes the logins, keys, runs and spend of a server's state directory into PostgreSQL, once. **After it there
is no way back that keeps the logins** (below). The old server's `DATABASE_URL` has to be the same PostgreSQL already:
a `vibemon.db` in the state directory refuses the import. Accounts in a Mac's keychain cannot be imported; sign them
in anew.

1. Stop the old server: `kubectl -n vibemon scale deploy/vibemon --replicas 0`.
2. Put the Secret with `VIBEMON_SEAL_KEYS` in place.
3. Run [`import-job.yaml`](deploy/kubernetes-ha/import-job.yaml), first with `--check` added to its args: it reads and
   seals everything and writes nothing. It needs a database the old server has migrated.
4. Delete the Job, run it without `--check`, and read its log.
5. `kubectl apply -k deploy/kubernetes-ha`.

Outside Kubernetes the Job is `vibemon state import --state <dir> --codex-homes <dir>`. The import renames the files it
has read to `*.imported`. One that broke off is run again; one that was completed changes nothing. It refuses while the
old server runs, with logins that are still pending (`vibemon capture --pending` on the old server first), with two
accounts that hold the same refresh token, with a link where a file or home belongs, and on a database that already
holds accounts. Every imported login waits 60 s before its first refresh. Keep the old volume until the new
installation has run for a while.

The import, and `--check`, refuse a file that no replica could start with, a `prefs.json` with a value of the wrong type
for instance: the message names the file and what to do. The import completes only if every file it renamed still holds
what it read. If one changed, because a program that does not know vibemon's locks wrote into it, run the import again:
it reads the file as it is then.

#### Updating

A new image tag, rolled out. A new replica is ready only when it can open and read the whole stored state with its own
keys, so a wrong image or a missing sealing key stops the rollout and leaves the working replica alone. Two versions
run beside each other during a rollout.

Changing the sealing key takes three rollouts: add the new key **last** and roll out; put it **first** and roll out;
remove the old one once `vibemon_seal_key_retirable` is 1.

#### What a client sees

| Event | Open streams | New requests |
|---|---|---|
| Rollout, node drain | go on on the old replica, up to `drainSeconds`; no request it took is cut before that | are held until the new active one has loaded the state |
| The active process killed | are cut | are held until its 10 s have run out and the state is loaded |
| A node lost | those through it are cut | the same; connections Kubernetes still sends to the node fail |
| A standby stopped | end within `drainSeconds`, then are cut | reach another replica |
| PostgreSQL away | go on, up to `drainSeconds` | 503, and soon the ingress's own error, since no replica is ready |

At a planned stop (a rollout, a drain, a deleted pod) requests are held or finished, also those that a standby passed on
and that still wait for the provider's first byte. Only one whose body is still arriving when the handover is 2 s old,
or that has to change or refresh its account in that moment, can get a 503 with `Retry-After`. A standby waits like that
for its own `drainSeconds`, at least for 3 minutes, after a planned handover, and after the active one's time ran out
while no other replica has taken over: one that only lost the database still delivers. When another takes over without
a handover (lost node, killed or frozen process), a passed request that has no answer yet gets a 503 at once.

Claude Code and codex send a request again by themselves after a 503, a connection that breaks before the answer, and a
cut stream, and wait at least as long as `Retry-After` says. After a single fault the person sees nothing, or in codex
"Reconnecting...". While it goes on:

| What goes on | Claude Code | codex |
|---|---|---|
| 503 with `api_error`: no active replica, the request cannot be sent now, the key or lease token could not be read | 11 attempts in about 3 minutes, then vibemon's message; an outage of 30 s passed without an error | 30 attempts: about 2.5 minutes with `Retry-After: 5`, 30 s with 1 |
| 503 with `overloaded_error`: no account can answer, the server is busy, a lapsed lease | gives up after 3 attempts and reports "Repeated 529 Overloaded errors", although the status is 503 | as above: 30 attempts at the pace of `Retry-After` |
| The connection breaks before every answer | 11 attempts in about 3 minutes | 30 attempts in 25 s |
| Every stream is cut | 11 attempts with a stream in about 3 minutes, then one request without a stream | 6 attempts in 7 s |

Each retry is a new request: when the provider already had the first one, as after a kill of the active replica, the
same turn can be paid for twice. A planned stop does not cause this, unless the drain runs out. Measured with Claude
Code 2.1.357 (`claude -p` with an API key) and codex-cli 0.180.0 (`codex exec` with a custom provider) against a
stand-in, one run per case; other versions may differ. With the same versions and two replicas, sessions went on and
ended normally when the active replica was killed (the person waited about 10 s) and when the database was away for 5 s
and for 15 s. Not measured: the interactive programs, a login with a subscription, codex over WebSockets.

A replica that was told to end, a standby too, is not ready from then on and keeps its public listener for 5 s,
passing requests on, so that none finds it gone before Kubernetes has taken it out of the Service. It exits only when
nothing would be lost with it: no refresh of its own is running or still open in the database, and no pair of tokens is
unstored.

A held request is answered 503 with `Retry-After` after 20 s at most. Dashboard sockets are closed at each of these and
connect again. A cut stream has ended with status 200 and part of an answer; the next request of the run goes to the
same account while it is usable.

The bounds per run and per user count the requests of the answering process only: during a change of the active replica
a user can have up to the bound on the old one and again on the new one. So a 429 "too many requests" always means the
client's own requests. A login whose refresh is open at another process is asked about again every 5 s.

Measured with the cluster test (`test/kind/run.sh`: three nodes on one machine, a small state, a short request every 200
ms, a third of them to a provider that takes 2 s until its first byte), so take the numbers as the order of magnitude
and not as a promise. Deleting the active pod, draining its node, ten rollouts in a row, a rollout that stays stuck and
the way back from it lost no request, with about 1 s at most without an answer, and in the last run the provider got no
request twice. Powering off the active node left about 11 s without an answer (first of all the 10 s for which a replica
that is silent stays the active one), and connections kept failing for almost a minute, until Kubernetes had taken the
lost node's pod out of the Service: in two runs, roughly a fifth to a quarter of the requests sent in the minute and a
half after the power off got no answer. The switch from files is a stop: 13 to 14 s without an answer here. The run
makes no call for a token, so it shows nothing about the refresh of a login; `test/replicas` does. A client whose own
node keeps the connections it tried to the lost node, an ingress for example, is concerned for up to 2 minutes after a
node loss: a new connection from the source port of an unanswered one can still go to the lost pod's old address, also
after other pods answer again.

Nothing moves a pod back: after a node drain or loss both replicas may share a node. With more than two nodes they do
not. `kubectl -n vibemon rollout restart deploy/vibemon` spreads them again.

#### What refuses

- `serve` without `VIBEMON_SEAL_KEYS` on a database that was imported: it would work beside the replicas' state.
- `serve` with it but without `DATABASE_URL` or `VIBEMON_POD_IP`.
- The command line's account verbs (and a bare `vibemon`) where `VIBEMON_SEAL_KEYS` is set: use the dashboard or
  the API.
- A login that was used already, or that another account holds: sign in again.
- A second use of a refresh token: a refresh is written down before it is sent, and nobody else takes it over.

#### The way back, and lost logins

**There is no way back to files that keeps the logins:** the files hold refresh tokens that are spent. To go back,
start on an empty volume and sign in to each account again; setup-tokens and API keys are entered again.

A login is lost, and a person signs in to that one account once, in these cases:

| Case | What you see |
|---|---|
| The active process is killed (SIGKILL, out of memory, lost node) during a call to the provider's token endpoint | once the access token has run out: "a refresh was interrupted: sign in again", and an alert. Runs move to other accounts |
| It got a new pair, cannot reach the database, and is ended before it can | before: the alert that a login is not stored. **Do not end this replica**; bring the database back |
| The provider renewed the login and its answer was lost | "sign in again" after the next try |

A restored backup of the database makes every login refreshed since then unusable.

### Dashboard, health, metrics, alerts

- **Dashboard:** with an IdP, `VIBEMON_PUBLIC_URL`. The desktop's loopback dashboard is off in the
  image; with `VIBEMON_WEB=127.0.0.1:6660` it runs too, read by
  `kubectl -n vibemon port-forward deploy/vibemon 6660:6660` and <http://localhost:6660>. No account
  is "active" on a server.
- **`/healthz`:** 200 while the process serves; it never asks the database.
- **`/readyz`:** 200 when the vault can be read and, with an IdP, the database answers a ping
  within 3 s. "No usable account" does not make it unready; the admission's 503 says more.
- **`/metrics`:** Prometheus text format. Label values come from closed sets: the harness (`claude`,
  `codex`), an account's email or a key's name, a model of the price table or `other`. Never a
  worker, run, token or key id.

| Metric | Type | What it says |
|--------|------|--------------|
| `vibemon_build_info{version}` | gauge | the running build |
| `vibemon_proxy_requests_total{harness,code}`, `vibemon_proxy_refused_total{harness,reason}` | counters | requests, and admission's refusals by reason (`missing`, `malformed`, `key`, `token`, `lapsed`, `path`, `run-busy`, `no-account`, ...) |
| `vibemon_proxy_inflight{harness}` | gauge | requests in flight |
| `vibemon_runs{harness,account}` | gauge | live runs per account |
| `vibemon_account_usable{harness,account}` | gauge | 1 when the account can take a new run now **for some model** (an account full on one model's window still serves the others) |
| `vibemon_account_needs_login{harness,account}` | gauge | 1 when the account's **credential must be renewed or replaced**: a dead login, or a login, setup-token or key upstream rejected |
| `vibemon_account_window_percent{harness,account,window}` | gauge | `session` and `weekly` utilisation |
| `vibemon_account_moves_total{harness,reason}` | counter | runs moved (`limit`, `login`, `removed`) |
| `vibemon_refresh_total{harness,outcome}` | counter | the server's login refreshes |
| `vibemon_usage_tokens_total`, `vibemon_usage_cost_usd_total` | counters | metered tokens and cost |
| `vibemon_usage_unpriced_tokens_total{harness}`, `vibemon_usage_unreadable_total{harness}` | counters | tokens of a model without a price (counted at the vendor's highest price), answers the meter could not read |
| `vibemon_active` | gauge | [shared mode](#several-replicas-shared-mode), every replica: 1 on the active one. The gauges of accounts and runs come from it only |
| `vibemon_active_changes_total` | counter | shared mode: changes of the active replica |
| `vibemon_login_unstored` | gauge | shared mode: new pairs of tokens that are only in this replica's memory |
| `vibemon_attempt_open_seconds`, `vibemon_seal_key_retirable` | gauges | shared mode, the active one: the age of the oldest open refresh; 1 when the old sealing key can be removed |
| `vibemon_forward_wait_seconds` | summary | shared mode: how long passed requests were held |
| `vibemon_state_reset_total{file}` | counter | state files set aside at start because they did not parse |
| `vibemon_http_requests_total{route,method,status}`, `vibemon_http_request_duration_seconds{route,method}`, `vibemon_http_requests_in_flight` | counter, histogram, gauge | with an IdP: the dashboard's and the API's requests by route template |

Alert rules: [`deploy/prometheus/rules.yml`](deploy/prometheus/rules.yml), tested by
`rules_test.yml` with promtool (`just rules-test`, in a container: Apple's `container` or docker).
- **`VibemonDown`:** the scrape target is down for 5 minutes (`up{job="vibemon"}`; the job name is
  your scrape configuration's).
- **`VibemonCredentialDead`:** `needs_login`, any dead credential.
- **`VibemonNoUsableAccount`:** no account of a harness usable for any model for 5 minutes.
- **`VibemonNoAccount`:** a harness without accounts at all. There is one rule per harness; delete
  the codex one on a server without a codex endpoint. It fires too while the target is down.
- **`VibemonUnpricedModel`:** the unpriced tokens grew in the last hour, or their series appeared.
- **`VibemonStateReset`:** `vibemon_state_reset_total > 0`, until the next restart.
- **`VibemonNoActiveReplica`**, **`VibemonLoginNotStored`**, **`VibemonRefreshInterrupted`:** shared mode.

The server's counters start again at every restart, and a counter whose first sample is already
above 0 shows no `increase()`. The rules on rare counters are written for that.

**Logs** go to stderr. A request gets one line when it is admitted, or refused after its key or token
checked out (websocket, path, body, run-busy, user-busy, key-runs, no-account): method, the escaped
path cut at 200 bytes, status, run id, account, and a refusal's reason. A token, an `Authorization` or
`x-api-key` value, a body or a query string never appears in the log. Requests refused before their
token or key checked out are counted, not logged. With an IdP, every request to the dashboard and the
API is one wide event, a JSON line.

### Use it from a Mac

```sh
export VIBEMON_SERVER=https://vibemon.example.com
export VIBEMON_SERVER_KEY=vmk_...           # a key with inference (and read for status)
eval "$(vibemon remote env)"                 # ANTHROPIC_BASE_URL and ANTHROPIC_API_KEY for Claude Code
claude
vibemon remote status                        # the server's accounts you may use, with their windows
```

Claude Code then sends every request to the server, which keeps each session on one account. codex
takes the provider line `vibemon remote env` prints. The menu bar panel does not follow a server yet.

### Moving accounts to a server

There is no command for it: a few calls of the API above and one SQL load. Claude and ChatGPT rotate
a login's refresh token on every refresh, so a login may have one refresher at a time, and the order
below keeps it that way: the Mac stops refreshing first, the server takes the login, the Mac forgets
it last.

You need an API key of an admin (`VIBEMON_ADMIN_EMAILS`) with scope `write`: reserves and the order
are admin only. The accounts belong to that key's user on the server; share them from there. Read
the key without echo, so it stays out of the shell history, and revoke it in the dashboard (API keys)
once the move is done; a key cannot revoke keys.

```sh
export SERVER=https://vibemon.example.com
read -rs KEY && export KEY   # paste the vmk_ key, then Enter
```

**1. Stop the refreshers on the Mac.** Stop the menu bar app (with `just autostart` it is a
LaunchAgent with KeepAlive, so quitting it is not enough) and any `vibemon proxy`, and let running
`vibemon exec` turns on these accounts end. Then `vibemon usage` once: it refreshes every parked
Claude login that is about to expire, so the copy you send is live. The server refuses a Claude
login that has expired or expires within 5 minutes: it identifies a login before it files it and
never refreshes one it is sent, so a failed add spends nothing. `vibemon usage` refreshes no ChatGPT
login: codex does that itself. Its access token lasts about five days, and the server refuses an
expired one ("identify the login"); one codex turn in the login's home refreshes it. API keys and
setup-tokens have nothing to refresh. Never move the account Claude Code is logged into on the Mac
(`vibemon list` marks it with `*`): Claude Code refreshes that one itself.

```sh
launchctl bootout gui/$(id -u)/com.mxcd.vibemon
vibemon usage
CODEX_HOME=~/.vibemon/codex/<email> codex exec 'say ok'   # only for a ChatGPT login that expired
```

**2. Read each credential and add it, without printing it.** vibemon's vault is a generic password
in the login keychain, service `vibemon-accounts`, account your macOS user name: one JSON object of
vault key to entry, read with `security find-generic-password -s vibemon-accounts -a "$USER" -w`
(`$VIBEMON_STATE/vault.json`, by default `~/.config/vibemon/vault.json`, on Linux). Its keys, kinds
and emails, no secret:

```sh
security find-generic-password -s vibemon-accounts -a "$USER" -w | jq -r 'to_entries[] | [.key,
  (.value.kind // "claude"), .value.email, (if .value.apiKey then "key" elif .value.kind == "codex" then "login"
  elif (.value.oauth.accessToken // "") == "" then "token" elif .value.headlessToken then "login+token"
  else "login" end)] | @tsv'
```

`credential` is always a JSON string. A Claude login is the JSON Claude Code keeps in its keychain
item and in `.credentials.json`, `{"claudeAiOauth":{...}}`; the vault entry's `oauth` object is that
`claudeAiOauth` object field for field. The server reads `claudeAiOauth` and nothing else: any other
key (`mcpOAuth`) is dropped and never stored, but send only `claudeAiOauth` anyway (the credential is
at most 64 KiB). Each call answers the account with its `id`, the server's vault key.

```sh
ID=<the vault key>
vault() { security find-generic-password -s vibemon-accounts -a "$USER" -w; }
add() { curl -sS --fail-with-body "$SERVER/api/v1/accounts" -H "X-API-Key: $KEY" \
  -H 'Content-Type: application/json' --data-binary @-; }

# a Claude login (id: the account's UUID, the same key as on the Mac)
vault | jq --arg key "$ID" '{kind: "claude", method: "login",
  credential: ({claudeAiOauth: .[$key].oauth} | tojson)}' | add
# a claude setup-token (one beside a login: after the login, so it lands on the same account)
vault | jq --arg key "$ID" '{kind: "claude", method: "token", email: .[$key].email,
  credential: .[$key].headlessToken}' | add
# an API key (key:<name> or codex:key:<name>)
vault | jq --arg key "$ID" '{kind: (.[$key].kind // "claude"), method: "key", name: .[$key].email,
  credential: .[$key].apiKey, budgetUsd: (.[$key].budgetUsd // 0)}' | add
# a ChatGPT login: its home's auth.json as it is (id: codex:<email>; VIBEMON_CODEX_HOMES moves the homes)
EMAIL=you@example.com
jq -Rs --arg email "$EMAIL" '{kind: "codex", method: "login", email: $email, credential: .}' \
  "$HOME/.vibemon/codex/$EMAIL/auth.json" | add
```

**3. Check that the server polls it.** A new account shows up once the poll its addition starts has
published, a second or two; until then its reserve and its shares answer 404. A Claude or ChatGPT
login is done when it has numbers (`fetchedAt`) and no error; an API key or an account with a
setup-token only gets no usage from the poll and is done when it is listed without an error:

```sh
curl -sS "$SERVER/api/v1/overview" -H "X-API-Key: $KEY" | jq --arg id "$ID" '.accounts[]
  | select(.id == $id) | {email, plan, needsReauth, error, fetchedAt: .usage.fetchedAt}'
```

**4. Reserves and the order**, as `vibemon reserve` and `vibemon order [--kind codex]` show them on
the Mac. An order replaces the whole list and names only accounts the server holds (and `auto`, for
Claude only):

```sh
curl -sS --fail-with-body -X PUT "$SERVER/api/v1/accounts/$ID/reserve" -H "X-API-Key: $KEY" \
  -H 'Content-Type: application/json' -d '{"percent": 30}'
curl -sS --fail-with-body -X PUT "$SERVER/api/v1/order/claude" -H "X-API-Key: $KEY" \
  -H 'Content-Type: application/json' -d '{"keys": ["<id>", "auto"]}'
```

**5. Forget it on the Mac**, only now: `vibemon remove [--kind claude|codex] <email>`. For a ChatGPT
login also delete `~/.vibemon/codex/<email>/auth.json`, which `remove` keeps (a codex run in that
home would refresh the login). Then start the app again
(`launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.mxcd.vibemon.plist`).

**When a call fails, gets no answer, or you stop halfway.** An add the server received runs to its
end whatever the client does, and it can wait behind a poll for a while. Its end is in the audit
log, an `addAccount` entry; until it is there, the add may still be running: keep the Mac's
refreshers stopped and do not send it again.

```sh
curl -sS "$SERVER/api/v1/audit" -H "X-API-Key: $KEY" | jq '.items[] | select(.action == "addAccount")
  | {at, status, summary}'
```

Whether the server took the credential is what it holds, not what the call or the audit entry says:
on PostgreSQL a credential the add filed stays filed when the rest of the call fails afterwards, so
an entry that "tried to add an account" does not prove the server lacks it. Once the add has ended,
ask the server, a few seconds later (the poll publishes a new account): the account is the server's
when the overview lists its `id` with your user as `ownerId`.

```sh
ME=$(curl -sS "$SERVER/api/v1/me" -H "X-API-Key: $KEY" | jq -r .id)
curl -sS "$SERVER/api/v1/overview" -H "X-API-Key: $KEY" | jq --arg id "$ID" --arg me "$ME" \
  '[.accounts[] | select(.id == $id)] | {held: length > 0, yours: any(.ownerId == $me)}'
```

An account the server holds is the server's from that moment, whatever the call answered: go on
with steps 4 and 5. Only an add that ended without the account listed did not take it. Never post
a ChatGPT login again once the server may have refreshed it; it refuses one older than what it
holds. Stopping halfway, remove every account the server added on the Mac (step 5) before the menu
bar app or `vibemon proxy` starts again. The app must not start while an account the server took is
still in the Mac's vault: that login would have two refreshers.

**6. The history.** Each line of the Mac's `history.jsonl`
(`~/Library/Application Support/vibemon/history.jsonl`, 14 days) is one row of the server's
`usage_samples`:

| `history.jsonl` | `usage_samples` |
|---|---|
| `account`: the vault key | `account_key`: the same key, the `id` the server answered: a Claude login's account UUID, the email in lower case for a Claude account with a setup-token only, `codex:<email>` for a ChatGPT login, `key:<name>` or `codex:key:<name>` for an API key |
| `at`: RFC 3339 with the Mac's offset and up to nine fraction digits | `at`: the instant; PostgreSQL `timestamptz` (a cast; microseconds), SQLite UTC text `YYYY-MM-DD HH:MM:SS.fff+00:00`, compared as text, so never the RFC 3339 form |
| `gauges`: percent by label (`Session`, `Weekly`, model names) | `gauges`: that object as JSON text |

The primary key is `(account_key, at)`, so a second load adds nothing. The server deletes samples
older than 28 days within the hour, and its charts show the load after its next poll.

```sh
jq -r --argjson keys '["<id>", "codex:you@example.com"]' 'select(.account as $a | $keys | index($a))
  | [.account, .at, (.gauges | tojson)] | @csv' \
  "$HOME/Library/Application Support/vibemon/history.jsonl" > mac-history.csv
```

```sql
-- PostgreSQL, in psql
CREATE TEMP TABLE mac_history (account_key text, at text, gauges text);
\copy mac_history FROM 'mac-history.csv' WITH (FORMAT csv)
INSERT INTO usage_samples (account_key, at, gauges)
SELECT account_key, at::timestamptz, gauges FROM mac_history
ON CONFLICT (account_key, at) DO NOTHING;

-- SQLite, in sqlite3 on $VIBEMON_STATE/vibemon.db with the server stopped
CREATE TEMP TABLE mac_history (account_key text, at text, gauges text);
.import --csv mac-history.csv mac_history
INSERT INTO usage_samples (account_key, at, gauges)
SELECT account_key, strftime('%Y-%m-%d %H:%M:%f', at) || '+00:00', gauges FROM mac_history WHERE true
ON CONFLICT (account_key, at) DO NOTHING;
```

`TestMovingAnAccountThroughTheAPI` (`cmd/vibemon`), `TestAddClaudeLoginTakesTheCredentialsJSON` and
`TestAddCodexLoginTakesTheAuthJSON` (`internal/core`) and `TestUsageSamplesLoadedBySQL`
(`internal/repository`) hold these calls and statements.

### What has been checked, what is open

Everything below `serve`'s admission ran against local stand-ins; the dashboard, its API, the keys
and the lease tokens against an in-test IdP, on SQLite and PostgreSQL. An earlier image (the HMAC
run tokens of v0.5, a root `Dockerfile`) was built for amd64 and arm64 and run as above, read-only
with every capability dropped: it answered `/healthz`, refused a request without a token, admitted
one, and took a key over `docker exec -i`. An image built from the tree of a954ecb
also started on a volume holding a torn `runs.json` and logged the set-aside
(`TestCorruptRunsAreSetAside` and `TestOpenServeStartsFromItsState` cover it in the tests). None of
the checks that need a real upstream, a real session, a real IdP or a cluster has run yet:

| Check | Open: what settles it |
|-------|-----------------------|
| C1 a setup-token answers a login-free Claude Code | `add-token`, a lease token, one `claude -p` against `serve`; if refused, once more with `anthropic-beta: oauth-2025-04-20` appended (one line in `serveproxy.go`) |
| C2 a login from `claude auth login` in a throwaway dir is filed and refreshed by the server | the procedure above, then a request after the token's `expiresAt`: `vibemon_refresh_total{outcome="ok"}` grows and the request is answered |
| C3 chatgpt.com answers a login-free codex through a pooled login, with `response.usage` | `codex add --auth-stdin`, one codex session against `serve`; its run's totals in `runs.json` have no `unpriced` |
| C4 the move on a real usage limit | the first real limit on the server: `vibemon_account_moves_total{reason="limit"}` grows and no session saw the 429 |
| C5 extra usage is paid from the plan | an account's usage page before and after a factory's first run |
| C6 OpenCode | on a subscription expected to fail, on a key one session against `serve` |
| C7 API keys answer both harnesses; whether a codex run may move between accounts | one Anthropic and one OpenAI key: a Claude Code session, a codex session with a compaction and its model list; then one codex run moved by hand login to key and login to login |
| C8 a long session needs no path beyond the allow list | one real session per harness (tools, subagent, compaction, a wait for a person): `vibemon_proxy_refused_total{reason="path"}` stays 0, or the log names the paths to add |
| C9 Traefik passes a ten-minute stream and a 30 MiB body; the dashboard through the Ingress | the `deploy/kubernetes` manifests on a cluster |
| C10 a stream cut by a restart: what the session does, and that the count is a lower bound | restart `serve` during a long answer; read the session and the run's totals |
| C11 the 5 hour window's header names | one answer of an account whose plan has a 5 hour window |
| C12 how Claude Code and codex show the 503 `no-account` and the 429 `run-busy` | bench every account by hand, send one request; `runInflight` 1 and two codex requests at once |
| C13 a second login of the same account elsewhere is a grant of its own | the account of C2 also logged in on a laptop for three days, neither side needs a new login |
| C15 an Anthropic key without credit answers 400 with `credit balance` | seen when it happens |
| C16 a real IdP: the login, an admin by `VIBEMON_ADMIN_EMAILS`, an inference key from a Mac | a Keycloak client as in [Run it](#run-it); a sign-in, a key, `vibemon remote status` and one `claude -p` through `vibemon remote env` |
| C17 a Mac's accounts moved through the API | [Moving accounts to a server](#moving-accounts-to-a-server) with one real account of each kind |
| C18 the release workflow | the first tag `v*`: the image's tags on ghcr.io and the release's binaries |
| C19 the test prompt starts a ChatGPT login's weekly window, and the windows end up apart | an account at 0 % with no window: after its prompt (`vibemon_window_prompts_total{outcome="ok"}`) the next poll shows a reset seven days after the prompt; after two weeks the resets of the logins lie apart |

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
