# Dashboard live: reserves in the charts, a range switch, fragments over SSE

Order from MaPa, 02.12.2026, for the dashboard on `127.0.0.1:6660` (`web.go`, `web/index.html`):
show the per-account reserve ("keep") in the charts, switch the chart range from a visible control,
and make the page live off the auth proxy in the same process. "Livewire" in the order stands for
server-rendered fragments pushed over a live connection; Livewire itself is a Laravel library and
cannot run in this Go binary, so the page does it with Server-Sent Events, a few lines of plain JS
and htmx for the forms it already uses. No npm, no build step, nothing from a CDN.

## 1. The reserve and the schedule in the charts

Each chart (one account, one gauge) gets, besides the usage line:

- **Budget**: one source of truth with the pool that account belongs to. A window's budget is
  `budget(ceiling, reserve)` from `pace.go`, with the ceiling of the pool the account is in where
  the dashboard runs (`poolPick`, the one place a pool's options are chosen): 100 for Claude
  (`switchPick`, the auth proxy and auto-switch), exec's 90 for Codex (`codexPick`, the Codex
  proxy), and 100 for either kind under `vibemon serve` (`serverPick`, which `runs.go` ranks with;
  fix round 2: serve shows this dashboard, and its Codex charts said spent at 91 %). Fix round 1 (review MAJOR): the first build drew every chart
  against 100, so a Codex week at 91 % read "over schedule" where the Codex pool called it spent.
- **The reserve** (`keep 25%`, written like every other percentage on the page): the band above
  `100 - reserve` shaded as kept back, with its line; the 80 % and 95 % severity lines are not drawn
  inside that band. The label sits in the band's top-left corner, clear of the line, drawn after
  the usage lines with a halo in the card's colour so a line crossing it does not hide it; a band
  too thin for it (under about 20 %) puts it under the line instead. The reserve is the current
  setting drawn over the whole range; its history is not recorded. It applies to the gating windows
  (session, weekly, the Claude per-model window), as `spentGauge` applies it; Codex's per-model
  limits (`Extra`) never gate and get none.
- **Where the pool stops**, when the ceiling rather than the reserve sets the budget (a Codex
  account without a reserve, or with one under 10 %): a plain line at the ceiling labelled "pool
  stops at 90%", no band. Neither a reserve nor a ceiling under 100: no line. Its label takes the
  first place at or under the line whose text no drawn line runs through (fix round 2: at 90 % it
  sat on the dashed 80 % line).
- **Schedule line**, thin and dashed: from 0 % at the current window's start (`reset - length`) to
  the budget at the reset, clipped to the visible range. Length: 5 h for a session, 7 days for a
  week or a Claude per-model window, `Gauge.WindowSeconds` when the API names one; an `Extra`
  gauge without one has no schedule. No reset known (or a reset already past): no line.
- **Pace** beside the chart title, the window's own `pace` from `pace.go` against that budget:
  above the schedule line is "over schedule" (pace below 1), below it "under schedule" (pace above
  1), within 5 % of 1 "on schedule", at or under 0 "budget spent". The label is neutral: being over
  or under schedule is not a warning by itself, the usage level carries the colours; its title says
  what pace is in one sentence. Pace shows in the charts only, not in the table.

A chart is drawn as of the last poll (`panelState.UpdatedAt`), not the wall clock: the x axis ends
there, the schedule and the pace are taken there. That makes a chart a pure function of the state,
the history and the prefs, which is what lets the stream send it only when it changed.

## 2. The range switch

A segmented control above the charts: 1h, 6h, 12h, 24h, 3d, 7d, 14d (history keeps 14 days),
buttons with `aria-pressed`, saved as `webPrefs.Range` through `updatePrefs` by `POST /range`,
which sets only the range (the column form no longer carries it and keeps it). Ticks per range:

| range | tick step | label |
|---|---|---|
| 1h | 10 min | `HH:mm` |
| 6h | 1 h | `HH:mm` |
| 12h | 2 h | `HH:mm`, midnight as `dd.MM.` |
| 24h | 4 h | `HH:mm`, midnight as `dd.MM.` |
| 3d | 12 h | `HH:mm`, midnight as `dd.MM.` |
| 7d | 1 day | `dd.MM.` |
| 14d | 2 days | `dd.MM.` |

