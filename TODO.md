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
