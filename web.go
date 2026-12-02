package main

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// The dashboard: the panel's state as a table, the auth proxy's live sessions and rundown charts of
// every limit, served on loopback by the monitor. Server-rendered html/template; an open page is
// kept current by a stream of rendered fragments (webEvents) and sends its forms with htmx.

//go:embed web
var webAssets embed.FS

// Loopback only: the page lists every account's email and headroom. The port is not 6666 because
// Chrome, Firefox and Safari all refuse it (it sits on their IRC port blocklist, ERR_UNSAFE_PORT).
const defaultWebAddr = "127.0.0.1:6660"

func webAddr() string {
	if a := os.Getenv("VIBEMON_WEB"); a != "" {
		return a
	}
	return defaultWebAddr
}

type column struct{ ID, Name string }

// The per-model column is named after the model when every Claude account reports the same one
// (see modelName); "Per-model" is only the fallback.
var columns = []column{
	{"email", "Account"}, {"plan", "Plan"}, {"org", "Org"}, {"status", "Status"},
	{"session", "5h window"}, {"weekly", "Weekly"}, {"model", "Per-model"},
	{"turns", "Turns / 1h"}, {"sessions", "Sessions"}, {"creds", "Credentials"}, {"fetched", "Fetched"}, {"error", "Error"},
}

var defaultColumns = []string{"email", "plan", "status", "session", "weekly", "model", "turns", "sessions"}

var chartGauges = []column{{"session", "5h window"}, {"weekly", "Weekly"}, {"model", "Per-model"}}

var defaultCharts = []string{"session", "weekly", "model"}

// modelName is the scoped limit's model when the Claude accounts agree on one, so the column and
// chart read "Fable" rather than the generic "Per-model".
func modelName(state panelState) string {
	name := ""
	for _, a := range state.Accounts {
		if a.Kind == kindCodex || a.Usage == nil || a.Usage.Scoped == nil {
			continue
		}
		if name != "" && name != a.Usage.Scoped.Label {
			return "Per-model"
		}
		name = a.Usage.Scoped.Label
	}
	if name == "" {
		return "Per-model"
	}
	return name
}

// German layouts, the only ones the dashboard shows dates and times in. The page's fmtTime follows
// the same rules for what it formats in the browser.
const (
	layoutClock   = "15:04"
	layoutSeconds = "15:04:05"
	layoutDay     = "02.01."
	layoutStamp   = "02.01.2006 15:04:05"
)

func localTime(t time.Time, layout string) string { return t.Local().Format(layout) }

// known keeps only ids from the catalogue, in catalogue order, so prefs.json never carries a typo
// and the table columns come out in their fixed order whatever the form sent.
func known(catalogue []column, ids []string) []string {
	var out []string
	for _, c := range catalogue {
		if containsFold(ids, c.ID) {
			out = append(out, c.ID)
		}
	}
	return out
}

func (w webPrefs) effective() (cols, charts []string, r chartRange) {
	cols, charts, r = w.Columns, w.Charts, rangeOf(w.Range)
	if !w.Configured {
		cols, charts = defaultColumns, defaultCharts
	}
	return cols, charts, r
}

// Class is the severity class the panel uses, so the two views agree on what counts as a warning.
func (g Gauge) Class() string {
	switch {
	case g.Severity == "critical" || g.Severity == "severe" || g.Percent >= 95:
		return "critical"
	case g.Severity == "warning" || g.Percent >= 80:
		return "warning"
	}
	return ""
}

// Live mirrors the panel: a window the account does not have (ChatGPT plans report no session
// one) reads as 0% with no reset, and is left out rather than shown as healthy.
func (g Gauge) Live() bool { return g.Percent > 0 || g.ResetsAt != nil }

// reservedGauge is a bar with its account's reserve, which the bar marks where the pool stops.
type reservedGauge struct {
	Gauge
	Reserve float64
}

// Stop is where the pool stops, in percent of the window.
func (g reservedGauge) Stop() float64 { return 100 - g.Reserve }