Marks sit on the wall clock, built with `time.Date` (00:00, 04:00, 08:00 local), so a DST day's
marks read like any other day's. A wall time the change skips gets no mark; one it repeats gets a
mark at each instant when the step is an hour or less, and at its first otherwise; a mark not after
the one before it is dropped. Fix round 1 stepped in elapsed time from midnight, which fixed the
hourly marks (two "03:00" on one x on 28.03.2027, a missing 02:00 on 25.10.2026) but put the 2 h,
4 h and 12 h steps on odd hours after the change and the day's last mark an hour from the next
date; fix round 2 went back to the wall clock with the rules above, tested for every step on both
nights.

**Downsampling**: at most 300 points per chart. The range is cut into 150 time buckets; each keeps
its lowest and its highest sample in time order, so a reset's drop survives, and the newest sample
is always kept for the end marker. A gap of more than 45 minutes between samples (the monitor was
not running) breaks the line instead of drawing a diagonal across it; a sample alone between two
gaps is drawn as a dot.

## 3. The live page

### Fragment model

Every render is a list of sections, each with a stable element id:

| section | id | parts |
|---|---|---|
| poll stamp | `stamp` | none |
| Columns and Charts menus | `menus` | none |
| notice | `notice` | none |
| accounts table | `accounts` | one per account row, `row-<hash>` |
| sessions | `sessions` | none |
| charts, with the range switch | `charts` | one per chart, `chart-<hash>` |

A section with parts is compared by its skeleton: its HTML with each part's HTML cut out, so any
change outside the parts (a column, an account, a chart or the range came or went, a heading) sends
the section whole, and nothing has to list what the parts depend on. The ids are an FNV hash of the
account key (and gauge label), so no email or uuid ends up as an id.

### The stream

`GET /events` (behind `guard`) renders the sections and sends what the client does not have yet as
one `swap` event, a JSON list of fragments: the whole section when its skeleton changed (or on connect, when the client has
nothing), otherwise only the parts and leaf sections whose HTML changed. The comparison ignores the
text of `<time>` elements, which the browser ticks itself (countdowns, "seen 12 s ago"), so a render
a minute later does not count as a change. Each client is woken by `webWake` (every `publish`, every
proxy event, a saved pref), and its sends are at least 250 ms apart (at most four a second); a wake
in between is folded into the next send. Every write has a 10 s deadline
(`http.ResponseController.SetWriteDeadline`) and a failed write ends the stream, so a tab that
stopped reading does not keep its handler (fix round 1). A 10 s tick re-renders too, for sessions read from
`sessions.json` and sessions changing state with time (awake to idle at 5 minutes, idle to resting
at an hour); it sends nothing when nothing changed. The 60 s poll of the old page is gone.

The page applies a `swap` event by parsing each fragment on its own (a `<tr>` parsed together with a
section after it would put the section in table context) and replacing the element with the same
id. Focus inside a replaced element moves to the element with the same id in the new one, an open
`<details>` inside it stays open (the session detail), the header's menus are never inside a
fragment, and a chart under the pointer shows its value again after it is replaced. The connection state shows in the header: live, reconnecting, offline with
the next try. Reconnects back off from 1 s doubling to 30 s; every connect starts with a full sync.

POSTs (`/view`, `/range`, `/refresh`) answer 204 and wake every stream, so every open tab converges
on the saved prefs; a tab whose stream is down fetches `/view` after its POST instead, which carries
the stamp and the menus out of band (the menus since fix round 2). A menu box
posts only itself (`col=plan&on=0`), applied to what is saved under `updatePrefs`, and the menus
are a fragment: a tab with a stale menu neither shows nor saves another tab's choice back (fix
round 1).

Fix round 1, page behaviour: a click on the pressed range sends nothing and dims nothing; a refused
range POST puts `aria-pressed` back on the saved range and undims the charts, and a timer undims
them should a push never come. The crew link (`crew-<hash>`), the detail's toggle
(`sessions-summary`), the menus' summaries and boxes carry ids, so focus survives every swap.

### Rendering off the monitor lock

