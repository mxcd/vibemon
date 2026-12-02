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
