package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestSessionState(t *testing.T) {
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.Local)
	for _, tc := range []struct {
		inFlight int
		age      time.Duration
		want     string
	}{
		{1, 0, stateWorking},
		{2, 3 * time.Hour, stateWorking}, // a stream running long is still working
		{0, 0, stateAwake},
		{0, 5*time.Minute - time.Second, stateAwake},
		{0, 5 * time.Minute, stateIdle},
		{0, 60*time.Minute - time.Second, stateIdle},
		{0, 60 * time.Minute, stateResting},
		{0, 23 * time.Hour, stateResting},
	} {
		if got := sessionState(tc.inFlight, now.Add(-tc.age), now); got != tc.want {
			t.Errorf("%d in flight, last seen %s ago: %s, want %s", tc.inFlight, tc.age, got, tc.want)
		}
	}
	if got := sessionState(0, time.Time{}, now); got != stateResting {
		t.Errorf("never seen: %s", got)
	}
}

func TestShortTime(t *testing.T) {
	now := time.Date(2026, 12, 2, 15, 0, 0, 0, time.Local)
	if got := shortTime(now.Add(-3*time.Hour), now); got != "12:00" {
		t.Errorf("today: %q", got)
	}
	if got := shortTime(now.Add(-16*time.Hour), now); got != "01.12.2026 23:00" {
		t.Errorf("yesterday: %q", got)
	}
}

// A crew draws at most crewCap mascots, working first, counts the rest, leaves the resting out and
// says all of it in its text alternative.
func TestCrewCapAndLabel(t *testing.T) {
	now := time.Now()
	var c crew
	lines := []sessionLine{}
	for range 15 {
		lines = append(lines, newSessionLine("awake000", now.Add(-time.Minute), 0, 200, now))
	}
	lines = append(lines, newSessionLine("idle0000", now.Add(-20*time.Minute), 0, 200, now))
	for range 2 {
		lines = append(lines, newSessionLine("work0000", now.Add(-time.Hour), 1, 0, now))
	}
	for range 3 {
		lines = append(lines, newSessionLine("rest0000", now.Add(-2*time.Hour), 0, 200, now))
	}
	sortLines(lines)
	for _, l := range lines {
		c.add(l)
	}
	if len(c.Shown) != crewCap || c.More != 6 || c.Drawn() != 18 || c.Resting != 3 {
		t.Fatalf("shown %d, more %d, drawn %d, resting %d", len(c.Shown), c.More, c.Drawn(), c.Resting)
	}
	if c.Cols() != crewCols || (crew{Shown: c.Shown[:3]}).Cols() != 3 || (crew{}).Cols() != 1 {
		t.Errorf("columns: a full crew %d, three mascots %d, none %d", c.Cols(), (crew{Shown: c.Shown[:3]}).Cols(), (crew{}).Cols())
	}
	if c.Shown[0].State != stateWorking || c.Shown[1].State != stateWorking {
		t.Errorf("working sessions come first: %v", c.Shown[:2])
	}
	if got := c.Label(); got != "18 sessions, 2 working, 15 awake, 1 idle, 3 resting, still pinned here" {
		t.Errorf("label %q", got)
	}
	var b strings.Builder
	if err := webTmpl.ExecuteTemplate(&b, "crew", c); err != nil {
		t.Fatal(err)
	}
	html := b.String()
	if n := strings.Count(html, `<span class="mascot `); n != crewCap {
		t.Errorf("%d mascots drawn, want %d", n, crewCap)
	}
	for _, want := range []string{`style="--cols: 7; --cols-narrow: 5"`, `aria-label="18 sessions, 2 working, 15 awake, 1 idle, 3 resting, still pinned here"`, `<span class="more">+6</span>`,
		`<b>18</b> sessions, 2 working`, `<use href="#m-working"/>`, `title="work0000, working, last seen `} {
		if !strings.Contains(html, want) {
			t.Errorf("crew lacks %q:\n%s", want, html)
		}
	}

	for _, tc := range []struct {
		c    crew
		want string
	}{
		{crew{}, "no live sessions"},
		{crew{Resting: 2}, "no live sessions, 2 resting, still pinned here"},
		{crew{Awake: 1}, "1 session, 1 awake"},
		{crew{Codex: true}, "not used by the Codex proxy"},
		{crew{Codex: true, Sticky: true, InFlight: 2}, "Codex proxy's sticky account, working, 2 exchanges in flight"},
		{crew{Codex: true, Sticky: true, Shown: []sessionLine{{State: stateIdle}}}, "Codex proxy's sticky account, idle"},
	} {
		if got := tc.c.Label(); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.c, got, tc.want)
		}
	}
}