`pollOnce` holds `m.mu` across its HTTP calls, so rendering from `m.snapshot()` would stall every
push for the length of a poll. `publish` stores a copy of the state it shows (`m.published`), and
the dashboard renders from that; a monitor that never published (tests) falls back to the snapshot.

Building the charts reads up to 14 days of history. They are cached on the poll time, the history
file's size and mtime, the prefs and the accounts' numbers, so a proxy event re-renders the table
and the sessions only.

### Sessions: a crew of mascots on each row

Addition from MaPa (02.12.2026): how many sessions run through which account, and whether they are
active, at first glance. The primary view is on the account rows at the top of the page: under each
account's email, one small pixel mascot per session placed on that account (the account cell, not
the Sessions column, which a column set saved before 02.12. lacks).

- **States**, each its own pose so none rests on colour alone:
  - working: a request of the session is in flight; the mascot sits in a tile ringed and tinted in
    the accent colour, with typing dots above it, and hops (CSS `steps()`); the ring and the dots
    stay with reduced motion, so working reads in a still frame and from a distance;
  - awake: last request under 5 minutes ago, nothing in flight: standing still, full colour;
  - idle: last request 5 to 60 minutes ago: sitting with closed eyes, dimmed, a pixel "z";
  - resting: older: not drawn, counted in the detail ("+2 resting, still pinned here"). Since
    session-stays-put (ad326a5) a session keeps its account however long it was silent and the book
    keeps it 30 days, so a resting session is still that account's, and the count says so.

  Borders: 5:00 is idle, 60:00 is resting (`sessionState`, table-driven test). Working comes from
  the watch's in-flight counter alone, which `wrap` decrements in a `defer`, so a finished, failed or
  aborted request (the ReverseProxy aborts a broken copy with a panic) never leaves a mascot working.
- **The mascot** is our own drawing, 10 by 11 pixels at 3 px each (30 by 33 px, crisp edges), in a
  36 by 39 px tile that every state shares, so a state change never moves the row: an orange block
  with eyes, side arms and four legs. Each pose is ASCII art in `mascot.go`, turned into one SVG symbol
  (`#m-working`, `#m-awake`, `#m-idle`) once in the page and reused with `<use>`; colours come from
  page tokens, so dark mode recolours it. No image file, nothing downloaded.
- **Count and text alternative**: beside the crew "3 sessions, 1 working"; the crew's `aria-label`
  says every state ("3 sessions, 1 working, 1 awake, 1 idle, 2 resting, still pinned here"); each mascot's title gives
  its short id, state and last seen (`HH:mm` today, `dd.MM.yyyy HH:mm` before).
- **Cap**: 12 mascots per row, then "+N", in a grid of at most 7 columns (two rows for a full crew);
  on a phone at most 5, with the count under the crew, so the account column, which stays in view
  while the table scrolls, is at most about 220 px wide. No sessions: an empty dashed spot with "no
  sessions", so rows keep their height.
- **Live**: the row is a fragment, so a request starting or ending swaps that row (coalesced like
  every send); a session placed on another account moves its mascot there, because the crew is
  built from the book's assignment.
- **Codex accounts**: the Codex proxy has no sessions, so the sticky account's row shows one mascot
  from its in-flight count and the end of its last exchange (`codexProxy.live`), in the same states;
  every other Codex row says "not in use".
- **`prefers-reduced-motion`**: no hop; the pose and the badge pixels still say the state.
- **Not placed**: a session the proxy answers itself (its own 429 or 503) or sends as the login
  without recording it (the pool could not be read) has traffic in the watch and no entry in the
  book. It is listed in the detail as its own group, "not placed on an account", and counted in the
  live count; it has no row to sit on, so no mascot. Fix round 1 (review MAJOR): the first build
  walked only the book and lost these.
- **The detail**: the old Sessions section is now a collapsed "Session detail" (per account the
  sessions by short id with in-flight mark, last answer and last seen; resting ones counted; the
  requests without a session id; the Codex proxy). A crew is a link that opens it at its account.

The data:

- **In-process book**: `m.sessions`, the book the app's own proxy places sessions with.
- **Traffic**: `sessionWatch` (new, `sessionwatch.go`) wraps the auth proxy's handler after its Host
  check: a request counts as in flight from its arrival until the ReverseProxy has copied the last
  byte of the response, streams included; its status is recorded when the header is written,
  including the proxy's own 429 and 502. Each change wakes the streams. Idle sessions are pruned
  after an hour and beyond `sessionBookCap`, in a goroutine a request starts at most once a minute,
  so the request path only compares a time (fix round 1: the first build scanned every session
  under the lock on every request). A map past twice the cap starts a prune at once, one at a time,
  and the prune sorts outside the lock (fix round 2: a flood of invented ids was held for the rest
  of the window, and its prune held the lock for 165 ms).
- **Proxy elsewhere** (`m.proxyElsewhere`, a separate `vibemon proxy` holds the port): the book is
  read from `sessions.json`, which knows account and last seen (up to 10 minutes behind, so an awake
  session can read as idle) and nothing in flight; the detail says so.
- **Codex proxy**: when it runs in this process, its sticky account, the exchanges in flight and the
  end of the last one (`codexProxy.live`, a handful of lines in `codexproxy.go`).

Changes outside the new files are additive: `proxyHooks.watch` and its wrap in `newAuthProxy`;
`monitor.watch`, `monitor.published` and one line in `publish`; the codex proxy's activity hook and
sticky account.

### Polish

Accounts with their crews first, then the session detail, then charts. One type scale (12 caps
labels, chips and chart axes, 13 meta and buttons, 14 hints and the session detail, 15 body, 20
numbers); nothing renders under 12 px at 390 px (the chart text is 12 in a 320-wide viewBox, about
12.5 px there; the browser test measures it). Padding at least 8 px inside buttons, the range
control's segments, menus, the tooltip, table cells and cards; the status chips ("active", "in
flight", "needs login") keep 1 px by 8 px on purpose, since they sit inside a line of text. Tabular
numbers, fixed-width countdowns, the table scrolls
inside its card at 390 px with the account column held in view,
focus rings, `prefers-reduced-motion` stops the in-flight pulse and every transition, menus close
on Escape and an outside click. Empty and error states: no history in the range, an account that
needs a login, no session in the last hour, the stream down. Countdowns tick every second in the
browser; a chart shows the value and time under the pointer (touch: tap or drag).

Fix round 1, readability and accessibility: small text in a severity colour uses its own darker
token in light mode (`--ok-text`, `--warning-text`, `--critical-text`), so the "in flight" chip, the
status codes, the "active" tag, the badges and the notice are at least 4.5:1 (the green was 3.45:1;
the browser test measures it); bars and lines keep the base tokens. The connection state is the
only live region and changes only with the state; the countdown to the next try sits beside it,
outside. An empty session detail says what it would show: no session pinned to an account and none
passing the proxy (it said "last day", the book holds 30 days and the detail lists the last hour).

Fix round 2, layout at 390 px: the empty retry countdown takes no room (it made the header a pixel
too wide, so the buttons dropped to a third row), and a menu opens under the header from its left
edge, so neither menu reaches past the screen; the browser test opens both at 390 px.

Polish after the first install (02.12.2026, MaPa's real accounts showed what the fixture hid; the
fixture now has accounts without sessions, two addresses sharing a long local part, one address in
both kinds and 22 sessions on one account):

- A row without sessions was about 110 px against 65 for a row with mascots: the empty crew carried
  the class `empty`, which is the padded empty state of a whole card. It is `vacant` now, and every
  one-row crew (mascots, one mascot, an empty spot, a Codex mascot) makes a row of one height, at
  1440 and at 390 px, where the count always sits under the crew.
- An address is never cut: it may break before its "@" (`address`, a `<wbr>`), and inside a part
  only when that part is longer than its column. The rundown's label column is 200 px; on a phone
  the account column is 214 to 240 px, so a 20-character local part stays on one line.
- The rundown is grouped by kind under the table's headings, "Claude" and "Codex · ChatGPT", so an
  address that has both kinds reads as two accounts.

