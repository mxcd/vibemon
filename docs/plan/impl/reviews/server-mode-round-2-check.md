# Fix check of `server-mode.md` after review round 2

**10 RESOLVED, 2 RESOLVED WITH A NEW DEFECT (1 MAJOR, 1 MINOR), 0 NOT RESOLVED.**

Checked 02.12.2026: `docs/plan/impl/server-mode.md` at 73bf90d (branch `plan/server-mode`). The
fixes are in `git diff 8a3f97b 73bf90d`, and the review record is section 23, "Review round 2". No
code changed since d589294 (`git diff --stat d589294 73bf90d` touches only the plan and the
reviews), so vibemon was not rebuilt.

**Run on `fsus-dev` (verified).** A scratch Go program, run with Go 1.26.8, is at
`/tmp/claude-1000/-home-mapa-github-com-govengers-holo/c4ed0780-1795-4f42-a898-99d387ad310b/scratchpad/vs-r2c/main.go`.
It checked three things:
- **The two regexes of section 10.** I ran each against the ids below (the lists come from memory)
  and printed what it strips.
  - Dated Anthropic ids, all stripped to the right row: `claude-3-opus-20240229`,
    `claude-3-5-sonnet-20240620` and `-20241022`, `claude-3-7-sonnet-20250219`,
    `claude-sonnet-4-20250514`, `claude-opus-4-1-20250805`, `claude-sonnet-4-5-20250929`,
    `claude-haiku-4-5-20251001`, `claude-opus-4-5-20251101`.
  - Dated OpenAI ids, all stripped to the right row: `gpt-4o-2024-08-06`, `gpt-4o-mini-2024-07-18`,
    `gpt-4-turbo-2024-04-09`, `o1-2024-12-17`, `o3-2025-04-16`, `o3-mini-2025-01-31`,
    `o4-mini-2025-04-16`, `gpt-4.1-2025-04-14`, `gpt-5-2025-08-07`, `gpt-5-mini-2025-08-07`,
    `gpt-5.1-2025-11-13`, `gpt-5-pro-2025-10-06`.
  - Ids that must stay as they are, and do:
    - names that end in digits: `claude-opus-5-5`, `claude-opus-4-1`, `gpt-5`, `o3`,
      `davinci-002`, `gpt-image-1`;
    - OpenAI's older 4-digit snapshots: `gpt-4-0613`, `gpt-3.5-turbo-0125`, `gpt-4-1106-preview`;
    - undated ids: `gpt-5-codex`, `gpt-5.1-codex-max`, `codex-mini-latest`,
      `claude-3-5-sonnet-latest`;
    - each vendor's date form on the other vendor's id;
    - a doubled suffix, which is stripped once.
  - Go's `$` matches only at the end of the text, so an id with a trailing newline is not stripped.
- **`url.EscapedPath()`.** It keeps `%0A` and `%0D%0A` escaped, and it escapes a space and `"`.
- **`url.Parse`.** It splits `https://h`, `https://h/`, `https://h/api/v1`, user info, a query, a
  fragment, `ftp://h` and `https://h:8443` into the parts that 7.1's check reads.

**Read:**
- vibemon's `monitor.go` (`loop` and `pollOnce`, lines 179 to 369) and `accounts.go`
  (`refreshParked` saves the vault itself, line 548).
- holo's `cmd/holo/cli.go` line 35. holo serves at the root, and no sub-path is configurable.
- Part A at 5119c23 on `plan/holo-factory`: D35 (line 192), A7.17's cost figures (lines 2436 to
  2475) and phase 2's `UpsertUsage` (line 781, `greatest(...)`).

**Not verified:**
- The prices and launch dates named in VS13-N's details below. They come from memory and are
  marked there.
- Whether holo's API refuses an unknown JSON field. The only `DisallowUnknownFields` on `main` is
  in `internal/controller/account.go` line 121.