// Every account's row carries its crew, an empty spot when it has none, so rows keep their height;
// a session placed on another account takes its mascot along.
func TestRowsCarryTheirCrew(t *testing.T) {
	m := webFixture(t)
	now := time.Now()
	m.watch = newSessionWatch(nil)
	m.sessions = &sessionBook{path: sessionsPath(), entries: map[string]sessionEntry{
		"feedbeef-1111": {Account: "a", Seen: now.Add(-time.Minute)},
	}}
	body := get(t, m.webHandler(), "/")
	rowA, rowB := rowHTML(t, body, "a"), rowHTML(t, body, "b")
	if !strings.Contains(rowA, `title="feedbeef, awake, last seen `) || strings.Contains(rowB, "feedbeef") {
		t.Fatalf("the session belongs on a's row:\n%s", rowA)
	}
	if !strings.Contains(rowB, `<span class="crew vacant"`) || !strings.Contains(rowB, "no sessions") {
		t.Errorf("an account without sessions keeps an empty spot:\n%s", rowB)
	}
	if !strings.Contains(rowHTML(t, body, "codex:c@x.io"), "not in use") {
		t.Error("a Codex account the proxy does not use says so")
	}

	m.sessions.mu.Lock()
	m.sessions.entries["feedbeef-1111"] = sessionEntry{Account: "b", Seen: now}
	m.sessions.mu.Unlock()
	body = get(t, m.webHandler(), "/")
	if strings.Contains(rowHTML(t, body, "a"), "feedbeef") || !strings.Contains(rowHTML(t, body, "b"), "feedbeef") {
		t.Error("a session moved to b takes its mascot along")
	}
}

func rowHTML(t *testing.T, page, key string) string {
	t.Helper()
	m := regexp.MustCompile(`(?s)<tr id="` + fragmentID("row", key) + `".*?</tr>`).FindString(page)
	if m == "" {
		t.Fatalf("no row for %s", key)
	}
	return m
}

func TestSessionsView(t *testing.T) {
	m := webFixture(t)
	now := time.Now()
	m.watch = newSessionWatch(nil)
	m.sessions = &sessionBook{path: sessionsPath(), entries: map[string]sessionEntry{
		"aaaaaaaa-1111": {Account: "a", Seen: now.Add(-5 * time.Minute)},
		"bbbbbbbb-2222": {Account: "a", Seen: now.Add(-30 * time.Second)},
		"cccccccc-3333": {Account: "b", Seen: now.Add(-2 * time.Hour)}, // resting
		"dddddddd-4444": {Account: "gone", Seen: now.Add(-time.Minute)},
	}}
	m.watch.begin("aaaaaaaa-1111")
	m.watch.begin("bbbbbbbb-2222")
	m.watch.answered("bbbbbbbb-2222", 200)
	m.watch.end("bbbbbbbb-2222")
	m.watch.begin("")

	v := m.sessionsView(m.state, time.Now())
	if v.FromFile || len(v.Groups) != 3 || v.Groups[0].Email != "a@x.io" || v.Groups[1].Email != "b@x.io" || v.Groups[2].Email != "an account no longer stored" {
		t.Fatalf("groups: %+v", v.Groups)
	}
	a := v.Groups[0].Lines
	if len(a) != 2 || a[0].Short != "aaaaaaaa" || a[0].State != stateWorking || a[1].Short != "bbbbbbbb" || a[1].Status != 200 || a[1].State != stateAwake {
		t.Errorf("a's sessions, in flight first: %+v", a)
	}
	if b := v.Groups[1]; len(b.Lines) != 0 || b.Resting != 1 || b.Count() != "0 sessions, +1 resting, still pinned here" {
		t.Errorf("b's resting session is only counted: %+v %q", b, b.Count())
	}
	if c := v.Crews["a"]; c.Working != 1 || c.Awake != 1 || v.Live != 3 {
		t.Errorf("a's crew %+v, live %d", c, v.Live)
	}
	if v.Loose == nil || v.Loose.InFlight != 1 {
		t.Errorf("the request without a session id: %+v", v.Loose)
	}

	// A separate proxy: sessions.json is all there is, with nothing in flight.
	m.sessions.mu.Lock()
	m.sessions.saveLocked(now)
	m.sessions.mu.Unlock()
	m.proxyElsewhere.Store(true)
	v = m.sessionsView(m.state, time.Now())
	if !v.FromFile || v.Loose != nil || len(v.Groups) != 3 {
		t.Fatalf("from the file: %+v", v)
	}
	for _, l := range v.Groups[0].Lines {
		if l.InFlight != 0 || l.Status != 0 || l.State == stateWorking {
			t.Errorf("the file knows nothing in flight: %+v", l)
		}
	}
	body := get(t, m.webHandler(), "/")
	if !strings.Contains(body, "from sessions.json") || strings.Contains(body, "aaaaaaaa-1111") {
		t.Error("the file view must say where it comes from and show short ids only")
	}
}

