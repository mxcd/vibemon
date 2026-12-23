# TODO

Known gaps, left for later on purpose. Each says what goes wrong, why it waited, and a way to fix it.

## A stale settings draft writes its whole reserve map back

From review round 2 of the usage balancing (02.12.2026), item 8.

The settings window keeps a draft of the reserves from the last state it received. Saving it
replaces every reserve with the draft's (`savePolicy`, `setReserves`), so a reserve set with
`vibemon reserve` after the window was opened, and before an unrelated order edit is saved, is undone
without a word. Separately, `cmdReserve` reads the vault before it takes the prefs lock: a
`vibemon capture` that re-keys an account in between moves its reserve to the new key, and the stale
vault then prunes the moved entry.

Why it waited: both need two writers within seconds of each other on one machine, and the outcome is
a reserve to set again, not a credential. The lock added in review round 1 already keeps two writers
from interleaving inside one write.

Fix: send only the reserves the draft changed (the page knows which inputs were touched) and merge
them under the lock; or send the reserve map the draft started from and refuse the save when the one
on disk differs. In `cmdReserve`, read the vault inside the prefs lock, holding vault.lock first as
`capture` does (vault.lock, then prefs.lock), never the other way round.

## Both caches dropped twice per request while the login stays torn

From review round 2, item 10.

`activeKey` (sessions.go) reads the keychain and `~/.claude.json` again when they name different
accounts, at most twice per request. When they disagree for good (a switch whose `~/.claude.json`
patch failed), every session request then costs three keychain and vault reads instead of one per
5 seconds.

Why it waited: it needs a failed patch, which `switchTo` reports, and costs reads, not correctness:
after the rereads the token decides, as in `moveOffLimit`.

Fix: remember the token and identity pair that stayed unsettled after its rereads, and settle on the
token at once while the keychain still holds that token.

## The refusal for a request without a session id names every account

From review round 3 of the usage balancing (02.12.2026), finding 1 (proxy.go:357).

A request without a session id runs on Claude Code's login, and since round 2 it is refused when the
login is past its reserve and not held by hand, even when other accounts could run. The refusal
reuses the text of the case where nothing can run: "every Claude account is at its limit or its
reserve". With two accounts runnable that is wrong, and with auto-switch off nothing moves the login,
so it stays wrong until a switch.

Why it waited: Claude Code 2.1.334 sends a session id on every `/v1/messages` request, so the case
needs a client that does not. The refusal itself is right (the login's reserve is hard), only its
words mislead.

Fix: give `allReservedError` a second message for this case, saying the login is at its reserve and
naming the way out (`vibemon switch`, or arming auto-switch). The alternative, sending the request on
a runnable account, would break rule 1 of the session affinity (no session id: the login) and is not
the better fix.

## A hold by hand ends only by another switch or by arming auto-switch

From review round 3, finding 3 (fleet.go:58).

A login chosen by hand runs past its reserve to its real limit. The hold ends when another switch is
recorded, when auto-switch is armed in the tray, or when auto-switch finds the account unusable. With
auto-switch off, and on Linux, where there is no tray, nothing ends it: the reserve of that login
stays soft across window resets and restarts, long after the work it was chosen for.

Why it waited: it is what a hold means as built, and it needs auto-switch off for good. A limit on the
held login already moves Claude Code off it through the proxy, which records that switch as not by
hand; only the case where nothing could be switched to keeps the hold.

Fix: end the hold in `moveOffLimit` whenever its account hits a real limit, whether or not a switch
follows (`releaseHold` under vault.lock); and a CLI way to release it without a switch, for example
`vibemon switch --release` or `vibemon hold off`.

## A switch that fails after the keychain write is not recorded

From review round 3, finding 4 (accounts.go:596).

`takeOver` records the login only when `switchTo` returns without an error. `switchTo` writes the
keychain first and then patches `~/.claude.json` and saves the vault; when one of those later steps
fails, Claude Code is already on the new account, but no record says so. The next poll sees a login
that differs from the record and notes it as made by hand, so an automatic switch then holds as if
MaPa had chosen it.

Why it waited: it needs a failed `~/.claude.json` patch or vault save right after a good keychain
write, which `switchTo` already reports as an error.

Fix: record the login (not by hand) as soon as the keychain write has gone through, also when a later
step of `switchTo` fails: let `switchTo` tell the caller whether the keychain changed, and record on
that, not on its error.

## Three paths of the login record have no test

From review round 3, finding 5 (monitor.go:371, main.go:310, monitor.go:417).

Nothing in the suite fails when `pollOnce` stops calling `noteLogin` (a login made outside vibemon
would no longer hold), when `cmdSwitch` on the account that is already active stops recording the
hold, or when `autoRotate` stops releasing a hold whose account is no longer usable.

Why it waited: round 3 allowed no more code changes; the paths work, as read and as exercised by the
reviewer's runs.

Fix: adopt `TestReview3UpgradeFirstPoll` from the review's `proofs-3/zz_review3_test.go` (a first poll
on a ledger without the record notes the login as not by hand and switches nothing) and extend it
with a second poll after a switch vibemon did not make, which must note it as by hand. Add a
`cmdSwitch` test on the active account that checks `heldByHand`, and an `autoRotate` test where the
held account turns unusable and no other can take over, which must leave the record not by hand.