| Finding | Verdict | Evidence |
|---------|---------|----------|
| VS13-N | RESOLVED WITH A NEW DEFECT (MAJOR) | **Round 2's sequence no longer fails.** `gpt-5-2025-08-07` is stripped to `gpt-5` and priced, so a budgeted key is no longer shut. The regexes pass every id above. `TestCost` holds the cases. C1, C3 and C7 read the answer's `model`.<br><br>**New defect:** keeping `unpriced` inside vibemon loses something holo's figures need. See VS13-N2. |
| VS10-N | RESOLVED | **A poll can no longer outlive the drain.** `monitor.stop()` runs before the drain, `loop` checks it per tick and `pollOnce` per account (9.3, lines 588 to 596). Breaking off between accounts loses nothing, because `refreshParked` and `refreshCodexAuth` save on their own. The account in progress takes at most two 20 s calls, well inside 120 s. `TestServeDrainsOnShutdown` has the three-account case. |
| V2-1 | RESOLVED | **`holo.url` is now holo's base URL without a path** (7.1 line 290, 6.2 line 175). A path, query, fragment, user info or other scheme is refused at start. `TestServeConfigErrors` covers `https://h/api/v1`, `https://h/x` and `ftp://h`, and checks that `https://h` and `https://h/` build one request path. That matters, because `url.Parse` gives `""` and `"/"` as their paths. H2 carries the three texts holo needs (22.2). |
| V2-2 | RESOLVED WITH A NEW DEFECT (MINOR) | **Release 2a no longer piles up runs.** A usage 404 is acknowledged (6.3 line 228), and `TestUsageRetriesUntilAcknowledged` covers it.<br><br>**New defect:** the 404 is taken as "release 2a" without checking, and the plan itself names the ingress 404 of a rollout. See V2-2N. |
| V2-3 | RESOLVED | **Neither half of the sequence fails any more.** An empty model, or one above 200 characters, is not recorded (10 line 625). After a 400, the call's runs go one per call, and a run whose own call answers 400 counts as refused (6.3). The poisoned run no longer blocks the others. `TestMeterSkipsWhatItCannotRead` and `TestUsageBadRequestIsolatesTheRun` cover it. |
| V2-4 | RESOLVED | **A run no longer depends on its key id.** `run.EndpointID` is stored at the first request (7.2 lines 327 and 341, 11). Usage goes by it, so a run whose key id left `server.json` in a rotation is still sent with its endpoint's key. A removed endpoint is dropped with a log line (6.3 line 240). `TestRunsSurviveARestart` has the case. |
| V2-5 | RESOLVED | **The old pair stays as long as its tokens live.** It goes once the longest `maxRunSeconds` plus one hour has passed since "Activate", at most 25 h (13.3). |
| V2-6 | RESOLVED | **`keyFile` is now read as `secretFile` is.** It is trimmed, and an empty value or mode `o+r` is refused at start (7.1 lines 291 and 301). `TestServeConfigErrors` covers empty, `o+r` and a trailing newline. |
| V2-7 | RESOLVED | **The reason is now stated in full.** 8.2 step 2 says the rule makes no move safe. C7 moves a codex run by hand from a login to a key and between two logins. If the move between logins is refused, a codex run moves on no limit at all (V10). |
| V2-8 | RESOLVED | **Each package now asserts only rows it can build.** Package 3 asserts rows 1 to 7, 9 to 12, and 14 with its stub; none of them needs `runs.go`. Package 4 adds rows 8 (the test sets the list) and 13 (16, and 18 lines 1069 and 1070). |
| V2-9 | RESOLVED | **The bench reason now names a verb the image can run:** `login rejected: vibemon codex add --auth-stdin <email>` (8.3 line 472). The prefix `login rejected` stays, so the lift in `adoptCodexAuth` still matches. `TestServeDeadLoginIsBenchedAndTheRunMoves` asserts it. |
| V2-10 | RESOLVED | **A path can no longer write a line into the log.** A row 11 refusal logs `r.URL.EscapedPath()`, cut at 200 bytes (8.1 line 397, 13.5). Verified above: `%0A` and `%0D%0A` stay escaped. `TestServeLogsCarryNoSecret` covers `%0A` and the cut. |

## VS13-N2 MAJOR: an unpriced model's upper bound reaches holo's figures unmarked and stays there