// --- the page and its fragments ----------------------------------------------

type webPage struct {
	State       panelState
	Columns     []column
	Shown       map[string]bool
	ChartGauges []column
	Charted     map[string]bool
	Ranges      []chartRange
	Range       string
	Charts      []chartRow
	ModelName   string
	Sessions    sessionsView
	OOB         bool // a fragment response carries the header stamp as an out-of-band swap
}

// rowView is one account's table row with the page it sits in.
type rowView struct {
	ID string
	P  *webPage
	A  panelAccount
}

func rowOf(p *webPage, a panelAccount) rowView {
	return rowView{ID: fragmentID("row", a.UUID), P: p, A: a}
}

var webTmpl = template.Must(template.New("").Funcs(template.FuncMap{
	"until":    until,
	"pct":      func(f float64) string { return fmt.Sprintf("%.0f%%", f) },
	"reserved": func(g Gauge, reserve float64) reservedGauge { return reservedGauge{g, reserve} },
	"stamp":    func(t time.Time) string { return localTime(t, layoutStamp) },
	"clock":    func(t time.Time) string { return localTime(t, layoutSeconds) },
	"ms":       func(t time.Time) int64 { return t.UnixMilli() },
	"ago":      ago,
	"rowOf":    rowOf,
	"y":        yOf,
	"plot":     func() string { return fmt.Sprintf("%g %g %g %g", plotX0, plotX1, plotY0, plotY1) },
	"colspan": func(shown map[string]bool) int {
		n := 0
		for _, c := range columns {
			if shown[c.ID] {
				n++
			}
		}
		return n
	},
}).ParseFS(webAssets, "web/index.html"))

// ago is how long since t, as the page's agoText words it between pushes.
func ago(t time.Time) string {
	d := max(time.Since(t), 0)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	}
	return fmt.Sprintf("%d h ago", int(d.Hours()))
}

func setOf(ids []string) map[string]bool {
	s := map[string]bool{}
	for _, id := range ids {
		s[id] = true
	}
	return s
}

func (m *monitor) snapshot() panelState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

// shown is the state the dashboard renders: what publish showed last, so a render never waits for a
// poll holding mu. A monitor that never published (tests) is read under the lock.
func (m *monitor) shown() panelState {
	if s := m.published.Load(); s != nil {
		return *s
	}
	return m.snapshot()
}

func (m *monitor) page(now time.Time) *webPage {
	cols, charts, r := loadPrefs().Web.effective()
	p := &webPage{
		State: m.shown(), Columns: columns, Shown: setOf(cols),
		ChartGauges: chartGauges, Charted: setOf(charts), Ranges: ranges, Range: r.ID,
	}
	p.ModelName = modelName(p.State)
	if len(charts) > 0 {
		p.Charts = cachedCharts(p.State, charts, r, now)
	}
	p.Sessions = m.sessionsView(p.State, now)
	return p
}

// section is a part of the page the stream keeps current, by element id. The table and the charts
// have parts that change alone, and a key that changes whenever the parts no longer fit the section
// (a column, an account, a chart or the range came or went); then the section goes whole.
type section struct {
	ID, HTML, Key string
	Parts         []fragment
}

type fragment struct{ ID, HTML string }

func (p *webPage) sections() ([]section, error) {
	var r renderer
	out := []section{
		{ID: "stamp", HTML: r.html("stamp", p)},
		{ID: "notice", HTML: r.html("notice", p)},
	}
	accounts := section{ID: "accounts", Key: fmt.Sprint(p.ModelName, p.Shown)}
	for _, a := range p.State.Accounts {
		row := rowOf(p, a)
		accounts.Key += "|" + row.ID + a.Kind
		accounts.Parts = append(accounts.Parts, fragment{row.ID, r.html("row", row)})
	}
	accounts.HTML = r.html("accounts", p)
	out = append(out, accounts, section{ID: "sessions", HTML: r.html("sessions", p)})

	charts := section{ID: "charts", Key: fmt.Sprint(p.Range, p.Charted)}
	for _, row := range p.Charts {
		charts.Key += "|" + row.Email
		for _, c := range row.Charts {
			charts.Key += " " + c.ID
			charts.Parts = append(charts.Parts, fragment{c.ID, r.html("chart", c)})
		}
	}
	charts.HTML = r.html("charts", p)
	return append(out, charts), r.err
}

