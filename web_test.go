package main

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

func webFixture(t *testing.T) *monitor {
	t.Helper()
	sandbox(t)
	now := time.Now()
	in5h, in3d := now.Add(5*time.Hour), now.Add(3*24*time.Hour)
	return &monitor{state: panelState{UpdatedAt: now, Accounts: []panelAccount{
		{UUID: "a", Kind: kindClaude, Email: "a@x.io", Plan: "Ultra", Active: true, HasLogin: true, HasToken: true, Turns: 3, Sessions: 2,
			Usage: &Usage{Session: Gauge{Label: "Session", Percent: 46, Severity: "normal", ResetsAt: &in5h},
				Weekly: Gauge{Label: "Weekly", Percent: 63, Severity: "normal", ResetsAt: &in3d},
				Scoped: &Gauge{Label: "Fable", Percent: 97, Severity: "critical", ResetsAt: &in3d}, FetchedAt: now}},
		{UUID: "b", Kind: kindClaude, Email: "b@x.io", Plan: "Pro", HasLogin: true, Rank: 2,
			Usage: &Usage{Session: Gauge{Label: "Session"}, Weekly: Gauge{Label: "Weekly", Percent: 82, ResetsAt: &in3d}, FetchedAt: now}},
		{UUID: "codex:c@x.io", Kind: kindCodex, Email: "c@x.io", Plan: "ChatGPT · pro", HasLogin: true, HasToken: true,
			Usage: &Usage{Session: Gauge{Label: "Session"}, Weekly: Gauge{Label: "Weekly", Percent: 8, ResetsAt: &in3d},
				Extra: []Gauge{{Label: "gpt-reserve", Percent: 0}}, FetchedAt: now}},
	}}}
}

func get(t *testing.T, h http.Handler, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = "127.0.0.1:6660"
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	return rec.Body.String()
}

func post(t *testing.T, h http.Handler, path, form string, htmx bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Host = "127.0.0.1:6660"
	if htmx {
		req.Header.Set("HX-Request", "true")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func headers(body string) []string {
	var out []string
	table := body[strings.Index(body, `id="accounts"`):]
	table = table[:strings.Index(table, "</section>")]
	for _, m := range regexp.MustCompile(`<th[^>]*>([^<]*)</th>`).FindAllStringSubmatch(table, -1) {
		out = append(out, m[1])
	}
	return out
}

// The column picker is the whole point of the page: what it saves is what the next render shows.
func TestWebColumnsPersist(t *testing.T) {
	m := webFixture(t)
	h := m.webHandler()

	got := headers(get(t, h, "/"))
	if strings.Join(got, ",") != "Account,Plan,Status,5h window,Weekly,Fable,Turns / 1h,Sessions" {
		t.Fatalf("default columns: %v", got)
	}
	if rec := post(t, h, "/range", "range=7d", true); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /range: %d %s", rec.Code, rec.Body)
	}
	if rec := post(t, h, "/view", "col=weekly&col=email&col=bogus", true); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /view: %d %s", rec.Code, rec.Body)
	}
	// Catalogue order wins over form order, and unknown ids are dropped.
	if got := headers(get(t, h, "/")); strings.Join(got, ",") != "Account,Weekly" {
		t.Fatalf("after reload: %v", got)
	}
	p := loadPrefs().Web
	if !p.Configured || p.Range != "7d" || len(p.Charts) != 0 {
		t.Fatalf("the column form must keep the range it does not carry: %+v", p)
	}

	// Saved with nothing ticked means an empty table, not the defaults back.
	post(t, h, "/view", "", true)
	if got := headers(get(t, h, "/")); len(got) != 0 {
		t.Fatalf("empty selection rendered %v", got)
	}
}

// The range switch saves the range alone, through updatePrefs: an unconfigured page keeps its
// default columns, and an unknown range falls back to the default.
func TestWebRangeSaved(t *testing.T) {
	m := webFixture(t)
	h := m.webHandler()
	for _, tc := range []struct{ form, want string }{{"range=3d", "3d"}, {"range=1h", "1h"}, {"range=99y", "24h"}} {
		if rec := post(t, h, "/range", tc.form, true); rec.Code != http.StatusNoContent {
			t.Fatalf("POST /range %s: %d", tc.form, rec.Code)
		}
		p := loadPrefs().Web
		if p.Range != tc.want || p.Configured {
			t.Errorf("%s saved %+v, want range %s and the columns untouched", tc.form, p, tc.want)
		}
		body := get(t, h, "/")
		if !strings.Contains(body, `id="range-`+tc.want+`" name="range" value="`+tc.want+`" hx-post="/range" hx-swap="none" aria-pressed="true"`) {
			t.Errorf("%s: the switch does not mark %s as pressed", tc.form, tc.want)
		}
		if strings.Count(body, `aria-pressed="true"`) != 1 {
			t.Errorf("%s: exactly one range is pressed", tc.form)
		}
	}
	if len(headers(get(t, h, "/"))) != len(defaultColumns) {
		t.Error("saving a range must not configure the columns")
	}
}

