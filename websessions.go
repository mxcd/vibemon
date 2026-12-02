package main

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// The auth proxy's sessions as the dashboard shows them: on each account's row a crew of mascots,
// one per session placed on it, in the pose of what the session is doing, and further down a
// collapsed table with the detail behind them.

// A session's state, from what it did last.
const (
	stateWorking = "working" // a request of it is in flight
	stateAwake   = "awake"   // its last request is under awakeFor old
	stateIdle    = "idle"    // under restingAfter old
	stateResting = "resting" // older: not drawn, only counted; still pinned to its account
)

const (
	awakeFor     = 5 * time.Minute
	restingAfter = time.Hour
	// crewCap is the most mascots on one row; the rest read "+N".
	crewCap = 12
	// sessionsShown is the most sessions the detail lists per account; the rest are counted.
	sessionsShown = 10
)

// sessionState is a session's state from its requests in flight and when it was last seen. Working
// comes from the in-flight count alone, which the proxy decrements when a request ends however it
// ends, so a finished or aborted request never leaves a mascot working.
func sessionState(inFlight int, seen, now time.Time) string {
	switch age := now.Sub(seen); {
	case inFlight > 0:
		return stateWorking
	case age < awakeFor:
		return stateAwake
	case age < restingAfter:
		return stateIdle
	}
	return stateResting
}

// shortTime is t as fmtTime in the page writes it: the clock on now's day, the date with it
// otherwise.
func shortTime(t, now time.Time) string {
	if y, m, d := t.Local().Date(); y == now.Local().Year() && m == now.Local().Month() && d == now.Local().Day() {
		return localTime(t, layoutClock)
	}
	return localTime(t, layoutDateTime)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// sessionLine is one session, or the Codex proxy's exchanges on its sticky account. Short is all the
// page ever carries of a session id; "" for the requests without one and for Codex.
type sessionLine struct {
	Short    string
	Seen     time.Time
	InFlight int
	Status   int
	State    string
	Title    string // the mascot's tooltip
}

func newSessionLine(short string, seen time.Time, inFlight, status int, now time.Time) sessionLine {
	l := sessionLine{Short: short, Seen: seen, InFlight: inFlight, Status: status, State: sessionState(inFlight, seen, now)}
	who := short
	if who == "" {
		who = "Codex proxy"
	}
	l.Title = fmt.Sprintf("%s, %s, last seen %s", who, l.State, shortTime(seen, now))
	return l
}

// StatusClass colours a status the way the gauges colour usage.
func (l sessionLine) StatusClass() string {
	switch {
	case l.Status == 0:
		return "dim"
	case l.Status >= 500:
		return "critical"
	case l.Status >= 400:
		return "warning"
	}
	return "ok"
}

// crew is one account's sessions as its row draws them: the mascots in order (working first, then
// the most recently seen), at most crewCap, and how many there are in each state. A Codex account's
// crew is the Codex proxy on its sticky account: one mascot while it is in use.
type crew struct {
	ID                            string // the crew link's own id, so focus survives a pushed row
	Link                          string // the account's group in the detail
	Codex, Sticky                 bool
	Shown                         []sessionLine
	More                          int
	Working, Awake, Idle, Resting int
	InFlight                      int // Codex: exchanges in flight
}

// crewCols is the most mascots side by side, crewColsNarrow on a phone, where the account column
// stays in view while the table scrolls and must leave room for the rest of the row.
const crewCols, crewColsNarrow = 7, 5

// Cols and NarrowCols are how many columns the crew's grid takes: its mascots and the "+N".
func (c crew) Cols() int       { return c.cols(crewCols) }
func (c crew) NarrowCols() int { return c.cols(crewColsNarrow) }

func (c crew) cols(most int) int {
	n := len(c.Shown)
	if c.More > 0 {
		n++
	}
	return max(1, min(n, most))
}

// Drawn is how many sessions the row stands for, the ones over the cap included.
func (c crew) Drawn() int { return c.Working + c.Awake + c.Idle }

// Label is the crew's text alternative: every state with its count.
func (c crew) Label() string {
	if c.Codex {
		switch {
		case !c.Sticky:
			return "not used by the Codex proxy"
		case c.InFlight > 0:
			return fmt.Sprintf("Codex proxy's sticky account, working, %d %s in flight", c.InFlight, plural(c.InFlight, "exchange", "exchanges"))
		case len(c.Shown) > 0:
			return "Codex proxy's sticky account, " + c.Shown[0].State
		}
		return "Codex proxy's sticky account, resting"
	}
	parts := []string{"no live sessions"}
	if n := c.Drawn(); n > 0 {
		parts = []string{fmt.Sprintf("%d %s", n, plural(n, "session", "sessions"))}
	}
	for _, s := range []struct {
		n    int
		word string
	}{{c.Working, stateWorking}, {c.Awake, stateAwake}, {c.Idle, stateIdle}} {
		if s.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", s.n, s.word))
		}
	}
	if c.Resting > 0 {
		parts = append(parts, fmt.Sprintf("%d resting, still pinned here", c.Resting))
	}
	return strings.Join(parts, ", ")
}

func (c *crew) add(l sessionLine) {
	switch l.State {
	case stateWorking:
		c.Working++
	case stateAwake:
		c.Awake++
	case stateIdle:
		c.Idle++
	default:
		c.Resting++
		return
	}
	if len(c.Shown) < crewCap {
		c.Shown = append(c.Shown, l)
	} else {
		c.More++
	}
}