// renderer keeps the first error of a run of renders.
type renderer struct{ err error }

func (r *renderer) html(name string, data any) string {
	if r.err != nil {
		return ""
	}
	var b strings.Builder
	r.err = webTmpl.ExecuteTemplate(&b, name, data)
	return b.String()
}

// timeText matches the text of a <time> element, which the page rewrites every second (countdowns,
// "seen 12 s ago"): a render a minute later is not a change for that alone.
var timeText = regexp.MustCompile(`(?s)(<time\b[^>]*>).*?(</time>)`)

func settled(html string) string { return timeText.ReplaceAllString(html, "$1$2") }

// sentFragments is what one stream has sent, by element id, with <time> text dropped (settled), and
// the key each section was sent under.
type sentFragments struct {
	html, keys map[string]string
}

func newSentFragments() *sentFragments {
	return &sentFragments{html: map[string]string{}, keys: map[string]string{}}
}

// update returns the HTML the client lacks, top-level elements each with its id, and records it as
// sent: a section it never had, or whose key changed, goes whole; otherwise only its changed parts.
// A section that changed outside every part goes whole as well.
func (sf *sentFragments) update(sections []section) string {
	var b strings.Builder
	send := func(html string) {
		b.WriteString(html)
		b.WriteByte('\n')
	}
	for _, s := range sections {
		norm := settled(s.HTML)
		old, known := sf.html[s.ID]
		if known && old == norm {
			continue
		}
		sf.html[s.ID] = norm
		var changed []fragment
		if known && sf.keys[s.ID] == s.Key {
			for _, p := range s.Parts {
				if sf.html[p.ID] != settled(p.HTML) {
					changed = append(changed, p)
				}
			}
		}
		for _, p := range s.Parts {
			sf.html[p.ID] = settled(p.HTML)
		}
		if len(changed) == 0 {
			sf.keys[s.ID] = s.Key
			send(s.HTML)
			continue
		}
		for _, p := range changed {
			send(p.HTML)
		}
	}
	return b.String()
}

// --- sessions ----------------------------------------------------------------

// sessionsView is the auth proxy's sessions as the page shows them: per account, the sessions on it
// seen in the last hour, the requests without a session id, and the Codex proxy's sticky account.
// FromFile: the proxy runs in another process, so only sessions.json is known, nothing in flight.
type sessionsView struct {
	FromFile bool
	Groups   []sessionGroup
	Loose    *sessionLine
	Codex    *codexView
}

type sessionGroup struct {
	Email string
	Lines []sessionLine
	More  int // sessions not listed
}

// Count says how many sessions the group holds, and how many of them it lists.
func (g sessionGroup) Count() string {
	n := len(g.Lines) + g.More
	word := "sessions"
	if n == 1 {
		word = "session"
	}
	if g.More > 0 {
		return fmt.Sprintf("%d of %d %s", len(g.Lines), n, word)
	}
	return fmt.Sprintf("%d %s", n, word)
}

// sessionLine is one session. Short is all the page ever carries of its id; "" for the requests
// without one.
type sessionLine struct {
	Short    string
	Seen     time.Time
	InFlight int
	Status   int
}

type codexView struct {
	Email    string
	InFlight int
}

// sessionsShown is the most sessions listed per account; the rest are counted.
const sessionsShown = 10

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