func TestWebRendersState(t *testing.T) {
	m := webFixture(t)
	body := get(t, m.webHandler(), "/")
	for _, want := range []string{`class="email">a@x.io`, `<span class="rank" title="place in the order auto-switch and the auth proxy move in">2</span>b@x.io`, "<th>Fable</th>", `<span class="pct">97%</span>`, `class="gauge warning"`, "Codex · ChatGPT", "polled ",
		`title="sessions on the auth proxy in the last hour">2</td>`, `id="` + fragmentID("row", "a") + `"`, `resets in <time data-until="`} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	// A window the account does not have is a dash, never a healthy 0%.
	if strings.Count(body, `<span class="dim">-</span>`) < 2 {
		t.Error("codex and parked accounts should show a dash for their missing session window")
	}
	if strings.Contains(body, "@x.io\"") || strings.Contains(body, `id="a"`) {
		t.Error("element ids must not carry an email or a vault key")
	}
}

// A reserve is marked on the bars of every window it gates (session, weekly, the Claude per-model
// one), where the pool stops.
func TestWebMarksTheReserve(t *testing.T) {
	m := webFixture(t)
	m.state.Accounts[1].Reserve = 25
	body := get(t, m.webHandler(), "/")
	marker := `<b class="keep" style="left:75%" title="25% kept in reserve"></b>`
	if n := strings.Count(body, marker); n != 1 {
		t.Errorf("b's weekly bar must carry one marker (its session window is absent), found %d", n)
	}
	if n := strings.Count(body, `class="keep"`); n != 1 {
		t.Errorf("only b has a reserve, found %d markers", n)
	}
	m.state.Accounts[0].Reserve = 10
	if n := strings.Count(get(t, m.webHandler(), "/"), `style="left:90%" title="10% kept in reserve"`); n != 3 {
		t.Errorf("a's session, weekly and Fable bars must each carry the marker, found %d", n)
	}
}

func TestWebGuards(t *testing.T) {
	m := webFixture(t)
	h := m.webHandler()
	for _, path := range []string{"/view", "/range", "/refresh"} {
		if rec := post(t, h, path, "col=email&range=7d", false); rec.Code != http.StatusForbidden {
			t.Errorf("POST %s without the htmx header must be refused, got %d", path, rec.Code)
		}
	}
	for _, path := range []string{"/", "/view", "/events", "/htmx.min.js"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = "evil.example:6660"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("GET %s with a foreign Host must be refused, got %d", path, rec.Code)
		}
	}
	if got := loadPrefs().Web; got.Range != "" || got.Configured {
		t.Errorf("a refused POST saved %+v", got)
	}
}

// The fallback fragment carries the header stamp out of band, so the "polled" time moves with it.
func TestWebFragmentSwapsStamp(t *testing.T) {
	m := webFixture(t)
	body := get(t, m.webHandler(), "/view")
	if !strings.Contains(body, `id="stamp" class="stamp num" hx-swap-oob="true">polled `) {
		t.Fatalf("fragment lacks the out-of-band stamp:\n%s", body[len(body)-300:])
	}
	if strings.Count(get(t, m.webHandler(), "/"), `id="stamp"`) != 1 {
		t.Error("the full page must carry the stamp exactly once")
	}
}