// The Codex proxy has no sessions: its sticky account's row shows one mascot while it is in use.
func TestCodexCrew(t *testing.T) {
	m := webFixture(t)
	p := &codexProxy{now: time.Now}
	p.setCurrent(codexCreds{codexAccount: codexAccount{Key: "codex:c@x.io", Email: "c@x.io"}})
	runningCodexProxy.Store(p)
	t.Cleanup(func() { runningCodexProxy.Store(nil) })

	if c := m.sessionsView(m.state, time.Now()).Crew("codex:c@x.io", kindCodex); len(c.Shown) != 0 || !c.Sticky {
		t.Errorf("sticky but never used: no mascot, %+v", c)
	}
	_, end := p.claim(time.Now())
	c := m.sessionsView(m.state, time.Now()).Crew("codex:c@x.io", kindCodex)
	if len(c.Shown) != 1 || c.Shown[0].State != stateWorking || c.InFlight != 1 {
		t.Errorf("one exchange in flight: %+v", c)
	}
	end()
	if c := m.sessionsView(m.state, time.Now()).Crew("codex:c@x.io", kindCodex); len(c.Shown) != 1 || c.Shown[0].State != stateAwake {
		t.Errorf("just finished: awake, %+v", c)
	}
	if c := m.sessionsView(m.state, time.Now()).Crew("a", kindClaude); c.Codex || len(c.Shown) != 0 {
		t.Errorf("a Claude account is not the Codex proxy's: %+v", c)
	}
}

// A request the client gives up on mid-stream must not leave its session working: the proxy's copy
// fails, the ReverseProxy aborts the handler with a panic, and the count still goes down.
func TestAbortedRequestClearsWorking(t *testing.T) {
	started := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("event: ping\n\n"))
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	watch := newSessionWatch(nil)
	read := func() (proxyCreds, error) { return proxyCreds{token: "tok", email: "a@x.io"}, nil }
	p := httptest.NewServer(newAuthProxy(u, read, proxyHooks{watch: watch}, nil))
	defer p.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.URL+"/v1/messages", strings.NewReader("{}"))
	req.Header.Set(sessionHeader, "cafe0001-abort")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if got := watch.snapshot()["cafe0001-abort"]; got.InFlight != 1 {
		t.Fatalf("mid-stream: %+v", got)
	}
	cancel()
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	up.CloseClientConnections()
	waitFor(t, func() bool { return watch.snapshot()["cafe0001-abort"].InFlight == 0 })

	// And a handler that panics outright, as the ReverseProxy does on a broken copy.
	h := watch.wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	r := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	r.Header.Set(sessionHeader, "cafe0002-panic")
	func() {
		defer func() { _ = recover() }()
		h.ServeHTTP(httptest.NewRecorder(), r)
	}()
	if got := watch.snapshot()["cafe0002-panic"]; got.InFlight != 0 {
		t.Errorf("after a panic: %+v", got)
	}
}