A stable table (MaPa, 02.12.2026: "the table is jumping around based on '1 working' being
displayed or not"). The count beside the mascots was the widest thing in an account column sized by
its content, so "3 sessions" turning "3 sessions, 1 working" re-flowed the whole table several times
a second under traffic. Now a push moves nothing as long as the accounts and the number of mascot
rows stay:

- The accounts table has `table-layout: fixed` with a width per column (`<colgroup>`, 310 px for
  the account, 230 on a phone); static text wraps inside its column.
- The count sits on a line of its own under the mascots, one line high, tabular numbers.
- A session keeps its place in its crew and in the detail when it starts or ends a request: which
  sessions are shown goes by what they do, where they are shown by their id.
- A percent keeps the width of "100%" in the bars and on the chart cards; on a phone the connection
  state and the detail's count each get a line of their own.
- A fragment is patched into the page in place (`morph`): a node that did not change stays, so a
  working mascot keeps its hop's phase, and focus and an open disclosure stay without bookkeeping.

The browser test records the boxes of every header cell, row and cell, the header's parts, the
detail's line and the chart titles at 1440 and 390 px, pushes a session to work and back, a count
from 9 to 10 and a percent from 9 % to 10 %, and requires every box unchanged and an untouched
working mascot's animation to be the same one.

Dates and times go through one helper each side: `localTime` with the German layouts in `web.go`,
`fmtTime` in the page (`HH:mm` today, `dd.MM.yyyy HH:mm` otherwise).

## Tests

- Go: charts with and without a reserve, the schedule's endpoints and clipping, every range's span,
  ticks and downsampling, the fragment diff (only changed fragments, `<time>` text ignored), the
  stream end to end over a real listener (only the changed row after a change, the guard on
  `/events`, short session ids only), the range saved through `updatePrefs` without touching the
  columns, the sessions view from the in-process book with traffic and from `sessions.json`.
- Browser: `just web-e2e` builds the test binary, starts `TestWebE2EServer` (a showcase fixture on a
  random loopback port, sandboxed state, test-only `/e2e/*` controls) and runs `hack/web-e2e.ts`
  with bun against an existing Playwright: range switch without navigation (by click and by
  keyboard, focus kept), a pushed row change with a menu open (and only the row replaced), a session
  in flight and idle again, the value under the pointer, ticking countdowns, a 390 px page without
  horizontal overflow, no script errors. It saves the screenshots when given a directory.
  `PLAYWRIGHT_DIR` defaults to the Playwright on MaPa's machine; the headless shell is the newest in
  the Playwright cache (`PLAYWRIGHT_CHROMIUM` overrides), because the installed 1.63 wants a
  revision (1243) the cache does not hold.

## Decisions

- The reserve marker on the table's bars now also marks the Claude per-model bar, which the reserve
  gates as much as the session and the week (`gatingWindows`).
- `POST /view`, `/range` and `/refresh` answer 204; the stream carries every update.
- On connect a stream sends everything once rather than diffing against the page it was loaded
  with: one swap right after load, and the same path a reconnect takes.
- A pace that has run out reads "budget spent" rather than "pace 0".
- Rebased onto ad326a5 (server mode, session-stays-put): an API key account (`pa.APIKey`, serve
  only, no usage windows, never takes a session) gets a row with "serve only" as its status, no
  bars, no chart and no crew. The watch forgets idle sessions after `restingAfter` (it only feeds
  the last hour's detail) and holds at most `sessionBookCap`, now that the book keeps pins 30 days.
  The proxy's own 429 and 503 are written by its ErrorHandler inside the watched handler, so they
  show as a session's last status like any other. Server mode's listeners and `/metrics` are
  separate from the dashboard and its `guard`; CI runs `just check` and the race tests, where
  `TestWebE2EServer` and `TestWebPreview` skip without their variables.
- Riker's mascot review (02.12.2026): drawn at 30 px instead of 20, and working gets a ring in the
  accent colour besides the hop.
- Riker's screenshot review (02.12.2026): pace in neutral words ("over schedule", "under
  schedule") instead of a coloured "ahead"/"behind", the keep label moved into the band's corner,
  the session detail collapsed by default.
- The chart axes' text went from 10 to 12 viewBox units, with the viewBox 6 units taller so the
  tick labels clear the axis.
- The Codex proxy view is its sticky account and the exchanges in flight; it has no per-session
  traffic to show, and nothing at all when it runs in another process (it keeps no file).