func TestSentFragmentsUpdate(t *testing.T) {
	sf := newSentFragments()
	row1 := `<tr id="r1">one <time data-until="9">5m</time></tr>`
	page := func(row2, chart, stamp, extraRow string) []section {
		rows := []fragment{{"r1", row1}, {"r2", `<tr id="r2">` + row2 + `</tr>`}}
		if extraRow != "" {
			rows = append(rows, fragment{"r3", extraRow})
		}
		html := `<section id="accounts"><table>`
		for _, r := range rows {
			html += "\n  " + r.HTML
		}
		return []section{
			{ID: "stamp", HTML: `<span id="stamp">` + stamp + `</span>`},
			{ID: "accounts", HTML: html + "</table></section>", Parts: rows},
			{ID: "charts", HTML: `<section id="charts">` + chart + `</section>`, Parts: []fragment{{"c1", chart}}},
		}
	}
	first := sf.update(page("two", `<div id="c1">x</div>`, "1", ""))
	for _, id := range []string{`id="stamp"`, `id="accounts"`, `id="charts"`} {
		if !strings.Contains(first, id) {
			t.Errorf("the first send must carry every section, lacks %s", id)
		}
	}
	if got := sf.update(page("two", `<div id="c1">x</div>`, "1", "")); got != "" {
		t.Errorf("nothing changed, sent %q", got)
	}
	// A countdown's text is the browser's to tick: a later render is not a change for it.
	ticked := page("two", `<div id="c1">x</div>`, "1", "")
	ticked[1].HTML = strings.Replace(ticked[1].HTML, ">5m<", ">4m<", 1)
	ticked[1].Parts[0].HTML = strings.Replace(ticked[1].Parts[0].HTML, ">5m<", ">4m<", 1)
	if got := sf.update(ticked); got != "" {
		t.Errorf("a ticked countdown went out: %q", got)
	}
	if got := sf.update(page("TWO", `<div id="c1">x</div>`, "1", "")); got != "<tr id=\"r2\">TWO</tr>\n" {
		t.Errorf("one row changed, sent %q", got)
	}
	if got := sf.update(page("TWO", `<div id="c1">x</div>`, "2", "")); got != "<span id=\"stamp\">2</span>\n" {
		t.Errorf("the stamp changed, sent %q", got)
	}
	if got := sf.update(page("TWO", `<div id="c1">x</div>`, "2", `<tr id="r3">new</tr>`)); !strings.HasPrefix(got, `<section id="accounts">`) {
		t.Errorf("a new row sends the section whole, sent %q", got)
	}
	changedOutside := page("TWO", `<div id="c1">x</div>`, "2", `<tr id="r3">new</tr>`)
	changedOutside[2].HTML = `<section id="charts" data-range="7d"><div id="c1">x</div></section>`
	if got := sf.update(changedOutside); !strings.HasPrefix(got, `<section id="charts" data-range="7d">`) {
		t.Errorf("a change outside every part sends the section whole, sent %q", got)
	}
	both := page("THREE", `<div id="c1">x</div>`, "2", `<tr id="r3">newer</tr>`)
	both[2] = changedOutside[2]
	if got := sf.update(both); got != "<tr id=\"r2\">THREE</tr>\n<tr id=\"r3\">newer</tr>\n" {
		t.Errorf("two rows changed, sent %q", got)
	}
}

// streamClient reads swap events off a running dashboard.
type streamClient struct {
	t      *testing.T
	events chan string
}

func openStream(t *testing.T, srv *httptest.Server) *streamClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/events", nil)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("GET /events: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	c := &streamClient{t: t, events: make(chan string, 16)}
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
		var data []string
		for sc.Scan() {
			switch line := sc.Text(); {
			case strings.HasPrefix(line, "data: "):
				data = append(data, strings.TrimPrefix(line, "data: "))
			case line == "" && data != nil:
				c.events <- strings.Join(data, "\n")
				data = nil
			}
		}
		close(c.events)
	}()
	t.Cleanup(func() {
		cancel()
		for range c.events {
		}
	})
	return c
}

func (c *streamClient) next() string {
	c.t.Helper()
	select {
	case ev, ok := <-c.events:
		if !ok {
			c.t.Fatal("stream closed")
		}
		return ev
	case <-time.After(3 * time.Second):
		c.t.Fatal("no event within 3s")
	}
	return ""
}

func topIDs(html string) []string {
	var ids []string
	for _, line := range strings.Split(html, "\n") {
		// A fragment starts a line; the elements inside one are indented, or headings.
		if m := regexp.MustCompile(`^<(?:section|div|span|tr) id="([^"]+)"`).FindStringSubmatch(line); m != nil {
			ids = append(ids, m[1])
		}
	}
	return ids
}

// The stream sends every section on connect, then only what changed: one row for one account's
// numbers, the sessions for a request passing the proxy, and of a session id only its first 8
// characters.
func TestWebEventsStream(t *testing.T) {
	m := webFixture(t)
	m.watch = newSessionWatch(webWake)
	m.sessions = &sessionBook{path: sessionsPath(), entries: map[string]sessionEntry{}}
	srv := httptest.NewServer(m.webHandler())
	t.Cleanup(srv.Close) // after the stream's own cleanup has hung up: Close waits for open requests
	s := openStream(t, srv)

	first := s.next()
	if got := strings.Join(topIDs(first), " "); got != "stamp notice accounts sessions charts" {
		t.Fatalf("the first event must carry every section, got %q", got)
	}

	m.mu.Lock()
	accounts := append([]panelAccount(nil), m.state.Accounts...)
	u := *accounts[1].Usage
	u.Weekly.Percent = 88
	accounts[1].Usage = &u
	m.state.Accounts = accounts
	m.publish()
	m.mu.Unlock()
	if got := topIDs(s.next()); len(got) != 1 || got[0] != fragmentID("row", "b") {
		t.Fatalf("b's numbers changed, so only b's row goes out, got %v", got)
	}

	const id = "5e551017-aaaa-4bbb-8ccc-0123456789ab"
	m.sessions.mu.Lock()
	m.sessions.entries[id] = sessionEntry{Account: "a", Seen: time.Now()}
	m.sessions.mu.Unlock()
	m.watch.begin(id)
	ev := s.next()
	if got := topIDs(ev); len(got) != 1 || got[0] != "sessions" {
		t.Fatalf("a request passing the proxy sends the sessions only, got %v", got)
	}
	if !strings.Contains(ev, `<span class="mono">5e551017</span>`) || !strings.Contains(ev, "in flight") {
		t.Errorf("the session must show by its short id, in flight:\n%s", ev)
	}
	if strings.Contains(ev, id) || strings.Contains(ev, id[:9]) {
		t.Error("more of the session id than its first 8 characters went out")
	}
	m.watch.answered(id, http.StatusTooManyRequests)
	m.watch.end(id)
	ev = s.next()
	if !strings.Contains(ev, `<span class="status warning">429</span>`) {
		// The answer and the end may fold into one send or arrive in two.
		ev = s.next()
	}
	if !strings.Contains(ev, `<span class="status warning">429</span>`) || strings.Contains(ev, "in flight") {
		t.Errorf("after the answer the session is idle with its status:\n%s", ev)
	}

	// A saved range goes to every open stream as the charts section, whole.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/range", strings.NewReader("range=6h"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	resp, err := srv.Client().Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /range: %v %v", err, resp)
	}
	resp.Body.Close()
	if ev := s.next(); !strings.HasPrefix(ev, `<section id="charts" aria-labelledby="charts-title" data-range="6h"`) {
		t.Errorf("the range change must send the charts section whole, got %.120q", ev)
	}
}