func TestMascotSprites(t *testing.T) {
	for state, art := range mascotPoses {
		if len(art) != mascotH {
			t.Errorf("%s: %d rows, want %d", state, len(art), mascotH)
		}
		for i, row := range art {
			if len(row) != mascotW || strings.Trim(row, ".XOZ") != "" {
				t.Errorf("%s row %d: %q", state, i, row)
			}
		}
	}
	defs := string(mascotDefs())
	for _, id := range []string{"m-working", "m-awake", "m-idle"} {
		if strings.Count(defs, `<symbol id="`+id+`"`) != 1 {
			t.Errorf("defs lack %s", id)
		}
	}
	if got := pixelPath([]string{".XX.", "X..X"}, 'X'); got != "M1 0h2v1h-2zM0 1h1v1h-1zM3 1h1v1h-1z" {
		t.Errorf("pixelPath: %q", got)
	}
}

func TestSessionGroupCount(t *testing.T) {
	for _, tc := range []struct {
		lines, more, resting int
		want                 string
	}{{1, 0, 0, "1 session"}, {3, 0, 0, "3 sessions"}, {10, 4, 0, "10 of 14 sessions"}, {2, 0, 2, "2 sessions, +2 resting, still pinned here"}} {
		if got := (sessionGroup{Lines: make([]sessionLine, tc.lines), More: tc.more, Resting: tc.resting}).Count(); got != tc.want {
			t.Errorf("%d+%d+%d: %q, want %q", tc.lines, tc.more, tc.resting, got, tc.want)
		}
	}
}

// An API key (vibemon serve's alone) has no windows and never takes a session: its row has no bars,
// no chart and no crew, and says what it is.
func TestAPIKeyRow(t *testing.T) {
	m := webFixture(t)
	m.state.Accounts = append(m.state.Accounts, panelAccount{UUID: "key:ci", Kind: kindClaude, Email: "ci", Plan: "API key",
		APIKey: true, Error: "API key: used by vibemon serve only"})
	m.watch = newSessionWatch(nil)
	m.sessions = &sessionBook{path: sessionsPath(), entries: map[string]sessionEntry{}}
	if err := recordHistory(map[string]Usage{"a": *m.state.Accounts[0].Usage}, m.state.UpdatedAt.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	body := get(t, m.webHandler(), "/")
	row := rowHTML(t, body, "key:ci")
	for _, want := range []string{`<div class="acct">ci</div></td>`, `<span class="dim">serve only</span>`, "API key"} {
		if !strings.Contains(row, want) {
			t.Errorf("the key's row lacks %q:\n%s", want, row)
		}
	}
	for _, unwanted := range []string{`class="bar"`, `class="crew`, `class="mascot`} {
		if strings.Contains(row, unwanted) {
			t.Errorf("the key's row must not carry %q", unwanted)
		}
	}
	if strings.Contains(body, `<div class="who">ci</div>`) {
		t.Error("a key has no usage to chart")
	}
}

// A client inventing session ids cannot grow the watch past the book's own cap for longer than a
// prune interval, and a request never prunes on its own path: it only starts one beside it.
func TestSessionWatchIsBounded(t *testing.T) {
	w := newSessionWatch(nil)
	w.pruned = time.Now() // no prune starts during the burst
	for i := range sessionBookCap + 50 {
		id := fmt.Sprintf("s%05d", i)
		w.begin(id)
		w.end(id)
	}
	w.begin("old")
	w.end("old")
	w.mu.Lock()
	w.sessions["old"].At = time.Now().Add(-2 * restingAfter)
	w.mu.Unlock()
	if n := len(w.snapshot()); n != sessionBookCap+51 {
		t.Fatalf("%d sessions before the prune, want all %d: a request must not prune", n, sessionBookCap+51)
	}
	w.prune(time.Now())
	got := w.snapshot()
	if _, kept := got["old"]; kept || len(got) > sessionBookCap {
		t.Errorf("after the prune: %d sessions (cap %d), the idle one kept: %v", len(got), sessionBookCap, kept)
	}
}

// A session the proxy sends without placing it (here as the login, the pool unreadable) has no
// entry in the book; the page still shows it, in flight and with its last status, and counts it.
func TestUnplacedSessionShows(t *testing.T) {
	m := webFixture(t)
	m.watch = newSessionWatch(nil)
	m.sessions = &sessionBook{path: sessionsPath(), entries: map[string]sessionEntry{}}
	poolReader = func() (poolView, error) { return poolView{}, errors.New("vault unreadable") }
	t.Cleanup(func() { poolReader = readPoolView })
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("event: message_start\n\n"))
		w.(http.Flusher).Flush()
		<-release
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	read := func() (proxyCreds, error) { return proxyCreds{token: "tok", email: "a@x.io"}, nil }
	p := httptest.NewServer(newAuthProxy(u, read, proxyHooks{watch: m.watch}, m.sessions))
	defer p.Close()

	req, _ := http.NewRequest(http.MethodPost, p.URL+"/v1/messages", strings.NewReader("{}"))
	req.Header.Set(sessionHeader, "0ddba11a-unplaced")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	if m.sessions.has("0ddba11a-unplaced") {
		t.Fatal("the session must go out unplaced for this test")
	}
	v := m.sessionsView(m.state, time.Now())
	last := v.Groups[len(v.Groups)-1]
	if last.Email != "not placed on an account" || len(last.Lines) != 1 || last.Lines[0].Short != "0ddba11a" || last.Lines[0].State != stateWorking || v.Live != 1 {
		t.Fatalf("unplaced group %+v, live %d", last, v.Live)
	}
	close(release)
	resp.Body.Close()
	waitFor(t, func() bool { return m.watch.snapshot()["0ddba11a-unplaced"].InFlight == 0 })
	body := get(t, m.webHandler(), "/")
	if !strings.Contains(body, "not placed on an account") || !strings.Contains(body, `<span class="mono">0ddba11a</span>`) ||
		!strings.Contains(body, `title="200 OK">200</span>`) || !strings.Contains(body, "1 live on the auth proxy") {
		t.Error("the page lists the unplaced session with its status and counts it")
	}
}