## Idea: a moved session returns to its first account

From the change "sessions never move for balance" (02.12.2026).

A session moves only when its account cannot run (a limit, a bench, the reserve's budget, a dead
login) and then stays on the account it moved to. Its thinking from before the move is bound to the
first account's organization, so on the new account Claude answers without that reasoning, and it
would read it again back on the first one.

The idea: remember the account a session started on, and move it back once that account can run
again.

Trade-off: the reasoning written after the move is bound to the new account, so going back loses
that part instead, and a session limited on its first account would move twice per limit, each move
costing the prompt cache too. It pays off only for sessions that ran long on their first account and
briefly on the second. Kept simple for now: a moved session stays.

## A per-model refusal benches the whole account

From the fix round of "sessions never move for balance" (02.12.2026).

The proxy judges an account's usage numbers by the request's model, so a spent Fable window keeps
only Fable requests off the account. A 429 upstream with a per-model claim (`seven_day_opus`) still
benches the whole account (`benchAccount` has no model), so every session on it moves at its next
request, also those asking for another model, and loses its reasoning.

Why it waited: the numbers usually show the spent window before upstream refuses, and the bench is
shared with exec, whose fallback down the model list works per attempt.

Fix: give `benchEntry` the model its refusal named (from the claim, mapped with `modelFamily`), and
let `judgeAll` skip a model's bench for a request asking for another model.

## A session that uses two models flaps between two accounts

From the review of "sessions never move for balance", round 2 (02.12.2026), item 2 (sessions.go:251).

Accounts are judged by the request's model. When b's Fable window and c's Sonnet window are both
full, a session that asks for Fable and Sonnet in turn moves with every change of model: each request
finds its account unable to take that model, and each move is recorded. Proven: four requests, three
moves, each losing the reasoning bound to the account it leaves.

Why it waited: it needs two accounts with different per-model windows full at once and one session
switching models; the usual case is one full window, which the round's fix handles.

Fix: move a session for a per-model reason only when the model is the family it was placed with;
for another model, send the request on an account that can take it without recording a move, or
refuse it with the proxy's own 429 for that model.

## A session on an unlisted login moves when the login moves

From the same review, item 4 (sessions.go:351).

A session placed on the login as the last resort (nothing in the order could run) keeps that
account only while it is the login: `loginServes` only offers the active login. When the login moves
to c, the session's account a is parked, healthy and still able to run, but it is not in the pool
(the order does not name it) and no longer the login, so the session moves too.

Why it waited: it needs the last-resort case first and then a switch of the login.

Fix: judge a session's recorded account by itself (as `runsAlone` does), listed in the order or not,
before placing it afresh; offer it as the last resort for that session alone.

## A rejected account that became the login gets its stale vault token again

From the same review, item 5 (sessions.go:519).