// sessionsView is the sessions as the page shows them. FromFile: the proxy runs in another process,
// so only sessions.json is known, up to sessionSeenWrite behind and nothing in flight.
type sessionsView struct {
	FromFile bool
	Crews    map[string]crew // by account key
	Groups   []sessionGroup  // the detail, accounts in the table's order
	Loose    *sessionLine    // the requests without a session id
	Codex    *codexView
	Live     int // sessions drawn on every row together
}

type sessionGroup struct {
	ID, Email     string
	Lines         []sessionLine
	More, Resting int
}

// Count says how many live sessions the group holds, how many it lists, and how many rest.
func (g sessionGroup) Count() string {
	n := len(g.Lines) + g.More
	out := fmt.Sprintf("%d %s", n, plural(n, "session", "sessions"))
	if g.More > 0 {
		out = fmt.Sprintf("%d of %d sessions", len(g.Lines), n)
	}
	if g.Resting > 0 {
		out += fmt.Sprintf(", +%d resting, still pinned here", g.Resting)
	}
	return out
}

type codexView struct {
	Email    string
	InFlight int
}

// Crew is the account's crew; an account without sessions gets an empty one, which the row still
// draws as an empty spot.
func (v sessionsView) Crew(key, kind string) crew {
	c, ok := v.Crews[key]
	if !ok {
		c = crew{ID: fragmentID("crew", key), Link: fragmentID("sess", key), Codex: kind == kindCodex}
	}
	return c
}

// unplacedKey groups the sessions the proxy answered or sent without placing them; no account has it.
const unplacedKey = "\x00unplaced"

func byShortID(a, b sessionLine) int { return strings.Compare(a.Short, b.Short) }

// sortLines puts sessions in flight first, then the most recently seen: the order in which they are
// picked for the places a crew and a group have.
func sortLines(lines []sessionLine) { slices.SortFunc(lines, byRecency) }

func byRecency(a, b sessionLine) int {
	if a.InFlight > 0 != (b.InFlight > 0) {
		if a.InFlight > 0 {
			return -1
		}
		return 1
	}
	if c := b.Seen.Compare(a.Seen); c != 0 {
		return c
	}
	return strings.Compare(a.Short, b.Short)
}

func (m *monitor) sessionsView(state panelState, now time.Time) sessionsView {
	view := sessionsView{Crews: map[string]crew{}}
	book, traffic := m.sessions, m.watch.snapshot()
	if m.proxyElsewhere.Load() {
		book, traffic, view.FromFile = loadSessionBook(sessionsPath(), now), nil, true
	}
	if t, ok := traffic[""]; ok && (t.InFlight > 0 || now.Sub(t.At) < restingAfter) {
		l := newSessionLine("", t.At, t.InFlight, t.Status, now)
		view.Loose = &l
	}
	byAccount := map[string][]sessionLine{}
	booked := book.entriesSince(time.Time{})
	for id, e := range booked {
		t := traffic[id]
		seen := e.Seen
		if t.At.After(seen) {
			seen = t.At
		}
		byAccount[e.Account] = append(byAccount[e.Account], newSessionLine(shortID(id), seen, t.InFlight, t.Status, now))
	}
	// Traffic of a session the book has no account for: the proxy refused it itself (its own 429
	// or 503) or sent it as the login without recording it (the pool could not be read).
	var unplaced []sessionLine
	for id, t := range traffic {
		if _, ok := booked[id]; ok || id == "" {
			continue
		}
		// Not pinned anywhere, so nothing to count once it has rested.
		if l := newSessionLine(shortID(id), t.At, t.InFlight, t.Status, now); l.State != stateResting {
			unplaced = append(unplaced, l)
		}
	}
	add := func(key, email string, lines []sessionLine) {
		sortLines(lines)
		c := crew{ID: fragmentID("crew", key), Link: fragmentID("sess", key)}
		g := sessionGroup{ID: c.Link, Email: email}
		for _, l := range lines {
			c.add(l)
			switch {
			case l.State == stateResting:
				g.Resting++
			case len(g.Lines) < sessionsShown:
				g.Lines = append(g.Lines, l)
			default:
				g.More++
			}
		}
		// Which sessions are shown goes by what they do (in flight first, then the most recent);
		// where they are shown goes by their id alone, so a session that starts or ends a request
		// keeps its place and the mascots and lines around it stay where they are.
		slices.SortFunc(c.Shown, byShortID)
		slices.SortFunc(g.Lines, byShortID)
		view.Crews[key], view.Live = c, view.Live+c.Drawn()
		view.Groups = append(view.Groups, g)
	}
	for _, a := range state.Accounts {
		if lines, ok := byAccount[a.UUID]; ok {
			add(a.UUID, a.Email, lines)
			delete(byAccount, a.UUID)
		}
	}
	var unknown []sessionLine
	for _, lines := range byAccount {
		unknown = append(unknown, lines...)
	}
	if len(unknown) > 0 {
		add("", "an account no longer stored", unknown)
	}
	if len(unplaced) > 0 {
		add(unplacedKey, "not placed on an account", unplaced)
	}

	if p := runningCodexProxy.Load(); p != nil {
		email, n, lastEnd := p.live()
		view.Codex = &codexView{Email: email, InFlight: n}
		for _, a := range state.Accounts {
			if a.Kind != kindCodex || email == "" || a.Email != email {
				continue
			}
			c := crew{ID: fragmentID("crew", a.UUID), Link: "sess-codex", Codex: true, Sticky: true, InFlight: n}
			seen := lastEnd
			if n > 0 {
				seen = now
			}
			c.add(newSessionLine("", seen, n, 0, now))
			view.Crews[a.UUID] = c
		}
	}
	return view
}

// statusText is the status code with its name, for a status's title.
func statusText(code int) string { return fmt.Sprintf("%d %s", code, http.StatusText(code)) }