**Where:** section 10, lines 653 to 659. An unpriced model is counted at the highest price of its
vendor's table, per column. "The flag stays in vibemon: holo's `VibemonUsageEntry` has no field for
it, and its cost is an upper bound either way."

**What holo's figures need.** D35 says "every figure is measured, none typed in". A7.17 sums
`cost_list_micro_usd` and `cost_billed_micro_usd` per ticket. It builds the cost estimate from the
median and the 80th percentile of a reference class of finished tickets, and records an error
ratio per ticket. Where A7.17 cannot measure a figure (a merge), it stores "not measured" and keeps
it out, so that no wrong figure enters a class.

An upper bound is not a measurement. holo cannot tell it from one, because the flag lives only in
`runs.json` (deleted 10 minutes after the run is acknowledged), in one log line, and in a counter
labelled only by `harness`. phase 2's `UpsertUsage` keeps `greatest(...)` per worker, model, kind
and billing, so the inflated figure stays even after `pricesFile` prices the model.

**How large and how often** (prices and dates from memory, not verified here):
- **The size.** A per-column maximum over a table filled "from the two vendors' price pages" takes
  the dearest row of each column.
  - OpenAI: `o1-pro` at $150/$600 per million tokens, against $1.25/$10 for `gpt-5-codex`, so 60
    to 120 times.
  - Anthropic: Opus 4.1 at $15/$75 against Haiku 4.5 at $1/$5, so 15 times.
- **The frequency.** OpenAI has shipped codex models in ChatGPT before the API price page listed
  them (`gpt-5.1-codex-max`, November 2025: "API access coming soon"). The plan says "no price is
  written from memory", so the implementer cannot price such a model. Every codex run on a ChatGPT
  login then reports a 60 to 120 times cost as `list` until the page lists it. That can be weeks,
  long enough to set the cost class of a whole complexity.

**What happens:**
1. chatgpt.com answers `gpt-5.1-codex-max`, and the table has no row for it.
2. Every codex run reports `costMicroUsd` at the OpenAI maximum.
3. holo stores it as a measured `list` cost. The ticket's sum, the class median, the 80th
   percentile and the error ratio all take it in, and holo keeps the larger total for good.

**Smallest fix:**
- **Ask H3 to holo:**
  - `VibemonUsageEntry` gains an optional `unpriced bool`, stored on `worker_usage`.
  - A ticket with an unpriced entry shows its cost as "upper bound" and stays out of the cost
    reference class and the cost error ratio, as an unmeasured merge does.
- **In vibemon:** send `unpriced` on each entry once holo's release has it. Until then, leave the
  field out, since it is unverified whether holo refuses an unknown field (6.3's 400 would then
  refuse every run).
- **One more line in section 10:** state that a dated row the price page lists separately is
  copied as its own row. OpenAI priced `gpt-4o-2024-05-13` above `gpt-4o`, and stripping would
  price it as `gpt-4o`, silently and without the flag.

The budget side of the decision is sound. A key account's `spend` closes early rather than never,
and API models are on the price page when a key can call them.

## V2-2N MINOR: a 404 from the ingress during a rollout of holo acknowledges ended runs' last totals, which are then lost

**Where:** 6.3 line 228: "404: holo before its release 2b ... the call's runs count as
acknowledged". The plan's own reason for keeping `/readyz` free of holo (6.2, section 23 VS1) is
"a 404 of the ingress during a rollout of holo".

**What happens:**
1. holo rolls out, and the ingress answers 404 for a minute.
2. A run that ended sends its last report in that minute (6.3 "last report") and gets the 404.
3. It counts as acknowledged and is deleted 10 minutes later (retention, row 2).
4. holo keeps the totals of the push before, so the run's last up to 60 s of usage never arrive.

Runs that are still live lose nothing, because their next push sends the whole totals again.

**Smallest fix:** treat a usage 404 as "before 2b" only while the same endpoint's last grants read
answered 200 (holo is there, the route is not). Otherwise it is "any other status" and goes again
in 60 s. Add the case (grants 404 and usage 404: kept and sent again) to
`TestUsageRetriesUntilAcknowledged`.