On a 401 for a parked account, `renewRejected` refreshes it under vault.lock. When that account has
become the login meanwhile, the refresh refuses (rule 3) and the same, stale vault token is sent
once more; its 401 then moves the session, although the keychain holds a good token for that
account.

Why it waited: it needs a switch of the login to that very account between the request and its 401.

Fix: on `errBecameActive`, send the keychain's token (the active creds) for the resend instead of
the vault's.

## Upstream rejecting fresh tokens costs a refresh-token rotation per session

From the same review, item 7 (sessions.go:506).

When upstream answers 401 to every token of an account, also to freshly issued ones, each session
placed on it triggers one refresh (a rotation of its refresh token) before it moves, and the account
stays first for the next session. Proven: five sessions, five rotations.

Why it waited: it needs upstream to reject tokens the token endpoint has just issued, which a dead
login does not do (its refresh fails) and nothing seen so far does.

Fix: bench the account for a few minutes once a freshly issued token is rejected, so the next
sessions are placed elsewhere and no further rotation is spent on it.

## The "renewed meanwhile" return clears the refresh backoff

From the same review, item 8 (sessions.go:488).

`refreshForSession` returns early when the vault already holds a token other than the rejected one,
and its deferred bookkeeping deletes the account's refresh backoff as if a refresh had worked,
although none happened here.

Why it waited: the backoff it clears belongs to a refresh that failed earlier, and a newer token in
the vault means someone refreshed since; the cost is at most one early refresh attempt.

Fix: clear the backoff only after a refresh that happened in this call.

## A limit on the login for one model is ranked without the model

From the same review, item 9 (proxy.go:485).

A per-model refusal on the login goes through `moveOn`, which ranks the accounts without the
request's model. When every other account has that model's window full (or the ranking finds nothing
for another reason), nothing is switched, and the request is not replayed on an account that could
take another model, or this one.

Why it waited: the login path predates the per-model judgement, and the case needs a per-model
refusal on the login with nothing else free for that model.

Fix: pass the request's model into `moveOffLimit`'s ranking; and when the login cannot be switched,
still place the session by model and replay on that account.

## Paths of the session placement with no test

From the same review, item 10 (sessions.go:487).

Nothing fails when any of these is removed: the "renewed meanwhile" check in `refreshForSession`,
the backoff checked before a 401 refresh, the reserve in `goesOn` (`runsAlone` under prefs), the
record of a move onto the login, the model for a request without a session id and in `loginServes`,
and a held login serving its sessions.

Why it waited: the round allowed only three fixes before the merge; the paths work as read.

Fix: adopt `proofs-2/zz_r2b_test.go` from the review (ten parallel 401s on one account: one refresh,
no move) and add one test per remaining path.

## Idea: wait instead of moving when a token cannot be renewed for a passing reason

From the same review, the reviewer's follow-up.

A 401 whose refresh is held back or fails for a passing reason is resent once with the same token;
a second 401 moves the session. The same holds for `unplaceable` (sessions.go:404): an account whose
expired token waits for its refresh backoff is left. Either way the session loses its reasoning over
a token problem that may clear within minutes.

Trade-off: answering the proxy's 503 instead keeps the session on its account, and Claude Code
retries, but a token that stays bad keeps the session failing until the backoff ends (up to 30
minutes) instead of moving it on at once.

## A seventh dashboard tab does not load

From review round 1 of the live dashboard (02.12.2026).

Every open tab holds one `EventSource` on `/events`, and the dashboard is plain HTTP/1.1, where a
browser opens at most six connections per host. Six open tabs take them all: a seventh tab never
loads, and a range click in any of them waits for a connection that does not come.

Why it waited: the page held one stream per tab before the live dashboard as well; six tabs of one
local dashboard is unusual.

Fix: one tab holds the stream for all of them (a `SharedWorker`, or a `BroadcastChannel` with a
leader tab passing the fragments on), or a tab closes its stream while it is hidden
(`visibilitychange`) and reconnects with a full sync when it is shown again.

## Smaller edges of the live dashboard

