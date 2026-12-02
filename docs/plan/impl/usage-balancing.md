# Usage balancing: pace the accounts instead of draining them one by one

Order from MaPa, 02.12.2026: vibemon draws usage from the accounts more equally. Each account
reaches its limit just before the window that binds it resets (5 h for accounts with a session
window, the week for Ultra, which has none). Some accounts always keep usage back for the phone or
for coworkers. One balancing for the Claude accounts, a separate one for the Codex accounts.

## What is wrong today

The auto slot sorts by soonest weekly reset and drains one account to 100% before the next. One
account is hammered while the rest sit idle, a session window is ignored when ordering, the phone
and shared accounts can only be parked as "reserves used last" (their unused quota is lost at the
reset), and a Codex order has no auto slot at all.

## The pace of an account

One pure function, shared by both kinds (`pace.go`, table-driven tests in `pace_test.go`).

For one window (a `Gauge` with its length):

    budget   = min(ceiling, 100 - reserve)             percent the pool may use
    headroom = budget - used                           <= 0: spent for the pool
    left     = clamp((reset - now) / length, 1/500, 1) share of the window still ahead
    pace     = (headroom / budget) / left

`pace` is how many times its even rate the window has to be driven from now on to end exactly at
its budget at the reset. 1 is on schedule, above 1 is behind (quota is about to be lost, use it),
below 1 is ahead (leave it alone). As the reset comes closer with headroom left, pace grows without
bound, so the account whose window closes next is drained first by itself; far from any reset the
accounts are kept level. A window without a reset, or whose reset is past (cached numbers predate
it), is fresh: used 0, left 1, pace 1.

The pace of an account is the **lowest** pace of its gating windows: the tightest window decides.
Gating windows are the ones `spentGauge` judges today: session (only while it is live), weekly, and
the per-model window when it scopes the model about to run (or no model is named). An account whose
session is ahead of its 5 h schedule waits even if its week is behind, so a session-limited account
is spread over its 5 h and ends at the budget at the session reset; an Ultra account is spread over
its week.