func (m *monitor) sessionsView(state panelState, now time.Time) sessionsView {
	var view sessionsView
	book, traffic := m.sessions, m.watch.snapshot()
	if m.proxyElsewhere.Load() {
		book, traffic, view.FromFile = loadSessionBook(sessionsPath(), now), nil, true
	}
	if t, ok := traffic[""]; ok && (t.InFlight > 0 || now.Sub(t.At) < sessionIdleRepick) {
		view.Loose = &sessionLine{Seen: t.At, InFlight: t.InFlight, Status: t.Status}
	}
	byAccount := map[string][]sessionLine{}
	for id, e := range book.entriesSince(time.Time{}) {
		t := traffic[id]
		line := sessionLine{Short: shortID(id), Seen: e.Seen, InFlight: t.InFlight, Status: t.Status}
		if t.At.After(line.Seen) {
			line.Seen = t.At
		}
		if line.InFlight > 0 || now.Sub(line.Seen) < sessionIdleRepick {
			byAccount[e.Account] = append(byAccount[e.Account], line)
		}
	}
	group := func(email string, lines []sessionLine) {
		// In flight first, then the most recently seen.
		slices.SortFunc(lines, func(a, b sessionLine) int {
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
		})
		g := sessionGroup{Email: email, Lines: lines}
		if len(lines) > sessionsShown {
			g.Lines, g.More = lines[:sessionsShown], len(lines)-sessionsShown
		}
		view.Groups = append(view.Groups, g)
	}
	for _, a := range state.Accounts {
		if lines, ok := byAccount[a.UUID]; ok {
			group(a.Email, lines)
			delete(byAccount, a.UUID)
		}
	}
	var unknown []sessionLine
	for _, lines := range byAccount {
		unknown = append(unknown, lines...)
	}
	if len(unknown) > 0 {
		group("an account no longer stored", unknown)
	}
	if p := runningCodexProxy.Load(); p != nil {
		email, n := p.live()
		view.Codex = &codexView{Email: email, InFlight: n}
	}
	return view
}

// --- the server --------------------------------------------------------------

func (m *monitor) renderWeb(w http.ResponseWriter, name string) {
	p := m.page(time.Now())
	var buf bytes.Buffer
	if err := webTmpl.ExecuteTemplate(&buf, name, p); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if name == "view" {
		p.OOB = true
		if err := webTmpl.ExecuteTemplate(&buf, "stamp", p); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

// saveWebSelection and saveWebRange each set only their own part of the dashboard's prefs, under
// updatePrefs' lock: the column menu and the range switch save separately.
func saveWebSelection(cols, charts []string) error {
	return updatePrefs(func(p *prefs) error {
		p.Web.Configured, p.Web.Columns, p.Web.Charts = true, cols, charts
		return nil
	})
}

func saveWebRange(id string) error {
	return updatePrefs(func(p *prefs) error { p.Web.Range = id; return nil })
}

// changed answers a POST that changed what the page shows: every open page learns it from its
// stream, this one included.
func changed(w http.ResponseWriter, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	webWake()
	w.WriteHeader(http.StatusNoContent)
}

func (m *monitor) webHandler() http.Handler {
	static, _ := fs.Sub(webAssets, "web")
	mux := http.NewServeMux()
	mux.Handle("GET /htmx.min.js", http.FileServerFS(static))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { m.renderWeb(w, "page") })
	mux.HandleFunc("GET /view", func(w http.ResponseWriter, r *http.Request) { m.renderWeb(w, "view") })
	mux.HandleFunc("POST /view", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		changed(w, saveWebSelection(known(columns, r.Form["col"]), known(chartGauges, r.Form["chart"])))
	})
	mux.HandleFunc("POST /range", func(w http.ResponseWriter, r *http.Request) {
		changed(w, saveWebRange(rangeOf(r.FormValue("range")).ID))
	})
	mux.HandleFunc("GET /events", m.webEvents)
	mux.HandleFunc("POST /refresh", func(w http.ResponseWriter, r *http.Request) {
		m.poll(true)
		changed(w, nil)
	})
	return guard(mux)
}

// --- live updates ------------------------------------------------------------

