# Dashboard live: reserves in the charts, a range switch, fragments over SSE

Order from MaPa, 02.12.2026, for the dashboard on `127.0.0.1:6660` (`web.go`, `web/index.html`):
show the per-account reserve ("keep") in the charts, switch the chart range from a visible control,
and make the page live off the auth proxy in the same process. "Livewire" in the order stands for
server-rendered fragments pushed over a live connection; Livewire itself is a Laravel library and
cannot run in this Go binary, so the page does it with Server-Sent Events, a few lines of plain JS
and htmx for the forms it already uses. No npm, no build step, nothing from a CDN.

## 1. The reserve and the schedule in the charts

Each chart (one account, one gauge) gets, besides the usage line:

- **Budget line** at `100 - reserve`, labelled `keep 25%` (written like every other percentage on
  the page), with the band above it shaded as kept back; the 80 % and 95 % severity lines are not
  drawn inside that band. No reserve, no line. The reserve is the current setting drawn over the whole range; its
  history is not recorded. It applies to the gating windows (session, weekly, the Claude per-model
  window), as `spentGauge` applies it; Codex's per-model limits (`Extra`) never gate and get none.
- **Schedule line**, thin and dashed: from 0 % at the current window's start (`reset - length`) to
  the budget at the reset, clipped to the visible range. Length: 5 h for a session, 7 days for a
  week or a Claude per-model window, `Gauge.WindowSeconds` when the API names one; an `Extra`
  gauge without one has no schedule. No reset known (or a reset already past): no line.
- **Pace** beside the chart title, the window's own `pace` from `pace.go` against the same budget:
  above the schedule line is ahead (pace below 1), below it behind (pace above 1), within 5 % of 1
  reads "on schedule", at or under 0 "budget spent".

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

Ticks are wall-clock times built with `time.Date`, so a DST change does not shift them.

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
one `swap` event: the whole section when its skeleton changed (or on connect, when the client has
nothing), otherwise only the parts and leaf sections whose HTML changed. The comparison ignores the
text of `<time>` elements, which the browser ticks itself (countdowns, "seen 12 s ago"), so a render
a minute later does not count as a change. Each client is woken by `webWake` (every `publish`, every
proxy event, a saved pref), and its sends are at least 250 ms apart (at most four a second); a wake
in between is folded into the next send. A 10 s tick re-renders too, for sessions read from
`sessions.json` and sessions ageing out of the hour; it sends nothing when nothing changed. The 60 s
poll of the old page is gone.

The page applies a `swap` event by replacing each element with the same id. Focus inside a replaced
element moves to the element with the same id in the new one, an open `<details>` menu is never
inside a fragment (the header is not swapped), and a chart under the pointer shows its value again
after it is replaced. The connection state shows in the header: live, reconnecting, offline with
the next try. Reconnects back off from 1 s doubling to 30 s; every connect starts with a full sync.

POSTs (`/view`, `/range`, `/refresh`) answer 204 and wake every stream, so every open tab converges
on the saved prefs; a tab whose stream is down fetches `/view` after its POST instead.

### Rendering off the monitor lock

`pollOnce` holds `m.mu` across its HTTP calls, so rendering from `m.snapshot()` would stall every
push for the length of a poll. `publish` stores a copy of the state it shows (`m.published`), and
the dashboard renders from that; a monitor that never published (tests) falls back to the snapshot.

Building the charts reads up to 14 days of history. They are cached on the poll time, the history
file's size and mtime, the prefs and the accounts' numbers, so a proxy event re-renders the table
and the sessions only.

### Sessions

A "Sessions" section between the accounts and the charts, one table with a group per account
(session, last answer, last seen; the in-flight mark sits on the session): per account, the sessions
placed on it and seen in the last hour (the idle gap after which a session may move), each with the first 8
characters of its id (never the full id, never a token), when it was last seen, a mark while a
request is in flight and the status of its last response. Requests without a session id show as one
line of their own. The data:

- **In-process book**: `m.sessions`, the book the app's own proxy places sessions with.
- **Traffic**: `sessionWatch` (new, `sessionwatch.go`) wraps the auth proxy's handler after its Host
  check: a request counts as in flight from its arrival until the ReverseProxy has copied the last
  byte of the response, streams included; its status is recorded when the header is written,
  including the proxy's own 429 and 502. Each change wakes the streams.
- **Proxy elsewhere** (`m.proxyElsewhere`, a separate `vibemon proxy` holds the port): the book is
  read from `sessions.json`, which knows account and last seen (up to 10 minutes behind) and nothing
  in flight; the section says so.
- **Codex proxy**: when it runs in this process, its sticky account and the exchanges in flight
  (`codexProxy.live`, a handful of lines in `codexproxy.go`).

Changes outside the new files are additive: `proxyHooks.watch` and its wrap in `newAuthProxy`;
`monitor.watch`, `monitor.published` and one line in `publish`; the codex proxy's activity hook and
sticky account.

### Polish

Accounts first, then sessions, then charts. One type scale (12 caps labels, 13 meta, 15 body, 20
numbers; 11 for chart axes and tags), tabular numbers, fixed-width countdowns, the table scrolls
inside its card at 390 px with the account column held in view,
focus rings, `prefers-reduced-motion` stops the in-flight pulse and every transition, menus close
on Escape and an outside click. Empty and error states: no history in the range, an account that
needs a login, no session in the last hour, the stream down. Countdowns tick every second in the
browser; a chart shows the value and time under the pointer (touch: tap or drag).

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
- The chart axes' text went from 10 to 11 viewBox units, about 11 px on a phone.
- The Codex proxy view is its sticky account and the exchanges in flight; it has no per-session
  traffic to show, and nothing at all when it runs in another process (it keeps no file).