From review round 1 of the live dashboard (02.12.2026), the points not taken into its fix round.

- A tab without a stream fetches `/view` after its POST; when the stream reconnects at the same
  moment, the full sync and the fetch race, and the later one wins. Both carry the saved state, so
  the race costs a second swap, not a wrong page.
- The retry delay resets when a stream opens, so a server that accepts and drops at once is retried
  every second rather than backing off. Fix: reset the delay only after the first event.
- A stream keeps the fragment ids it sent for the length of the connection, removed rows and charts
  included. A connection open for days with accounts coming and going grows that map. Fix: drop the
  ids of a section's parts when the section goes whole.
- The Codex proxy's sticky account shows one stream tick late after an idle re-pick, since the pick
  wakes nothing until its exchange starts.
- A chart cuts its range into 150 slices of two points each, plus the ends of each stretch, so a
  series broken by many gaps carries more than 300 points. Fix: count the stretch ends against the
  budget.

## Codex's review of round 6 of the server rework, deferred

From `feat/server-api-oidc`, 03.12.2026. One line each: what stays open and why it waited.

- A new login the server refreshes between its vault write and a failed SQLite commit is kept by
  the undo (by design), while the rollback restores leftover owner and share rows of a key the CLI
  removed on the server, so those users reach the new sender's login. Waited: it takes a CLI removal
  on the server (the README says to remove through the dashboard or the API), a refresh within the
  add's transaction and the sender's own failing batch. Fix: drop leftover rows outside the
  mutation's transaction (at the CLI removal, or treat rows of a key the vault does not hold as void
  when access is read), or keep a filing out of the pool until its claim commits.
- The undo leaves what an add moved besides the vault: the order and reserve a merge migrated
  (`migrateAccountKey`), a ChatGPT login's appended order entry, a lifted bench, a new home's
  directory. Waited: none of it is a credential, the account it belongs to is gone or back as it
  was, and each takes the sender's own failing batch. Fix: snapshot those prefs and fleet entries in
  the admission and put them back with the vault's.
- `cachedCharts` waits on a `sync.Mutex` without looking at the context, so a cancelled read stays
  queued behind the history read in progress. Waited: each read under the lock is bounded (10 s for
  a connection, 30 s per statement) and takes milliseconds in practice. Fix: a channel-based lock
  that selects on `ctx.Done()`, and a context check before a cache hit returns.

## The dashboard does not say that a ChatGPT login's window is held

From the spread of the weekly windows (`spread.go`, 10.12.2026).

`serve` holds a ChatGPT login whose window ran out until its planned start: the account comes last
and takes no run while another can. The dashboard shows it as any idle account at 0 %, so nothing
on the page says why it gets no work or when its window starts; only the log does ("held until
...") and `fleet.json` (`windowStart`).

Why it waited: the hold changes no number the page shows, and the field needs the whole path
(`model.PoolAccount`, the API item, the generated client, the Accounts and Overview pages, a browser
test).

Fix: a `HeldUntil` on `panelAccount` from `fleetState.windowHeld` in the server's poll, passed
through `Serve.Accounts` to the API, and a line under the account's weekly bar ("window starts
Sa 12.12. 18:59, held until then").

## A bench or a standing can land on an account filed anew

From review round 2 of the named pools (23.12.2026), finding B2.

Benches (`fleet.json` and `benchedHere`) and the standing read from an answer's headers are kept by
the account's vault key, its name. `bench` and `standingFromHeaders` check that the vault still holds
the filing that was picked, but an account removed and filed again between that check and the write
gets the old one's bench or standing. Without any race the same happens when an account is removed
just after it was benched for a usage limit and filed again before the bench ends.

Why it waited: no account outside a pool is reached; the new account sits out at most until the bench
ends. Holding `vault.lock` across the check and the write would make the answer to a client wait for
the poll, which holds that lock during its network calls. A vault that cannot be read must not stop a
bench either, else a refused account is asked again and again.

Fix: keep benches and standings by the filing id (`Account.ID`) instead of the vault key, and drop
those of an id the vault no longer holds.