// Wakes closer together than webMinGap fold into one send, and a closed stream leaves no client.
func TestWebEventsCoalesce(t *testing.T) {
	m := webFixture(t)
	m.watch = newSessionWatch(webWake)
	m.sessions = &sessionBook{path: sessionsPath(), entries: map[string]sessionEntry{}}
	srv := httptest.NewServer(m.webHandler())
	s := openStream(t, srv)
	s.next()
	start := time.Now()
	for i := range 20 {
		id := fmt.Sprintf("burst%03d-session", i)
		m.sessions.mu.Lock()
		m.sessions.entries[id] = sessionEntry{Account: "a", Seen: time.Now()}
		m.sessions.mu.Unlock()
		m.watch.begin(id)
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(2 * webMinGap)
	elapsed := time.Since(start)
	sends := 0
	for drained := false; !drained; {
		select {
		case <-s.events:
			sends++
		default:
			drained = true
		}
	}
	if limit := int(elapsed/webMinGap) + 1; sends > limit || sends == 0 {
		t.Errorf("20 requests in %s went out as %d sends, want 1 to %d", elapsed.Round(time.Millisecond), sends, limit)
	}
	srv.CloseClientConnections()
	srv.Close()
	webClients.Lock()
	defer webClients.Unlock()
	if len(webClients.m) != 0 {
		t.Error("a closed stream must unregister its client")
	}
}

func TestSessionsView(t *testing.T) {
	m := webFixture(t)
	now := time.Now()
	m.watch = newSessionWatch(nil)
	m.sessions = &sessionBook{path: sessionsPath(), entries: map[string]sessionEntry{
		"aaaaaaaa-1111": {Account: "a", Seen: now.Add(-5 * time.Minute)},
		"bbbbbbbb-2222": {Account: "a", Seen: now.Add(-30 * time.Second)},
		"cccccccc-3333": {Account: "b", Seen: now.Add(-2 * time.Hour)}, // idle past the hour
		"dddddddd-4444": {Account: "gone", Seen: now.Add(-time.Minute)},
	}}
	m.watch.begin("aaaaaaaa-1111")
	m.watch.begin("bbbbbbbb-2222")
	m.watch.answered("bbbbbbbb-2222", 200)
	m.watch.end("bbbbbbbb-2222")
	m.watch.begin("")

	v := m.sessionsView(m.state, time.Now())
	if v.FromFile || len(v.Groups) != 2 || v.Groups[0].Email != "a@x.io" || v.Groups[1].Email != "an account no longer stored" {
		t.Fatalf("groups: %+v", v.Groups)
	}
	a := v.Groups[0].Lines
	if len(a) != 2 || a[0].Short != "aaaaaaaa" || a[0].InFlight != 1 || a[1].Short != "bbbbbbbb" || a[1].Status != 200 {
		t.Errorf("a's sessions, in flight first: %+v", a)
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
	if !v.FromFile || v.Loose != nil || len(v.Groups) != 2 {
		t.Fatalf("from the file: %+v", v)
	}
	for _, l := range v.Groups[0].Lines {
		if l.InFlight != 0 || l.Status != 0 {
			t.Errorf("the file knows nothing in flight: %+v", l)
		}
	}
	body := get(t, m.webHandler(), "/")
	if !strings.Contains(body, "from sessions.json") || strings.Contains(body, "aaaaaaaa-1111") {
		t.Error("the file view must say where it comes from and show short ids only")
	}
}

func TestSessionGroupCount(t *testing.T) {
	for _, tc := range []struct {
		lines, more int
		want        string
	}{{1, 0, "1 session"}, {3, 0, "3 sessions"}, {10, 4, "10 of 14 sessions"}} {
		if got := (sessionGroup{Lines: make([]sessionLine, tc.lines), More: tc.more}).Count(); got != tc.want {
			t.Errorf("%d+%d: %q, want %q", tc.lines, tc.more, got, tc.want)
		}
	}
}

func TestBuildCharts(t *testing.T) {
	m := webFixture(t)
	now := time.Now()
	r := rangeOf("6h")
	samples := []sample{
		{At: now.Add(-7 * time.Hour), Account: "a", Gauges: map[string]float64{"Session": 90, "Weekly": 50}}, // out of range
		{At: now.Add(-90 * time.Minute), Account: "a", Gauges: map[string]float64{"Session": 20, "Weekly": 60, "Fable": 80}},
		{At: now.Add(-1 * time.Hour), Account: "a", Gauges: map[string]float64{"Session": 46, "Weekly": 63, "Fable": 97}},
		{At: now.Add(time.Minute), Account: "a", Gauges: map[string]float64{"Session": 99}}, // after the poll
		{At: now.Add(-1 * time.Hour), Account: "codex:c@x.io", Gauges: map[string]float64{"Session": 0, "Weekly": 8}},
	}
	flat := func(rows []chartRow) (names []string, first chart) {
		for _, row := range rows {
			for _, c := range row.Charts {
				names = append(names, row.Email+"/"+c.Title)
			}
		}
		if len(rows) > 0 {
			first = rows[0].Charts[0]
		}
		return names, first
	}
	names, session := flat(buildCharts(m.state, samples, setOf([]string{"session", "weekly"}), r, now))
	// One row per account with history, b@x.io has none and gets no row.
	if strings.Join(names, " ") != "a@x.io/5h window a@x.io/Weekly c@x.io/Weekly" {
		t.Fatalf("charts: %v", names)
	}
	if len(session.Lines) != 1 || strings.Count(session.Lines[0], ",") != 2 {
		t.Errorf("session chart should carry the 2 in-range points, got %q", session.Lines)
	}
	if session.EndY != yOf(46) || session.EndX != plotX1-(plotX1-plotX0)/6 {
		t.Errorf("end marker at %.1f,%.1f", session.EndX, session.EndY)
	}
	if len(session.Ticks) < 5 || len(session.Ticks) > 7 {
		t.Errorf("6h range should carry about six hourly ticks, got %d", len(session.Ticks))
	}
	if session.ID != fragmentID("chart", "a", "Session") || session.Since != now.Add(-6*time.Hour).UnixMilli() || session.AsOf != now.UnixMilli() {
		t.Errorf("chart id and axis: %+v", session)
	}
	if session.Reserve != 0 || session.Schedule == nil || session.Pace.Label() == "" {
		t.Errorf("without a reserve: no budget line, a schedule and a pace: %+v", session)
	}
	names, model := flat(buildCharts(m.state, samples, setOf([]string{"model"}), r, now))
	if len(names) != 1 || model.Title != "Fable" || model.Class != "critical" {
		t.Fatalf("per-model charts: %v %+v", names, model)
	}
}

// A reserve draws the budget line on the gating windows only, and the schedule ends at the budget.
func TestBuildChartsWithReserve(t *testing.T) {
	m := webFixture(t)
	now := time.Now()
	m.state.Accounts[0].Reserve = 25
	m.state.Accounts[2].Reserve = 40
	m.state.Accounts[2].Usage.Extra = []Gauge{{Label: "gpt-5", Percent: 30, ResetsAt: ptr(now.Add(time.Hour)), WindowSeconds: 7200}}
	samples := []sample{
		{At: now.Add(-time.Hour), Account: "a", Gauges: map[string]float64{"Session": 40, "Weekly": 60, "Fable": 90}},
		{At: now.Add(-time.Hour), Account: "codex:c@x.io", Gauges: map[string]float64{"Weekly": 8, "gpt-5": 30}},
	}
	rows := buildCharts(m.state, samples, setOf([]string{"session", "weekly", "model"}), rangeOf("24h"), now)
	byTitle := map[string]chart{}
	for _, row := range rows {
		for _, c := range row.Charts {
			byTitle[row.Email+"/"+c.Title] = c
		}
	}
	for _, name := range []string{"a@x.io/5h window", "a@x.io/Weekly", "a@x.io/Fable"} {
		if c := byTitle[name]; c.Reserve != 25 || c.BudgetY != yOf(75) || c.KeptHeight() != yOf(75)-plotY0 {
			t.Errorf("%s: budget line %+v", name, c)
		}
	}
	if c := byTitle["c@x.io/gpt-5"]; c.Reserve != 0 || c.Schedule == nil {
		t.Errorf("a Codex per-model limit never gates: no reserve, but its own window's schedule: %+v", c)
	}
	// a's weekly resets in 3 days: 4 of its 7 days are behind it, so the schedule ends at 4/7 of 75.
	if s := byTitle["a@x.io/Weekly"].Schedule; s == nil || s.X2 != plotX1 || abs(s.Y2-yOf(75*4.0/7)) > 0.01 {
		t.Errorf("weekly schedule %+v, want it to end at %.2f", s, yOf(75*4.0/7))
	}
	// A 5% reserve leaves no room for the label above the line; it goes under it.
	m.state.Accounts[0].Reserve = 5
	rows = buildCharts(m.state, samples, setOf([]string{"weekly"}), rangeOf("24h"), now)
	if c := rows[0].Charts[0]; c.KeepLabelY <= c.BudgetY {
		t.Errorf("label at %.1f, line at %.1f", c.KeepLabelY, c.BudgetY)
	}
	for _, s := range samples {
		if err := recordHistory(map[string]Usage{s.Account: {Weekly: Gauge{Label: "Weekly", Percent: s.Gauges["Weekly"]}}}, s.At); err != nil {
			t.Fatal(err)
		}
	}
	body := get(t, m.webHandler(), "/")
	if !strings.Contains(body, `<text class="keep"`) || !strings.Contains(body, "keep 5%") || !strings.Contains(body, `class="kept"`) {
		t.Error("the page must draw the kept band and its label")
	}
}

func ptr[T any](v T) *T { return &v }

func abs(f float64) float64 { return max(f, -f) }

func TestSchedule(t *testing.T) {
	asOf := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	since := asOf.Add(-24 * time.Hour)
	at := func(d time.Duration) *time.Time { t := asOf.Add(d); return &t }
	for _, tc := range []struct {
		name   string
		reset  *time.Time
		length time.Duration
		budget float64
		want   *segment
	}{
		// Started 3 h ago, inside the range: from 0 at its start to 3/5 of the budget now.
		{"inside", at(2 * time.Hour), 5 * time.Hour, 100, &segment{xOf(asOf.Add(-3*time.Hour), since, asOf), yOf(0), plotX1, yOf(60)}},
		{"reserve", at(2 * time.Hour), 5 * time.Hour, 75, &segment{xOf(asOf.Add(-3*time.Hour), since, asOf), yOf(0), plotX1, yOf(45)}},
		// Started 4 days ago, before the range: clipped at its left edge, at 3 of 7 days' share.
		{"clipped", at(3 * 24 * time.Hour), 7 * 24 * time.Hour, 100, &segment{plotX0, yOf(100 * 3.0 / 7), plotX1, yOf(100 * 4.0 / 7)}},
		{"no reset", nil, 5 * time.Hour, 100, nil},
		{"reset past", at(-time.Minute), 5 * time.Hour, 100, nil},
		{"no length", at(time.Hour), 0, 100, nil},
		{"starts after now", at(6 * time.Hour), 5 * time.Hour, 100, nil},
	} {
		got := schedule(Gauge{ResetsAt: tc.reset}, tc.length, tc.budget, since, asOf)
		if (got == nil) != (tc.want == nil) {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
			continue
		}
		if got != nil && (abs(got.X1-tc.want.X1) > 1e-9 || abs(got.Y1-tc.want.Y1) > 1e-9 || abs(got.X2-tc.want.X2) > 1e-9 || abs(got.Y2-tc.want.Y2) > 1e-9) {
			t.Errorf("%s: got %+v, want %+v", tc.name, *got, *tc.want)
		}
	}
}

func TestPaceOf(t *testing.T) {
	for _, tc := range []struct {
		pace            float64
		text, word, cls string
	}{
		{-0.2, "", "budget spent", "critical"},
		{0.5, "pace 0.5", "ahead", "ahead"},
		{1, "pace 1.0", "on schedule", ""},
		{1.04, "pace 1.0", "on schedule", ""},
		{2.26, "pace 2.3", "behind", "behind"},
		{37.4, "pace 37", "behind", "behind"},
	} {
		if got := paceOf(tc.pace); got != (paceNote{tc.text, tc.word, tc.cls}) {
			t.Errorf("%.2f: %+v", tc.pace, got)
		}
	}
}

// Every range spans what its name says, with ticks on wall-clock marks in German format, and in a
// DST week the day marks stay on midnight.
func TestRangesTicks(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no tz database:", err)
	}
	local := time.Local
	time.Local = berlin
	defer func() { time.Local = local }()

	asOf := time.Date(2026, 11, 4, 13, 37, 0, 0, berlin) // ten days after the end of summer time
	clock, day := regexp.MustCompile(`^\d\d:\d\d$`), regexp.MustCompile(`^\d\d\.\d\d\.$`)
	for _, tc := range []struct {
		id         string
		span       time.Duration
		minN, maxN int
		dayLabels  bool
	}{
		{"1h", time.Hour, 6, 6, false},
		{"6h", 6 * time.Hour, 6, 6, false},
		{"12h", 12 * time.Hour, 6, 6, false}, // 01:37 to 13:37: no midnight in it
		{"24h", 24 * time.Hour, 6, 6, true},
		{"3d", 72 * time.Hour, 6, 6, true},
		{"7d", 7 * 24 * time.Hour, 7, 7, true},
		{"14d", 14 * 24 * time.Hour, 7, 7, true},
	} {
		r := rangeOf(tc.id)
		if r.ID != tc.id || r.Span != tc.span {
			t.Errorf("%s: %+v", tc.id, r)
			continue
		}
		since := asOf.Add(-r.Span)
		ts := ticks(since, asOf, r)
		if len(ts) < tc.minN || len(ts) > tc.maxN {
			t.Errorf("%s: %d ticks %v", tc.id, len(ts), ts)
		}
		sawDay := false
		for i, k := range ts {
			if k.X < plotX0 || k.X > plotX1 || i > 0 && k.X <= ts[i-1].X {
				t.Errorf("%s: tick %d at %.1f out of order or outside the plot", tc.id, i, k.X)
			}
			switch {
			case day.MatchString(k.Label):
				sawDay = true
			case clock.MatchString(k.Label) && r.Step < 24*time.Hour:
			default:
				t.Errorf("%s: label %q", tc.id, k.Label)
			}
		}
		if sawDay != tc.dayLabels {
			t.Errorf("%s: day labels %v, want %v (%v)", tc.id, sawDay, tc.dayLabels, ts)
		}
	}
	// 14 days back crosses the end of summer time (25.10.2026); every day mark is midnight.
	for _, k := range ticks(asOf.Add(-14*24*time.Hour), asOf, rangeOf("7d")) {
		if !day.MatchString(k.Label) {
			t.Errorf("day tick %q", k.Label)
		}
	}
	r := rangeOf("14d")
	since := asOf.Add(-r.Span)
	for _, k := range ticks(since, asOf, r) {
		at := since.Add(time.Duration((k.X - plotX0) / (plotX1 - plotX0) * float64(r.Span)))
		if h := at.In(berlin).Hour(); h != 0 && h != 23 { // float rounding may land a hair before midnight
			t.Errorf("14d tick %s at %s, not on midnight", k.Label, at.In(berlin))
		}
	}
}

func TestDownsampleKeepsShape(t *testing.T) {
	asOf := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	since := asOf.Add(-14 * 24 * time.Hour)
	var pts []point
	for at := since; !at.After(asOf); at = at.Add(3 * time.Minute) {
		// A 5 h sawtooth: climbs to 99 and drops to 0 at every reset.
		phase := at.Sub(since) % (5 * time.Hour)
		pts = append(pts, point{at, 99 * float64(phase) / float64(5*time.Hour)})
	}
	out := downsample(pts, since, asOf, chartBuckets)
	if len(out) > 2*chartBuckets+2 || len(out) < chartBuckets {
		t.Fatalf("%d samples became %d points, want at most %d", len(pts), len(out), 2*chartBuckets+2)
	}
	if out[0] != pts[0] || out[len(out)-1] != pts[len(pts)-1] {
		t.Error("the first and the newest sample must survive")
	}
	lo, hi := 100.0, 0.0
	for i, p := range out {
		lo, hi = min(lo, p.pct), max(hi, p.pct)
		if i > 0 && !p.at.After(out[i-1].at) {
			t.Fatal("points must stay in time order")
		}
	}
	if lo != 0 || hi < 98 {
		t.Errorf("the resets' lows and highs must survive, got %.1f to %.1f", lo, hi)
	}
	if short := pts[:100]; len(downsample(short, since, asOf, chartBuckets)) != 100 {
		t.Error("a series under the budget is kept whole")
	}

	gappy := []point{{since, 1}, {since.Add(3 * time.Minute), 2}, {since.Add(3 * time.Hour), 3}, {since.Add(3*time.Hour + 3*time.Minute), 4}}
	if runs := stretches(gappy); len(runs) != 2 || len(runs[0]) != 2 || len(runs[1]) != 2 {
		t.Errorf("a gap of more than %s breaks the line: %v", chartGap, runs)
	}
	// A sample alone between two gaps is still drawn: a zero-length line with round caps is a dot.
	if got := polyline(gappy[:1], since, asOf); got != "28.00,85.20 28.00,85.20" {
		t.Errorf("a lone sample: %q", got)
	}
}

func TestChartsAreCached(t *testing.T) {
	m := webFixture(t)
	now := m.state.UpdatedAt
	if err := recordHistory(map[string]Usage{"a": *m.state.Accounts[0].Usage}, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	first := cachedCharts(m.state, defaultCharts, rangeOf("24h"), now)
	if len(first) != 1 {
		t.Fatalf("charts: %v", first)
	}
	if again := cachedCharts(m.state, defaultCharts, rangeOf("24h"), now.Add(time.Minute)); &again[0] != &first[0] {
		t.Error("nothing changed, the charts must come from the cache")
	}
	if err := recordHistory(map[string]Usage{"b": *m.state.Accounts[1].Usage}, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if rows := cachedCharts(m.state, defaultCharts, rangeOf("24h"), now); len(rows) != 2 {
		t.Errorf("a new sample in the history must rebuild the charts, got %d rows", len(rows))
	}
}

// webShowcase is the fixture the preview, the browser test and the screenshots render: two weeks of
// history with a night the monitor was off, a reserve, sessions on the proxy, one of them in flight,
// and the Codex proxy's sticky account.
func webShowcase(t *testing.T) *monitor {
	t.Helper()
	m := webFixture(t)
	now := m.state.UpdatedAt
	resets := map[string]time.Time{"session": now.Add(2 * time.Hour), "week": now.Add(3 * 24 * time.Hour)}
	a := &m.state.Accounts[0]
	a.Reserve = 25
	a.Usage.Session.Percent, a.Usage.Session.ResetsAt = 52, ptr(resets["session"])
	m.state.Accounts[2].Usage.Extra = nil

	// ramp is a window's usage at at: climbing from 0 at its start to peak at its end, a different
	// peak per window, and exactly now's number in the current one.
	ramp := func(at time.Time, reset time.Time, length time.Duration, current float64) float64 {
		n := int(reset.Sub(at) / length)
		end := reset.Add(-time.Duration(n) * length)
		share := 1 - float64(end.Sub(at))/float64(length)
		if n == 0 {
			return current * share / (1 - float64(reset.Sub(now))/float64(length))
		}
		return min(float64(40+(n*37)%60), 100) * share
	}
	off := func(at time.Time) bool { // the night the monitor was not running
		return at.After(now.Add(-5*24*time.Hour-8*time.Hour)) && at.Before(now.Add(-5*24*time.Hour))
	}
	for i := 14 * 480; i >= 0; i-- {
		at := now.Add(-time.Duration(i) * 3 * time.Minute)
		if off(at) {
			continue
		}
		polled := map[string]Usage{
			"a": {Session: Gauge{Label: "Session", Percent: ramp(at, resets["session"], 5*time.Hour, 52)},
				Weekly: Gauge{Label: "Weekly", Percent: ramp(at, resets["week"], 7*24*time.Hour, 63)},
				Scoped: &Gauge{Label: "Fable", Percent: ramp(at, resets["week"], 7*24*time.Hour, 97)}},
			"codex:c@x.io": {Session: Gauge{Label: "Session"}, Weekly: Gauge{Label: "Weekly", Percent: ramp(at, resets["week"], 7*24*time.Hour, 8)}},
		}
		if i%7 == 0 { // parked: every 20 minutes or so
			polled["b"] = Usage{Session: Gauge{Label: "Session"}, Weekly: Gauge{Label: "Weekly", Percent: ramp(at, resets["week"], 7*24*time.Hour, 82)}}
		}
		if err := recordHistory(polled, at); err != nil {
			t.Fatal(err)
		}
	}

	m.watch = newSessionWatch(webWake)
	m.sessions = &sessionBook{path: sessionsPath(), entries: map[string]sessionEntry{
		"3f2a9c1d-6e0b-4c55-9d1a-7b8e2f4a6c10": {Account: "a", Seen: now.Add(-12 * time.Second)},
		"77bc0e12-1f3d-4a9e-8b2c-5d6e7f8a9b0c": {Account: "a", Seen: now.Add(-4 * time.Minute)},
		"c0ffee99-2a4b-4c6d-8e0f-1a2b3c4d5e6f": {Account: "b", Seen: now.Add(-25 * time.Minute)},
	}}
	m.watch.begin("77bc0e12-1f3d-4a9e-8b2c-5d6e7f8a9b0c")
	m.watch.answered("77bc0e12-1f3d-4a9e-8b2c-5d6e7f8a9b0c", 200)
	m.watch.end("77bc0e12-1f3d-4a9e-8b2c-5d6e7f8a9b0c")
	m.watch.begin("c0ffee99-2a4b-4c6d-8e0f-1a2b3c4d5e6f")
	m.watch.answered("c0ffee99-2a4b-4c6d-8e0f-1a2b3c4d5e6f", 429)
	m.watch.end("c0ffee99-2a4b-4c6d-8e0f-1a2b3c4d5e6f")
	m.watch.begin("")
	m.watch.answered("", 200)
	m.watch.end("")

	codex := &codexProxy{now: time.Now}
	codex.setCurrent(codexCreds{codexAccount: codexAccount{Key: "codex:c@x.io", Email: "c@x.io"}})
	runningCodexProxy.Store(codex)
	t.Cleanup(func() { runningCodexProxy.Store(nil) })
	return m
}

// Writing the page out is how it gets judged; `just web-preview` sets this and opens the result.
func TestWebPreview(t *testing.T) {
	out := os.Getenv("VIBEMON_WEB_OUT")
	if out == "" {
		t.Skip("set VIBEMON_WEB_OUT to dump the dashboard as HTML")
	}
	m := webShowcase(t)
	if err := os.WriteFile(out, []byte(get(t, m.webHandler(), "/")), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %s", out)
}
