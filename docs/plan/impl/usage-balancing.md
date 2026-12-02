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

Exception: the account Claude Code was switched to by hand (the monitor's `held`) stays until its
real limit, not its budget. MaPa working on a reserve account himself is the reserve's purpose.

`migrateAccountKey` moves a reserve entry with its key. An entry whose account left the vault is
dropped the next time a reserve is saved (`vibemon reserve`, the settings window): `savePrefs` is
called from many places and never reads the vault, so it does not prune.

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
gap. `codexPool(current)` takes the sticky key for rank's `Current` and lists the accounts in the
order of the pass at exec's ceiling, the ones only the uncapped pass admits after them, so the proxy
and exec agree on the order wherever the auto slot puts the accounts. The uncapped pass has a budget
too, `min(+Inf, 100 - reserve)`, so an account at 100% is no longer a last resort even without a
reserve; upstream would refuse it anyway.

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
- The request's model when the proxy picks (existing gap), per-session stickiness.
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

## Commits

1. `refactor(pace)`: `spentGauge` and the window judgement into `pace.go`, no behaviour change
2. `feat(pace)`: pace of a window and of an account, `Gauge.WindowSeconds` from Codex
3. `feat(prefs)`: reserve per account, budget in `rank`, `vibemon reserve`
4. `feat(order)`: the auto slot ranks by pace, for Codex too, empty order is auto
5. `feat(monitor)`: the active account stays within the margin, dwell between balance switches
6. `feat(codexproxy)`: re-pick by pace after an idle gap, reserve is never last resort
7. `feat(settings)`: reserve inputs, pace in pick, reserve marker
8. `docs`: README, CLAUDE.md

As built, the settings page's Codex `AUTO` row and the slot's hint texts landed with commit 4 (the
page would otherwise have listed Codex accounts under the Claude slot in between), and two small
commits follow the docs: `pick` prints the pace on skipped rows too, and a shadowed variable in the
monitor is renamed.