// A flood of invented ids inside one prune window starts a prune early, once the map holds twice
// the cap, rather than waiting out the window: the map never holds much more than twice the cap.
func TestSessionWatchPrunesAFloodEarly(t *testing.T) {
	w := newSessionWatch(nil)
	w.pruned = time.Now() // the window is closed for the whole flood
	for i := range 2*sessionBookCap + 10 {
		id := fmt.Sprintf("f%06d", i)
		w.begin(id)
		w.end(id)
	}
	waitFor(t, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return !w.pruning
	})
	// The early prune cut the map to the cap; what came after it is all that is above.
	if n := len(w.snapshot()); n > sessionBookCap+10 {
		t.Errorf("%d sessions held after a flood of %d, cap %d", n, 2*sessionBookCap+10, sessionBookCap)
	}
}

// A session that starts or ends a request keeps its place in its crew and in the detail: places go
// by id, so nothing beside it moves.
func TestSessionsKeepTheirPlaces(t *testing.T) {
	m := webFixture(t)
	now := time.Now()
	m.watch = newSessionWatch(nil)
	m.sessions = &sessionBook{path: sessionsPath(), entries: map[string]sessionEntry{
		"cccccccc-3": {Account: "a", Seen: now.Add(-time.Minute)},
		"aaaaaaaa-1": {Account: "a", Seen: now.Add(-3 * time.Minute)},
		"bbbbbbbb-2": {Account: "a", Seen: now.Add(-20 * time.Minute)},
	}}
	order := func() (crew, detail string) {
		v := m.sessionsView(m.state, time.Now())
		for _, l := range v.Crews["a"].Shown {
			crew += l.Short[:1] + l.State[:1]
		}
		for _, l := range v.Groups[0].Lines {
			detail += l.Short[:1]
		}
		return crew, detail
	}
	if crew, detail := order(); crew != "aabica" || detail != "abc" {
		t.Fatalf("before: crew %s, detail %s", crew, detail)
	}
	m.watch.begin("bbbbbbbb-2")
	if crew, detail := order(); crew != "aabwca" || detail != "abc" {
		t.Errorf("b at work: crew %s, detail %s; b keeps its place", crew, detail)
	}
}