// Every publish, every request through the auth proxy and every saved selection wakes each open
// stream. Wakeups are coalesced per client (a full channel means one is already pending) and never
// block publish, which runs under the monitor's lock.
var webClients = struct {
	sync.Mutex
	m map[chan struct{}]struct{}
}{m: map[chan struct{}]struct{}{}}

func webWake() {
	webClients.Lock()
	defer webClients.Unlock()
	for ch := range webClients.m {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

const (
	// webMinGap keeps a stream at four sends a second while requests pour through the proxy; wakes in
	// between fold into the next send.
	webMinGap = 250 * time.Millisecond
	// webRefresh renders without a wake: sessions read from a file nothing announces, and sessions
	// leaving the hour. Nothing goes out when nothing changed.
	webRefresh  = 10 * time.Second
	webKeepOpen = 30 * time.Second
)

// webEvents streams the page's changes as "swap" events, each the HTML of the elements to replace
// by id (sentFragments.update). The first one after a connect carries every section.
func (m *monitor) webEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch := make(chan struct{}, 1)
	webClients.Lock()
	webClients.m[ch] = struct{}{}
	webClients.Unlock()
	defer func() {
		webClients.Lock()
		delete(webClients.m, ch)
		webClients.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	sent := newSentFragments()
	send := func() {
		sections, err := m.page(time.Now()).sections()
		if err != nil {
			log.Printf("vibemon: dashboard render: %v", err)
			return
		}
		if html := sent.update(sections); html != "" {
			writeEvent(w, "swap", html)
		}
		flusher.Flush()
	}
	fmt.Fprint(w, ": connected\n\n")
	send()
	refresh, keepalive := time.NewTicker(webRefresh), time.NewTicker(webKeepOpen)
	defer refresh.Stop()
	defer keepalive.Stop()
	var gap <-chan time.Time
	pending := false
	wake := func() {
		if gap != nil {
			pending = true
			return
		}
		send()
		gap = time.After(webMinGap)
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ch:
			wake()
		case <-refresh.C:
			wake()
		case <-gap:
			gap = nil
			if pending {
				pending = false
				wake()
			}
		case <-keepalive.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

// writeEvent writes one SSE event; every line of data becomes a data line, and a lone CR, which
// would end a line for the browser, becomes a newline first.
func writeEvent(w io.Writer, event, data string) {
	data = strings.ReplaceAll(strings.ReplaceAll(data, "\r\n", "\n"), "\r", "\n")
	var b strings.Builder
	fmt.Fprintf(&b, "event: %s\n", event)
	for _, line := range strings.Split(strings.TrimRight(data, "\n"), "\n") {
		fmt.Fprintf(&b, "data: %s\n", line)
	}
	b.WriteString("\n")
	_, _ = io.WriteString(w, b.String())
}

// guard is the trust boundary of a loopback server that any page in the browser can reach: a
// Host that is not ours means DNS rebinding, and a POST without htmx's header means a cross-site
// form (a fetch that adds the header needs a CORS preflight, which nothing here answers).
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host, webAddr()) {
			http.Error(w, "unexpected Host", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost && r.Header.Get("HX-Request") != "true" {
			http.Error(w, "htmx requests only", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// loopbackHost reports whether hostport (a Host header or URL host, port optional) names the
// loopback server listening on addr. Only the name is compared: DNS rebinding changes the name.
func loopbackHost(hostport, addr string) bool {
	own, _, _ := net.SplitHostPort(addr)
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	return host == own || host == "localhost" || host == "127.0.0.1"
}

func (m *monitor) serveWeb() {
	ln, err := net.Listen("tcp", webAddr())
	if err != nil {
		log.Printf("vibemon: dashboard not started: %v", err)
		return
	}
	log.Printf("vibemon: dashboard on http://%s", ln.Addr())
	if err := http.Serve(ln, m.webHandler()); err != nil {
		log.Printf("vibemon: dashboard stopped: %v", err)
	}
}