Window length: 5 h for a session, 7 days for a week, unless the gauge carries its own
(`Gauge.WindowSeconds`, set from Codex's `limit_window_seconds`; omitted from JSON when 0).

`spentGauge` moves into the same file and judges against `budget` instead of the bare ceiling, so
there is one definition of "spent". Its reason names the reserve when the reserve is what stopped
the account: `Weekly at 76% (25% kept in reserve)`.

## Reserve

`prefs.Reserve map[string]float64` (`"reserve"` in prefs.json), vault key to percent points kept
back, 0 to 90, on every gating window of that account. The pool never takes an account past
`100 - reserve`. Usage by others on that account (phone, coworkers) counts as used, so the pool's
share shrinks by itself when they use it and grows when they do not. The reserve is hard: when every
budget is spent the pool has no account (as today when all are benched); it does not dip into
reserves.

On the Claude proxy (review round 1, Riker's decision): when no account can be placed and the login
the request would fall back to is over its budget and not held by hand, the proxy answers itself
with a 429 in Anthropic's error shape (`{"type":"error","error":{"type":"rate_limit_error",
"message":...}}`) whose message says that every account is at its limit or its reserve and when
the first one comes back (`dd.MM.yyyy HH:mm`), and posts the same panel notice (at most once a
minute). It carries the headers of a real usage refusal, so Claude Code shows it rather than
retrying a throttle: `anthropic-ratelimit-unified-status: rejected`, `-reset` (unix seconds of the
first return) and `-representative-claim` (`five_hour` or `seven_day`, the window that comes back
first), and no `Retry-After` (review round 2: the first version had none of these and a
`Retry-After` of days). It goes straight to the client, so the proxy never benches on it. A request
without a session id runs on the login and is judged by the login itself, listed in the order or
not: over its budget and not held by hand, it gets the same answer even when other accounts could
run (review round 2: it was refused only with nothing runnable, and a login missing from the order
was never seen as over its reserve). The same answer goes back when the replay after a limit finds
only the login left, held back by its reserve, instead of the refused account's 429 (review round
2). No reserve involved (the accounts simply at 100%): the request goes upstream as before and
its 429 passes through. A login held by hand runs to its real limit.

Exception: the account Claude Code was switched to by hand stays until its real limit, not its
budget. MaPa working on a reserve account himself is the reserve's purpose. The hold is recorded in
`fleet.json` (`loginRecord`: account, by hand or not, since when), written by every switch:
`vibemon switch`, the panel and the tray by hand, `takeOver` (auto-switch, a limit) not, a login
vibemon did not make by hand once a poll sees it (`noteLogin`); arming auto-switch releases it. The
monitor and the proxy, in the app or a separate process, read it there (review round 2: it lived in
the app's memory, was known only after the next poll, was lost at a restart and never reached a
separate `vibemon proxy`).

`migrateAccountKey` moves a reserve entry with its key. An entry whose account left the vault is
dropped the next time a reserve is saved (`vibemon reserve`, the settings window): `savePrefs` is
called from many places and never reads the vault, so it does not prune. Every prefs.json writer goes
through `updatePrefs`, a read-modify-write under one flock, and sets only what it owns; the settings
save reads the vault itself and saves nothing when it cannot (review round 1: a failed read pruned
every reserve, and a CLI change could be lost to a concurrent settings save).

## The auto slot ranks by pace

`rankAccounts` keeps its shape (named before the slot first, the slot's pool, named after the slot
last). The pool is sorted by pace, highest first; ties by the sooner reset of the binding window,
then by key. Accounts named in the list keep their list position; the reserve still caps them.

`auto` is now valid in a Codex order too (`ofKind` keeps it for both kinds). An empty order of
either kind means `["auto"]`: every account, balanced. That replaces "alphabetical" as the default.

Consequences, decided while building it:

- A project list is one list for both kinds, and the settings page offers its slot for the Claude
  accounts. Its `auto` therefore stays Claude's: a Codex run reads only the ChatGPT accounts a
  project list names (else the global Codex order applies, as before). Reading it for Codex too
  would widen a project that names one ChatGPT account to all of them.
- `vibemon codex add` appends a new account only to an explicit Codex list. An empty list or one
  holding `auto` already holds it, balanced; appending would turn the default into a one-account
  list, or put the account after the slot as a reserve.
- The settings page shows an empty default list as `AUTO` alone, which is what it means now.

### Staying put (Claude)

Superseded on 02.12.2026: the login is never switched for balance any more, see "02.12.2026:
sessions never move for balance" below. What follows is the first version.

Every switch of the active login costs the prompt cache of every running session, so the ranking
must not follow each percent.

- `pickOptions.Current` names the account in use. Inside the auto pool it stays first while it is
  runnable and `best.pace <= current.pace * switchMargin` (`switchMargin = 1.25`).
- Balance switches by `autoRotate` are at least `balanceDwell = 15 * time.Minute` apart. Leaving an
  account that is no longer usable keeps the existing 5 min cooldown, and the proxy's move on a 429
  is immediate as before.
- A switch target with less than `minSwitchHeadroom = 2` points left on a gating window is not
  worth a switch: it is only taken when the current account is unusable.

`monitor.pollOnce` and `moveOffLimit` pass the active account as `Current`. `exec` and `pick` pass
none: a headless turn takes the highest pace (a resumed session keeps whatever account logic exec
has today).

### Staying put (Codex): never mid-conversation

Whether chatgpt.com accepts a conversation's encrypted reasoning items from another account is
unverified, so the Codex proxy must not move a running conversation for balance.

- The sticky account stays while requests keep coming. A limit or a dead login moves it as today.
- When the proxy has been idle for `codexIdleRepick = 10 * time.Minute` (no request since), the
  next request re-picks by pace with the same `switchMargin` in favour of the sticky account.
- `codexPool` passes the budget (reserve) through, so `Spent` means over budget; the last-resort
  use of spent accounts stays for accounts over exec's ceiling but never for an account over its
  reserve budget. The proxy answers 503 as today when nothing else is left.
- `exec --kind codex` is one turn per run: it takes the highest pace, no stickiness.

As built: "idle" is nothing in flight, a stream counting until the ReverseProxy closes its body,
and the last exchange over for `codexIdleRepick`, rather than only the time since the last request
arrived: a reasoning stream that runs for minutes followed by a tool call would otherwise read as a
gap. An exchange counts from the moment it picks its account, and the idle decision is taken in the
same step under `p.mu` (`claim`), so of two requests after a gap the first to pick re-picks and the
second follows it (review round 1: deciding at arrival let a request still sending its body re-pick
after another had gone out on the old account). `codexPool(current)` takes the sticky key for rank's `Current` and lists the accounts in the
order of the pass at exec's ceiling, the ones only the uncapped pass admits after them, so the proxy
and exec agree on the order wherever the auto slot puts the accounts. The uncapped pass has a budget
too, `min(+Inf, 100 - reserve)`, so an account at 100% is no longer a last resort even without a
reserve; upstream would refuse it anyway.

## Session affinity on the Claude proxy

Scope addition from MaPa, 02.12.2026: one Claude Code session stays on one account as long as
possible. Every `/v1/messages` request of Claude Code 2.1.334 carries `x-claude-code-session-id:
<uuid>` (seen against a capture server; the body's `metadata.user_id` holds the same id, the header
is what the proxy reads). Today every request leaves with the active login's token, so one switch
moves every session at once and each loses its prompt cache.

1. The proxy keeps `session id -> account key` (`sessionBook`). A session's first request is
   assigned an account, later ones use it. A request without the header goes out as the active
   login, as today, and so does one whose id is longer than 128 bytes or not printable ASCII: the
   header comes from the client and ends up in memory and on disk (review round 1).
2. Assignment (`assignSession`): `rank` with the switch pick's options (own login, budget with the
   reserve), no `Current`. Accounts named in the list are taken strictly in list order: one named
   ahead of the auto slot first, one named after it only when the slot's accounts and everything
   before cannot run, and an explicit list without the slot is a priority list, never a pool. The
   spread is among the accounts the auto slot placed (`candidate.Pooled`): of the leading run whose
   pace is within `switchMargin` of the first one's, the one with the fewest sessions seen in the
   last `sessionIdleRepick` wins, then rank order. That spreads parallel sessions before the usage
   numbers have moved. (Review round 1: the first version spread across named accounts too.)
3. A session leaves its account only when (a) the account is refused with a usage limit (bench
   plus replay as today, now re-assigning this session; the account's other sessions follow on
   their own next request), (b) the account is no longer runnable for the pool: benched, needs a
   login or over its budget (the reserve is hard, so a running session does move at the budget),
   or (c) (dropped on 02.12.2026, see below) the session was idle for `sessionIdleRepick = 60 * time.Minute` (the prompt cache is gone
   by then, the extended TTL is 1 h): the next request re-assigns by rule 2 with the margin in
   favour of the old account. A 401 on a parked account's token re-assigns the request once, the way
   a limit does, without a bench.
4. Tokens: the active account's comes from the keychain exactly as today (`activeCreds`, CLAUDE.md
   rule 3, never refreshed by vibemon). Any other account's comes from the vault, refreshed through
   the parked path (`refreshParked`) under `vault.lock` when about to expire, as `takeOver` does
   before a switch, and only after checking under that lock that it is still parked. The proxy never
   writes the Claude Code keychain item for a session's sake. Which account is active is re-read
   per request through the existing 5 s cache: a `vibemon switch` or auto-switch can make a
   session's account the active one or park it. A refresh that fails for a passing reason (429, 5xx,
   the network) is not tried again before the same backoff the monitor's polls use (`backoffs`:
   Retry-After honoured, else doubling from 2 to 30 minutes); the unexpired token goes out meanwhile,
   an expired one keeps the account from being placed until then. A 400, 401 or 403 from the token
   endpoint flags `NeedsReauth` through `refreshParked`, a 429 or 5xx never does (review round 1).
   The backoff is checked again and the result recorded while `vault.lock` is held, so a burst on
   one account asks the token endpoint once, and a refresh that works clears it (review round 2).
   Whether the account is still parked is decided from one keychain read under the lock; when that
   read fails, or the login is one the vault does not hold, nothing is refreshed. A read a switch
   may have torn is taken again before the session path matches it (`activeKey`): the token held by
   one account while ~/.claude.json names another, or a token the vault does not hold, checked once
   against a fresh view; still torn after two rereads, the token decides.
5. The keychain login is switched by a limit only when the refused account is the active one
   (`moveOn`, as today: sessions off the proxy and requests without a session id depend on it). A
   limit on any other account benches it and re-assigns. Whether the refused account is the login
   is decided when the limit comes back, under `vault.lock` (`loginNow`), not when the request left:
   it may have become the login meanwhile (review round 1).
6. Assignments survive a restart in `stateDir()/sessions.json`, written when an assignment changes
   and when a session's "last seen" has moved `sessionSeenWrite = 10 * time.Minute` past what was
   written, never on every request; entries not seen for 24 h are dropped (30 days since 02.12.2026). After a restart the
   stored "last seen" holds (review round 1: the first version restarted it, which made every
   remembered session live for an hour, and dropped a session running for a day without any other
   change).
7. An account that served a proxied session within the last `activePollInterval` is polled like the
   active one, not on the 20 min parked interval: its numbers move and drive pace and budget.
   `monitor.penalise` backoff holds as for any poll. When the app's own proxy did not start (a
   separate `vibemon proxy` holds the port), the monitor reads that proxy's `sessions.json` for the
   counts and the fast poll, allowing for the up to `sessionSeenWrite` its Seen lags (review round 1).
8. (Superseded on 02.12.2026, see below.) `autoRotate` stays as planned; it now matters for sessions off the proxy and for requests
   without a session id. A switch by hand no longer moves a session on the proxy: it keeps its
   account, and the switch notice says so.
9. Codex proxy: unchanged (idle re-pick). A comparable Codex session header is a follow-up, not
   built.

The vault, prefs and fleet the session path assigns from are read at most every 5 s (`poolView`,
the same short cache the keychain read uses, made generic: `ttlCache`). The panel and the
dashboard show the sessions an account served in the last hour beside its turns.

Settings decisions (MaPa, 02.12.2026): which accounts keep a reserve is chosen in the settings
window, nothing is preset. The reserve input per account row (Claude and Codex) is off until its
toggle is ticked, which sets 25; the number can then be changed.

## 02.12.2026: sessions never move for balance

MaPa got "Claude can't use thinking from another organization" in a running session right after the
install re-placed it. Thinking blocks of Fable 5.2, Mythos 5.2, Sonnet 5.5 and Haiku 5.5 work only
in the organization that produced them; on another one the API drops them without an error and
Claude answers without that reasoning, and back on the original they are read again
(https://platform.claude.com/docs/en/build-with-claude/preserved-thinking). Each of MaPa's Claude
accounts is its own organization. So an account change costs a session its reasoning, not only its
prompt cache, and the premise of the idle re-pick ("the cache is gone after an hour anyway") was
wrong. Balancing now decides where new work starts, never where running work goes.

- Sessions: no idle re-pick. A session keeps its account for as long as that account is runnable,
  however long it was silent. One that had to move (a limit, a bench, its reserve's budget, a dead
  login) stays on the new account; returning to the first one is an idea in `TODO.md`.
  `sessionIdleRepick` became `sessionLoadWindow` (still 60 min), which only counts load for the
  spread of new sessions and the panel's counts.
- `sessionForget` is 30 days instead of 24 h, so a session resumed days later lands on its account
  again. An entry is about 130 bytes, a write (marshal, fsync, rename) about 4 ms at a few hundred
  entries and 8 ms at 10000; a busy month is a few thousand. `sessionBookCap = 10000` drops the
  least recently seen beyond that, against a client that invents ids.
- `autoRotate`: no balance switch of the login. With auto-switch armed the login is left only when
  it is not usable (a limit, a bench, a dead login, over its budget and not held by hand), then for
  the first account in the ranking as before, at most once per `autoSwitchCooldown`. The pace margin
  for the login and `balanceDwell` are gone, and the monitor and `moveOffLimit` no longer pass the
  login as `Current`. Three of MaPa's nine running sessions were off the proxy and followed the
  login, so each balance switch took their reasoning. Review round 1's MINOR at monitor.go:404
  ("consider leaving the login where it is unless it cannot go on") was right.
- `stayPut` and `switchMargin` stay for the Codex proxy's idle re-pick and the spread of new
  sessions. The Codex proxy is unchanged (`codexIdleRepick`).
- The tray item reads "Auto-switch when the account runs out"; README, CLAUDE.md, the settings hint,
  the switch notices and `vibemon proxy`'s help no longer promise a balance switch or a 60 min rule.
- Consequence, spelled out in the README: the login no longer returns to an account listed ahead of
  it once that one can run again, and after a limit it can land on an account listed after the slot
  and stay there until that one is spent; a reserve on such an account makes the login leave it at
  its budget.

Review of this change, round 1 (REJECT, 1 MAJOR, 8 MINOR), fixed in its own commits, each closing a
path that still moved a session or the login while its account could run:

- The login's keychain token, expired while Claude Code sat idle, got 401 at the usage poll and
  flagged the login account as needing a new login, which moved every session on it. An expired
  keychain token is not polled now, and a 401 flags the active account only while the token it went
  out with is still the keychain's and has not expired (`usageFor`, `activeLoginDead`). Rule 3
  stands: vibemon never refreshes that token.
- Auto-switch judges the login by itself, listed in the order or not (`runsAlone`); "not ranked" is
  not "cannot go on". The ranking only says where to go.
- A 401 on a parked token gets that account one refresh under `vault.lock` (the guarded path with its
  backoff) and a resend on it, with the new token or, when none comes of the refresh (held back,
  failed), the same one, since a 401 can pass. The session moves only when the refresh finds the login
  dead (400, 401 or 403 from the token endpoint) or the resend is rejected too.
- A session that has an account never goes out on another one unrecorded: when the vault or the
  keychain cannot be read it gets the proxy's 503 (retryable, no bench, no move); with nothing in the
  pool to place it on it runs on the login, which is recorded like any move and kept while the login
  can serve (`loginServes`).
- The proxy reads the request's model from the kept body and judges accounts by it, so a full
  per-model window stops only the requests for that model. A model it does not know is judged as
  before. A per-model refusal upstream still benches the whole account (`TODO.md`).
- The cap of the session book stays as built.

## Surfaces

- `candidate.Pace` (`"pace"` in `pick --json`, 2 decimals), `vibemon pick` prints it per row.
- CLI: `vibemon reserve` lists the reserves; `vibemon reserve <email> <percent> [--kind claude|codex]`
  sets one (0 removes it). Same email lookup as the other commands (`findByEmail`).
- Settings window: a small percent input per account row in both default order lists ("keep N %");
  the hint texts say what the auto slot does now. Panel and dashboard: the weekly and session bars
  show the reserve as a marker when one is set. Keep it small; no new screens.
- README and CLAUDE.md: the auto slot, the reserve, the Codex idle re-pick. The old "soonest weekly
  reset first" wording goes everywhere it stands.

## Not in scope

- A reserve per window or one that shrinks toward the reset.
- Weighting accounts by plan size (percent of an Ultra week is more tokens than of a Max week): pace
  is relative to each account's own budget, which is what "saturate before its reset" asks for.
- Per-session stickiness for Codex. (The request's model when the proxy picks was a gap until the
  review of session-stays-put; the proxy now reads it, see the 02.12.2026 section.)
- `just install`, prefs changes on MaPa's machine: Riker does those after the merge.

## Tests

Table-driven for `pace` (fresh, on schedule, behind, ahead, near reset, past reset, no reset,
reserve, ceiling below reserve budget, Codex window length, session tighter than week and the
reverse), `rankAccounts` (pool by pace, ties, named entries untouched, Codex auto slot, empty order),
hysteresis (stays within the margin, moves past it, unusable current, min headroom), reserve as
spent with its reason, held account past its budget, Codex idle re-pick (no re-pick while busy,
re-pick after idle, 503 with only reserve-spent accounts), prefs round trip and key migration,
`pick --json` field. Existing tests that assert the soonest-reset order are rewritten to the new
rule, not deleted. `just check` green with `-race`.

Session affinity: `assignSession` table-driven (spread, margin, named priority, idle old account);
a session keeps its account across requests while another account's pace rises; two new sessions
spread over two equal accounts; a limit on a non-active account re-assigns without touching the
keychain; a limit on the active account still switches the login; an account at its reserve
budget moves the session on the next request; idle re-pick after 60 min and not before; a request
without the header uses the active login; assignments reload after a restart and drop after 24 h;
a session whose account became active reads the keychain token, not the vault's.

## Commits

1. `refactor(pace)`: `spentGauge` and the window judgement into `pace.go`, no behaviour change
2. `feat(pace)`: pace of a window and of an account, `Gauge.WindowSeconds` from Codex
3. `feat(prefs)`: reserve per account, budget in `rank`, `vibemon reserve`
4. `feat(order)`: the auto slot ranks by pace, for Codex too, empty order is auto
5. `feat(monitor)`: the active account stays within the margin, dwell between balance switches
6. `feat(codexproxy)`: re-pick by pace after an idle gap, reserve is never last resort
7. `feat(settings)`: reserve inputs, pace in pick, reserve marker
8. `docs`: README, CLAUDE.md

Session affinity was added after commit 8 had landed, so it follows the docs instead of coming
between commits 6 and 7:

9. `docs(plan)`: session affinity on the Claude proxy
10. `refactor(proxy)`: one short-lived cache type for the keychain read
11. `feat(proxy)`: session affinity on the Claude proxy
12. `feat(monitor)`: accounts serving sessions are polled like the active one, session counts
13. `feat(settings)`: a reserve is off until ticked, then 25
14. `docs`: session affinity, its credential rules

Review round 1 (REJECT, 4 MAJOR, 11 MINOR) was fixed in its own commits after these: the spread
among the slot's accounts only, the hard reserve on the Claude proxy, the refresh backoff, the guard
tests with one keychain read and torn reads read again, the persisted last-seen time, the session id
check, the login re-checked on a limit, the Codex idle decision taken at the pick, one locked prefs
writer, the ceiling range, and the separate proxy's book read by the monitor. The balance switches of
the login stay as built (Riker's decision).

Review round 2 (APPROVE, 10 MINOR) was fixed in its own commits after round 1's: one refresh per
burst and a backoff a success clears, the proxy's own 429 shaped as a usage refusal, the login judged
itself for its reserve (with or without a session id, listed or not), the reserve refusal after a
replay, the hold recorded in `fleet.json`, the flaky Codex idle test, and tests for the two
mutations that survived. Items 8 (a stale settings draft, the vault read before the prefs lock) and
10 (both caches dropped while the login stays torn) are in `TODO.md`.

As built, the settings page's Codex `AUTO` row and the slot's hint texts landed with commit 4 (the
page would otherwise have listed Codex accounts under the Claude slot in between), and two small
commits follow the docs: `pick` prints the pace on skipped rows too, and a shadowed variable in the
monitor is renamed.
