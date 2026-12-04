package core

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/model"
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
// Each box posts only itself, so a tab with a stale menu cannot undo another tab's choice.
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
	if rec := post(t, h, "/view", "col=plan&on=0", true); rec.Code != http.StatusNoContent {
		t.Fatalf("POST /view: %d %s", rec.Code, rec.Body)
	}
	// A second tab still shows Plan ticked and ticks Org: Plan stays off.
	post(t, h, "/view", "col=org&on=1", true)
	if got := headers(get(t, h, "/")); strings.Join(got, ",") != "Account,Org,Status,5h window,Weekly,Fable,Turns / 1h,Sessions" {
		t.Fatalf("after two tabs: %v", got)
	}
	p := loadPrefs().Web
	if !p.Configured || p.Range != "7d" || strings.Join(p.Charts, ",") != strings.Join(defaultCharts, ",") {
		t.Fatalf("a column toggle keeps the range and the charts: %+v", p)
	}
	post(t, h, "/view", "chart=weekly&on=0", true)
	if p := loadPrefs().Web; strings.Join(p.Charts, ",") != "session,model" {
		t.Errorf("chart toggle: %+v", p.Charts)
	}
	for _, form := range []string{"col=bogus&on=1", "chart=email&on=1", "on=1"} {
		if rec := post(t, h, "/view", form, true); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", form, rec.Code)
		}
	}

	// Every column off means an empty table, not the defaults back.
	for _, id := range []string{"email", "org", "status", "session", "weekly", "model", "turns", "sessions"} {
		post(t, h, "/view", "col="+id+"&on=0", true)
	}
	if got := headers(get(t, h, "/")); len(got) != 0 {
		t.Fatalf("empty selection rendered %v", got)
	}
	if body := get(t, h, "/"); !strings.Contains(body, `id="pick-col-plan" data-kind="col" value="plan">`) {
		t.Error("the menu shows the saved state: Plan unticked")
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
	for _, want := range []string{`class="email"><div class="acct">a<wbr>@x.io`, `<span class="rank" title="place in the order auto-switch and the auth proxy move in">2</span>b<wbr>@x.io`, "<th>Fable</th>", `<span class="pct">97%</span>`, `class="gauge warning"`, "Codex · ChatGPT", "polled ",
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

// An address may wrap before its "@" and nowhere else by itself; both parts stay escaped.
func TestAddress(t *testing.T) {
	for in, want := range map[string]string{
		"pat.longname-example@first.example": "pat.longname-example<wbr>@first.example",
		"ci":                                 "ci",
		`<b>x</b>@y"z`:                       "&lt;b&gt;x&lt;/b&gt;<wbr>@y&#34;z",
	} {
		if got := string(address(in)); got != want {
			t.Errorf("address(%q) = %q, want %q", in, got, want)
		}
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

// The fallback fragment carries the header's stamp and menus out of band, so they move with it.
func TestWebFragmentSwapsStamp(t *testing.T) {
	m := webFixture(t)
	body := get(t, m.webHandler(), "/view")
	if !strings.Contains(body, `id="stamp" class="stamp num" hx-swap-oob="true">polled `) {
		t.Fatalf("fragment lacks the out-of-band stamp:\n%s", body[len(body)-300:])
	}
	if strings.Count(get(t, m.webHandler(), "/"), `id="stamp"`) != 1 {
		t.Error("the full page must carry the stamp exactly once")
	}
	// The menus too: without a stream, another tab's toggle reaches this tab's boxes this way.
	if !strings.Contains(body, `<div id="menus" class="menus" hx-swap-oob="true">`) {
		t.Error("the fallback fragment lacks the out-of-band menus")
	}
	if page := get(t, m.webHandler(), "/"); strings.Count(page, `id="menus"`) != 1 || strings.Contains(page, `class="menus" hx-swap-oob`) {
		t.Error("the full page carries the menus once, in place")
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
	first := joined(sf.update(page("two", `<div id="c1">x</div>`, "1", "")))
	for _, id := range []string{`id="stamp"`, `id="accounts"`, `id="charts"`} {
		if !strings.Contains(first, id) {
			t.Errorf("the first send must carry every section, lacks %s", id)
		}
	}
	if got := joined(sf.update(page("two", `<div id="c1">x</div>`, "1", ""))); got != "" {
		t.Errorf("nothing changed, sent %q", got)
	}
	// A countdown's text is the browser's to tick: a later render is not a change for it.
	ticked := page("two", `<div id="c1">x</div>`, "1", "")
	ticked[1].HTML = strings.Replace(ticked[1].HTML, ">5m<", ">4m<", 1)
	ticked[1].Parts[0].HTML = strings.Replace(ticked[1].Parts[0].HTML, ">5m<", ">4m<", 1)
	if got := joined(sf.update(ticked)); got != "" {
		t.Errorf("a ticked countdown went out: %q", got)
	}
	if got := joined(sf.update(page("TWO", `<div id="c1">x</div>`, "1", ""))); got != "<tr id=\"r2\">TWO</tr>" {
		t.Errorf("one row changed, sent %q", got)
	}
	if got := joined(sf.update(page("TWO", `<div id="c1">x</div>`, "2", ""))); got != "<span id=\"stamp\">2</span>" {
		t.Errorf("the stamp changed, sent %q", got)
	}
	if got := joined(sf.update(page("TWO", `<div id="c1">x</div>`, "2", `<tr id="r3">new</tr>`))); !strings.HasPrefix(got, `<section id="accounts">`) {
		t.Errorf("a new row sends the section whole, sent %q", got)
	}
	changedOutside := page("TWO", `<div id="c1">x</div>`, "2", `<tr id="r3">new</tr>`)
	changedOutside[2].HTML = `<section id="charts" data-range="7d"><div id="c1">x</div></section>`
	if got := joined(sf.update(changedOutside)); !strings.HasPrefix(got, `<section id="charts" data-range="7d">`) {
		t.Errorf("a change outside every part sends the section whole, sent %q", got)
	}
	both := page("THREE", `<div id="c1">x</div>`, "2", `<tr id="r3">newer</tr>`)
	both[2] = changedOutside[2]
	if got := joined(sf.update(both)); got != "<tr id=\"r2\">THREE</tr>\n<tr id=\"r3\">newer</tr>" {
		t.Errorf("two rows changed, sent %q", got)
	}
}

func joined(fragments []string) string { return strings.Join(fragments, "\n") }

// streamClient reads swap events off a running dashboard.
type streamClient struct {
	t      *testing.T
	events chan []string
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
	c := &streamClient{t: t, events: make(chan []string, 16)}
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
				var fragments []string
				if err := json.Unmarshal([]byte(strings.Join(data, "\n")), &fragments); err != nil {
					t.Errorf("a swap event is not a JSON list: %v", err)
				}
				c.events <- fragments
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

func (c *streamClient) next() []string {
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
	return nil
}

// topIDs is the element id of each fragment.
func topIDs(fragments []string) []string {
	var ids []string
	for _, f := range fragments {
		if m := regexp.MustCompile(`^<\w+ id="([^"]+)"`).FindStringSubmatch(f); m != nil {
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
	if got := strings.Join(topIDs(first), " "); got != "stamp menus notice accounts sessions charts" {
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
	frags := s.next()
	ev := joined(frags)
	if got := topIDs(frags); len(got) != 2 || got[0] != fragmentID("row", "a") || got[1] != "sessions" {
		t.Fatalf("a request passing the proxy sends a's row (its crew) and the session detail only, got %v", got)
	}
	if !strings.Contains(ev, `<span class="mono">5e551017</span>`) || !strings.Contains(ev, "in flight") {
		t.Errorf("the session must show by its short id, in flight:\n%s", ev)
	}
	if strings.Contains(ev, id) || strings.Contains(ev, id[:9]) {
		t.Error("more of the session id than its first 8 characters went out")
	}
	m.watch.answered(id, http.StatusTooManyRequests)
	m.watch.end(id)
	ev = joined(s.next())
	if !strings.Contains(ev, `<span class="status warning" title="429 Too Many Requests">429</span>`) {
		// The answer and the end may fold into one send or arrive in two.
		ev = joined(s.next())
	}
	if !strings.Contains(ev, `<span class="status warning" title="429 Too Many Requests">429</span>`) || strings.Contains(ev, "in flight") {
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
	if ev := joined(s.next()); !strings.HasPrefix(ev, `<section id="charts" aria-labelledby="charts-title" data-range="6h"`) {
		t.Errorf("the range change must send the charts section whole, got %.120q", ev)
	}

	// A column toggled in another tab reaches this one's menu and table.
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/view", strings.NewReader("col=plan&on=0"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	if resp, err := srv.Client().Do(req); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST /view: %v %v", err, resp)
	} else {
		resp.Body.Close()
	}
	if got := strings.Join(topIDs(s.next()), " "); got != "menus accounts" {
		t.Errorf("a toggled column sends the menu and the table, got %q", got)
	}
}

// brokenStream accepts the first writes, then fails every one, as a tab that stopped reading does
// once its write deadline passes.
type brokenStream struct {
	header http.Header
	ok     int
}

func (b *brokenStream) Header() http.Header { return b.header }
func (b *brokenStream) WriteHeader(int)     {}
func (b *brokenStream) Flush()              {}
func (b *brokenStream) Write(p []byte) (int, error) {
	if b.ok == 0 {
		return 0, errors.New("write: i/o timeout")
	}
	b.ok--
	return len(p), nil
}

// A failed write ends the stream: the handler returns and its client is gone, though the request
// itself was never cancelled.
func TestWebEventsEndOnAFailedWrite(t *testing.T) {
	m := webFixture(t)
	req := httptest.NewRequest(http.MethodGet, "/events", nil)
	req.Host = "127.0.0.1:6660"
	done := make(chan struct{})
	go func() { m.webHandler().ServeHTTP(&brokenStream{header: http.Header{}, ok: 2}, req); close(done) }()
	waitFor(t, func() bool {
		webClients.Lock()
		defer webClients.Unlock()
		return len(webClients.m) == 1
	})
	m.mu.Lock()
	m.state.Notice = "something changed"
	m.mu.Unlock()
	webWake()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the stream kept going after a failed write")
	}
	webClients.Lock()
	defer webClients.Unlock()
	if len(webClients.m) != 0 {
		t.Error("a broken stream must unregister its client")
	}
}

// A tab that stops reading, its socket still open, is dropped once a write has waited the write
// timeout: the stream ends and its client is gone.
func TestWebEventsDropAReaderThatStopped(t *testing.T) {
	m := webFixture(t)
	timeout := webWriteTimeout
	webWriteTimeout = 300 * time.Millisecond
	t.Cleanup(func() { webWriteTimeout = timeout })
	srv := httptest.NewServer(m.webHandler())
	t.Cleanup(srv.Close)
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() }) // before srv.Close, which waits for open requests
	fmt.Fprint(conn, "GET /events HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")
	clients := func() int {
		webClients.Lock()
		defer webClients.Unlock()
		return len(webClients.m)
	}
	waitFor(t, func() bool { return clients() == 1 })
	// The client reads nothing: notices of a megabyte each fill the socket's buffers until a write
	// cannot land.
	big := strings.Repeat("x", 1<<20)
	give := time.Now().Add(20 * time.Second)
	for i := 0; clients() > 0; i++ {
		if time.Now().After(give) {
			t.Fatal("the stream kept a reader that stopped reading")
		}
		m.mu.Lock()
		m.state.Notice = fmt.Sprint(i, big)
		m.mu.Unlock()
		webWake()
		time.Sleep(50 * time.Millisecond)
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
	names, session := flat(buildCharts(m.state, samples, setOf([]string{"session", "weekly"}), r, now, false))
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
	names, model := flat(buildCharts(m.state, samples, setOf([]string{"model"}), r, now, false))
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
	rows := buildCharts(m.state, samples, setOf([]string{"session", "weekly", "model"}), rangeOf("24h"), now, false)
	byTitle := map[string]chart{}
	for _, row := range rows {
		for _, c := range row.Charts {
			byTitle[row.Email+"/"+c.Title] = c
		}
	}
	for _, name := range []string{"a@x.io/5h window", "a@x.io/Weekly", "a@x.io/Fable"} {
		if c := byTitle[name]; c.Reserve != 25 || c.KeepY != yOf(75) || !strings.HasSuffix(c.KeptArea, fmt.Sprintf("%.2f,%.2f %.2f,%.2f", plotX1, plotY0, plotX0, plotY0)) || c.RunsDown {
			t.Errorf("%s: budget line %+v", name, c)
		}
		// The label sits in the band's top-left corner, 8 units clear of the line.
		if c := byTitle[name]; c.KeepLabelY != plotY0+12 || c.KeepY-c.KeepLabelY < 8 {
			t.Errorf("%s: label at %.1f, line at %.1f", name, c.KeepLabelY, c.KeepY)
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
	rows = buildCharts(m.state, samples, setOf([]string{"weekly"}), rangeOf("24h"), now, false)
	if c := rows[0].Charts[0]; c.KeepLabelY <= c.KeepY {
		t.Errorf("label at %.1f, line at %.1f", c.KeepLabelY, c.KeepY)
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

// A chart judges a window against the budget its pool uses: the Codex proxy stops at exec's ceiling,
// so a Codex week at 91 % is spent there, and the chart says so where the pool does.
func TestChartsJudgeLikeThePool(t *testing.T) {
	m := webFixture(t)
	now := time.Now()
	reset := now.Add(84 * time.Hour)
	c := &m.state.Accounts[2]
	c.Usage.Weekly = Gauge{Label: "Weekly", Percent: 91, ResetsAt: &reset}
	c.Usage.Extra = nil
	samples := []sample{{At: now.Add(-time.Hour), Account: c.UUID, Gauges: map[string]float64{"Weekly": 91}},
		{At: now.Add(-time.Hour), Account: "a", Gauges: map[string]float64{"Weekly": 63}}}
	server := false
	weekly := func(email string) chart {
		t.Helper()
		for _, row := range buildCharts(m.state, samples, setOf([]string{"weekly"}), rangeOf("24h"), now, server) {
			if row.Email == email {
				return row.Charts[0]
			}
		}
		t.Fatalf("no chart for %s", email)
		return chart{}
	}
	if reason, g := spentGauge(c.Usage, "", codexPick.Ceiling, keep{}, now); g == nil {
		t.Fatal("the Codex pool must judge the week spent at 91 %")
	} else if got := weekly("c@x.io"); got.Pace.Word != "budget spent" || got.Stop != defaultCeiling || got.StopY != yOf(defaultCeiling) || got.Reserve != 0 {
		t.Errorf("the pool says %q, the chart %+v", reason, got)
	}
	if got := weekly("a@x.io"); got.Stop != 0 || got.Reserve != 0 {
		t.Errorf("a Claude account without a reserve stops at 100: no line, got %+v", got)
	}
	// vibemon serve ranks either kind up to its real limit: there the week at 91 % still runs.
	server = true
	if reason, g := spentGauge(c.Usage, "", serverPick(kindCodex).Ceiling, keep{}, now); g != nil {
		t.Fatalf("serve's pool must not judge the week spent: %s", reason)
	} else if got := weekly("c@x.io"); got.Pace.Word == "budget spent" || got.Stop != 0 {
		t.Errorf("on a server the chart must judge as serve's pool: %+v", got)
	}
	server = false

	// The label keeps clear of every line drawn across the plot: its text box, about 11 units above
	// the baseline and 4 below, holds none of them.
	if got := weekly("c@x.io"); true {
		for _, line := range got.lines() {
			if line >= got.StopLabelY-11 && line <= got.StopLabelY+4 {
				t.Errorf("the stop label at %.1f runs into the line at %.1f", got.StopLabelY, line)
			}
		}
	}
	// A reserve below the ceiling sets the budget: the band, no second line.
	c.Reserve = 25
	if got := weekly("c@x.io"); got.Reserve != 25 || got.Stop != 0 || got.KeepY != yOf(75) {
		t.Errorf("reserve 25 under a ceiling of 90: %+v", got)
	}
	// A reserve above it: the band for the reserve, the line where the pool stops.
	c.Reserve = 5
	if got := weekly("c@x.io"); got.Reserve != 5 || got.Stop != 90 || got.KeepLabelY == got.StopLabelY {
		t.Errorf("reserve 5 over a ceiling of 90: %+v", got)
	}
	if err := recordHistory(map[string]Usage{c.UUID: *c.Usage}, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if body := get(t, m.webHandler(), "/"); !strings.Contains(body, "pool stops at 90%") || !strings.Contains(body, "keep 5%") {
		t.Error("the page labels both the stop and the reserve")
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
		pace       float64
		text, word string
	}{
		{-0.2, "", "budget spent"},
		{0.5, "pace 0.5", "over schedule"},
		{0.94, "pace 0.9", "over schedule"},
		{1, "pace 1.0", "on schedule"},
		{1.04, "pace 1.0", "on schedule"},
		{2.26, "pace 2.3", "under schedule"},
		{37.4, "pace 37", "under schedule"},
	} {
		if got := paceOf(tc.pace); got != (paceNote{tc.text, tc.word}) {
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

// On a DST night the hourly marks follow the hours that happen: none at the 02:00 that does not
// exist in spring, two at the 02:00 that happens twice in autumn, each an hour from the last.
func TestTicksOnDSTNights(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no tz database:", err)
	}
	local := time.Local
	time.Local = berlin
	defer func() { time.Local = local }()
	for _, tc := range []struct {
		name                  string
		until                 time.Time
		twos, threes, ticksIn int
	}{
		{"spring, 28.03.2027", time.Date(2027, 3, 28, 6, 30, 0, 0, berlin), 0, 1, 6}, // midnight, 01, 03 to 06
		{"autumn, 25.10.2026", time.Date(2026, 10, 25, 5, 30, 0, 0, berlin), 2, 1, 6},
	} {
		since := tc.until.Add(-6 * time.Hour)
		ts := ticks(since, tc.until, rangeOf("6h"))
		var labels []string
		for i, k := range ts {
			labels = append(labels, k.Label)
			if i > 0 && abs((k.X-ts[i-1].X)-(plotX1-plotX0)/6) > 1e-9 {
				t.Errorf("%s: ticks %d and %d are not an hour apart: %v", tc.name, i-1, i, ts)
			}
		}
		if len(ts) != tc.ticksIn || countOf(labels, "02:00") != tc.twos || countOf(labels, "03:00") != tc.threes {
			t.Errorf("%s: %v", tc.name, labels)
		}
	}
}

// Wider steps keep their marks on the wall clock through a DST day (02:00, 04:00, ... rather than
// odd hours after the change), and the day ends with its last regular mark before the next date.
func TestWideTicksOnDSTDays(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("no tz database:", err)
	}
	local := time.Local
	time.Local = berlin
	defer func() { time.Local = local }()
	clock := regexp.MustCompile(`^(\d\d):(\d\d)$`)
	for _, day := range []struct {
		name string
		next time.Time // the midnight after the DST day
	}{
		{"spring", time.Date(2027, 3, 29, 0, 0, 0, 0, berlin)},
		{"autumn", time.Date(2026, 10, 26, 0, 0, 0, 0, berlin)},
	} {
		for _, id := range []string{"12h", "24h", "3d"} {
			r := rangeOf(id)
			until := day.next.Add(time.Hour)
			ts := ticks(until.Add(-r.Span), until, r)
			step := int(r.Step / time.Hour)
			last := ""
			for i, k := range ts {
				if i > 0 && k.X <= ts[i-1].X {
					t.Errorf("%s %s: marks out of order: %v", day.name, id, ts)
				}
				if m := clock.FindStringSubmatch(k.Label); m != nil {
					if h, _ := strconv.Atoi(m[1]); h%step != 0 || m[2] != "00" {
						t.Errorf("%s %s: %q is off the %d h grid: %v", day.name, id, k.Label, step, ts)
					}
					last = k.Label
				} else if k.Label == localTime(day.next, layoutDay) {
					if want := fmt.Sprintf("%02d:00", 24-step); last != want {
						t.Errorf("%s %s: the mark before %s is %q, want %s", day.name, id, k.Label, last, want)
					}
				}
			}
		}
	}
}

func countOf(labels []string, s string) int {
	n := 0
	for _, l := range labels {
		if l == s {
			n++
		}
	}
	return n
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
	charts := func(at time.Time) []chartRow {
		t.Helper()
		rows, err := cachedCharts(context.Background(), m.state, defaultCharts, rangeOf("24h"), at, false)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if err := recordHistory(map[string]Usage{"a": *m.state.Accounts[0].Usage}, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	first := charts(now)
	if len(first) != 1 {
		t.Fatalf("charts: %v", first)
	}
	if again := charts(now.Add(time.Minute)); &again[0] != &first[0] {
		t.Error("nothing changed, the charts must come from the cache")
	}
	if err := recordHistory(map[string]Usage{"b": *m.state.Accounts[1].Usage}, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if rows := charts(now); len(rows) != 2 {
		t.Errorf("a new sample in the history must rebuild the charts, got %d rows", len(rows))
	}
}

// busyHistory is a store whose reads fail until it is told otherwise.
type busyHistory struct {
	memoryHistory
	busy bool
}

func (b *busyHistory) Since(ctx context.Context, since time.Time) ([]model.UsageSample, error) {
	if b.busy {
		return nil, errors.New("busy")
	}
	return b.memoryHistory.Since(ctx, since)
}

// Review round 5, finding 1: a history read that fails answers the error and is not cached, so the
// next read builds the charts.
func TestAFailedHistoryReadIsNotCached(t *testing.T) {
	m := webFixture(t)
	now := m.state.UpdatedAt
	store := &busyHistory{busy: true}
	store.samples = []model.UsageSample{{Account: "a", At: now.Add(-time.Hour), Gauges: map[string]float64{"Weekly": 10}}}
	var history HistoryStore = store
	historyStore.Store(&history)
	historyVersion.Add(1)
	t.Cleanup(func() { historyStore.Store(nil) })
	if rows, err := cachedCharts(context.Background(), m.state, defaultCharts, rangeOf("24h"), now, true); err == nil || rows != nil {
		t.Fatalf("a failed read: %v, %v", rows, err)
	}
	store.busy = false
	if rows, err := cachedCharts(context.Background(), m.state, defaultCharts, rangeOf("24h"), now, true); err != nil || len(rows) == 0 {
		t.Fatalf("the read after it: %v, %v", rows, err)
	}
}

// webShowcase is the fixture the preview, the browser test and the screenshots render: two weeks of
// history with a night the monitor was off, a reserve, one running down, sessions in every state on the proxy, the
// Codex proxy's sticky account with an exchange in flight, an API key, accounts without sessions,
// two addresses sharing a long local part, and one address in both kinds.
func webShowcase(t *testing.T) *monitor {
	t.Helper()
	m := webFixture(t)
	now := m.state.UpdatedAt
	resets := map[string]time.Time{"session": now.Add(2 * time.Hour), "week": now.Add(3 * 24 * time.Hour)}
	a := &m.state.Accounts[0]
	a.Reserve = 25
	a.Usage.Session.Percent, a.Usage.Session.ResetsAt = 52, ptr(resets["session"])
	// b's week reached its 20 % reserve 18 hours ago; it runs down to 5 % by the reset.
	b := &m.state.Accounts[1]
	b.Reserve, b.ReserveMin, b.InReserve = 20, 5, map[string]time.Time{"Weekly": now.Add(-18 * time.Hour)}
	m.state.Accounts[2].Usage.Extra = nil
	m.state.Accounts = slices.Insert(m.state.Accounts, 2, panelAccount{UUID: "key:ci", Kind: kindClaude, Email: "ci", Plan: "API key",
		APIKey: true, Error: "API key: used by vibemon serve only"})
	// Accounts without sessions, two sharing a long local part, and c@x.io as a Claude account
	// beside its ChatGPT one: what the live page shows and the first fixture did not.
	parked := func(key, email string, pct float64) panelAccount {
		return panelAccount{UUID: key, Kind: kindClaude, Email: email, Plan: "Ultra", HasLogin: true,
			Usage: &Usage{Session: Gauge{Label: "Session"}, Weekly: Gauge{Label: "Weekly", Percent: pct, ResetsAt: ptr(resets["week"])}, FetchedAt: now}}
	}
	m.state.Accounts = slices.Insert(m.state.Accounts, 3,
		parked("p1", "pat.longname-example@first.example", 30),
		parked("p2", "pat.longname-example@second.example", 12),
		parked("c", "c@x.io", 40))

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
			for key, pct := range map[string]float64{"b": 82, "p1": 30, "p2": 12, "c": 40} {
				polled[key] = Usage{Session: Gauge{Label: "Session"}, Weekly: Gauge{Label: "Weekly", Percent: ramp(at, resets["week"], 7*24*time.Hour, pct)}}
			}
		}
		if err := recordHistory(polled, at); err != nil {
			t.Fatal(err)
		}
	}

	// a: one session working, one awake, one idle, two resting; b: one idle after a 429.
	m.watch = newSessionWatch(webWake)
	m.sessions = &sessionBook{path: sessionsPath(), entries: map[string]sessionEntry{
		"5d1e8a3b-7c2f-4e0a-9b6d-3a1c5e7f9b2d": {Account: "a", Seen: now.Add(-2 * time.Minute)},
		"3f2a9c1d-6e0b-4c55-9d1a-7b8e2f4a6c10": {Account: "a", Seen: now.Add(-12 * time.Second)},
		"77bc0e12-1f3d-4a9e-8b2c-5d6e7f8a9b0c": {Account: "a", Seen: now.Add(-20 * time.Minute)},
		"9a8b7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d": {Account: "a", Seen: now.Add(-3 * time.Hour)},
		"1e2d3c4b-5a69-4788-9a1b-2c3d4e5f6a7b": {Account: "a", Seen: now.Add(-5 * time.Hour)},
		"c0ffee99-2a4b-4c6d-8e0f-1a2b3c4d5e6f": {Account: "b", Seen: now.Add(-25 * time.Minute)},
	}}
	for id, t := range map[string]*sessionTraffic{
		"5d1e8a3b-7c2f-4e0a-9b6d-3a1c5e7f9b2d": {InFlight: 1, At: now.Add(-2 * time.Minute)},
		"3f2a9c1d-6e0b-4c55-9d1a-7b8e2f4a6c10": {Status: 200, At: now.Add(-12 * time.Second)},
		"77bc0e12-1f3d-4a9e-8b2c-5d6e7f8a9b0c": {Status: 200, At: now.Add(-20 * time.Minute)},
		"c0ffee99-2a4b-4c6d-8e0f-1a2b3c4d5e6f": {Status: 429, At: now.Add(-25 * time.Minute)},
		"":                                     {Status: 200, At: now.Add(-time.Minute)},
	} {
		m.watch.sessions[id] = t
	}

	codex := &codexProxy{now: time.Now}
	codex.setCurrent(codexCreds{codexAccount: codexAccount{Key: "codex:c@x.io", Email: "c@x.io"}})
	codex.claim(now) // one exchange in flight, never ended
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
