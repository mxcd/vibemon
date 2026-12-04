package core

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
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
	layoutClock    = "15:04"
	layoutSeconds  = "15:04:05"
	layoutDay      = "02.01."
	layoutDateTime = "02.01.2006 15:04"
	layoutStamp    = "02.01.2006 15:04:05"
)

func localTime(t time.Time, layout string) string { return t.Local().Format(layout) }

var germanWeekdays = [...]string{"So", "Mo", "Di", "Mi", "Do", "Fr", "Sa"}

// weekdayTime is a moment within a few weeks of now as "Sa 05.12. 03:00".
func weekdayTime(t time.Time) string {
	return germanWeekdays[t.Local().Weekday()] + " " + localTime(t, layoutDay+" "+layoutClock)
}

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
	OOB         bool // a fragment response carries the header's stamp and menus as out-of-band swaps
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
	"until": until,
	"pct":   func(f float64) string { return fmt.Sprintf("%.0f%%", f) },
	// reserved marks on a bar what the account keeps of the window now: its reserve, less while the
	// reserve runs down.
	"reserved": func(g Gauge, a panelAccount) reservedGauge { return reservedGauge{g, a.keep().of(&g, time.Now())} },
	"stamp":    func(t time.Time) string { return localTime(t, layoutStamp) },
	"clock":    func(t time.Time) string { return localTime(t, layoutSeconds) },
	"ms":       func(t time.Time) int64 { return t.UnixMilli() },
	"weekday":  weekdayTime,
	"ago":      ago,
	"rowOf":    rowOf,
	"address":  address,
	"plural":   plural,
	"mascots":  mascotDefs,
	"status":   statusText,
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

// address is an email with a line break allowed before its "@", so a narrow column wraps two
// addresses that share a long local part into lines that still tell them apart.
func address(email string) template.HTML {
	local, domain, ok := strings.Cut(email, "@")
	if !ok {
		return template.HTML(template.HTMLEscapeString(email))
	}
	return template.HTML(template.HTMLEscapeString(local) + "<wbr>@" + template.HTMLEscapeString(domain))
}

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

// page renders the dashboard as of now; the charts' history is read on ctx, the request's. Charts
// that cannot be read are left out of this render and logged.
func (m *monitor) page(ctx context.Context, now time.Time) *webPage {
	cols, charts, r := loadPrefs().Web.effective()
	p := &webPage{
		State: m.shown(), Columns: columns, Shown: setOf(cols),
		ChartGauges: chartGauges, Charted: setOf(charts), Ranges: ranges, Range: r.ID,
	}
	p.ModelName = modelName(p.State)
	if len(charts) > 0 {
		rows, err := cachedCharts(ctx, p.State, charts, r, now, m.server)
		if err != nil {
			log.Printf("vibemon: dashboard charts: %v", err)
		}
		p.Charts = rows
	}
	p.Sessions = m.sessionsView(p.State, now)
	return p
}

// section is a part of the page the stream keeps current, by element id. The table's rows and the
// charts are parts that can go alone.
type section struct {
	ID, HTML string
	Parts    []fragment
}

type fragment struct{ ID, HTML string }

func (p *webPage) sections() ([]section, error) {
	var r renderer
	out := []section{
		{ID: "stamp", HTML: r.html("stamp", p)},
		{ID: "menus", HTML: r.html("menus", p)},
		{ID: "notice", HTML: r.html("notice", p)},
	}
	accounts := section{ID: "accounts"}
	for _, a := range p.State.Accounts {
		row := rowOf(p, a)
		accounts.Parts = append(accounts.Parts, fragment{row.ID, r.html("row", row)})
	}
	accounts.HTML = r.html("accounts", p)
	out = append(out, accounts, section{ID: "sessions", HTML: r.html("sessions", p)})

	charts := section{ID: "charts"}
	for _, row := range p.Charts {
		for _, c := range row.Charts {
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

// sentFragments is what one stream has sent, by element id, with <time> text dropped (settled). A
// section with parts is kept as its skeleton: its HTML with each part's cut out.
type sentFragments struct{ html map[string]string }

func newSentFragments() *sentFragments { return &sentFragments{html: map[string]string{}} }

func skeleton(s section) string {
	sk := settled(s.HTML)
	for _, p := range s.Parts {
		sk = strings.Replace(sk, settled(p.HTML), "\x00"+p.ID, 1)
	}
	return sk
}

// update returns the fragments the client lacks, each one element with its id, and records them as
// sent: a section it never had, or whose skeleton changed (a column, an account, a chart or the
// range came or went), goes whole; otherwise only its parts that changed.
func (sf *sentFragments) update(sections []section) []string {
	var out []string
	send := func(html string) { out = append(out, html) }
	for _, s := range sections {
		sk := skeleton(s)
		old, known := sf.html[s.ID]
		sf.html[s.ID] = sk
		if !known || old != sk {
			send(s.HTML)
			for _, p := range s.Parts {
				sf.html[p.ID] = settled(p.HTML)
			}
			continue
		}
		for _, p := range s.Parts {
			if n := settled(p.HTML); sf.html[p.ID] != n {
				sf.html[p.ID] = n
				send(p.HTML)
			}
		}
	}
	return out
}

// --- the server --------------------------------------------------------------

func (m *monitor) renderWeb(w http.ResponseWriter, r *http.Request, name string) {
	p := m.page(r.Context(), time.Now())
	var buf bytes.Buffer
	if err := webTmpl.ExecuteTemplate(&buf, name, p); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if name == "view" {
		p.OOB = true
		for _, header := range []string{"stamp", "menus"} {
			if err := webTmpl.ExecuteTemplate(&buf, header, p); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

// toggleWebPick turns one column or chart on or off, under updatePrefs' lock, starting from what is
// saved rather than from what the page sent: a tab with a stale menu changes only the box it
// toggled. kind is "col" or "chart"; an id outside its catalogue is an error.
func toggleWebPick(kind, id string, on bool) error {
	catalogue := columns
	if kind == "chart" {
		catalogue = chartGauges
	}
	if kind != "col" && kind != "chart" || !slices.ContainsFunc(catalogue, func(c column) bool { return c.ID == id }) {
		return fmt.Errorf("%w: %s %q", errUnknownPick, kind, id)
	}
	return updatePrefs(func(p *prefs) error {
		cols, charts, _ := p.Web.effective()
		set := func(ids []string) []string {
			ids = slices.DeleteFunc(slices.Clone(ids), func(x string) bool { return x == id })
			if on {
				ids = append(ids, id)
			}
			return known(catalogue, ids)
		}
		if kind == "col" {
			cols = set(cols)
		} else {
			charts = set(charts)
		}
		p.Web.Configured, p.Web.Columns, p.Web.Charts = true, cols, charts
		return nil
	})
}

var errUnknownPick = errors.New("no such column or chart")

// saveWebRange sets only the range, under updatePrefs' lock.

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
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) { m.renderWeb(w, r, "page") })
	mux.HandleFunc("GET /view", func(w http.ResponseWriter, r *http.Request) { m.renderWeb(w, r, "view") })
	mux.HandleFunc("POST /view", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		kind, id := "col", r.PostForm.Get("col")
		if id == "" {
			kind, id = "chart", r.PostForm.Get("chart")
		}
		err := toggleWebPick(kind, id, r.PostForm.Get("on") == "1")
		if errors.Is(err, errUnknownPick) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		changed(w, err)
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

// changeHooks are told of every wake: the app's live reads (OnChange).
var changeHooks struct {
	sync.Mutex
	list []func()
}

// tellChangeHooks tells the hooks something the views show changed.
func tellChangeHooks() {
	changeHooks.Lock()
	hooks := changeHooks.list
	changeHooks.Unlock()
	for _, hook := range hooks {
		hook()
	}
}

func webWake() {
	tellChangeHooks()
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

// webWriteTimeout is how long one write to a stream may take before the stream is given up; a var
// for the test that stops reading.
var webWriteTimeout = 10 * time.Second

// webEvents streams the page's changes as "swap" events, each a JSON list of the elements to replace
// by id (sentFragments.update). The first one after a connect carries every section.
func (m *monitor) webEvents(w http.ResponseWriter, r *http.Request) {
	if _, ok := w.(http.Flusher); !ok {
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
	// Every write has webWriteTimeout to land: a tab that stopped reading ends its stream, and with
	// it the handler and what it holds, instead of waiting for the socket to close.
	rc := http.NewResponseController(w)
	write := func(text string) error {
		if err := rc.SetWriteDeadline(time.Now().Add(webWriteTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		if _, err := io.WriteString(w, text); err != nil {
			return err
		}
		return rc.Flush()
	}
	sent := newSentFragments()
	send := func() error {
		sections, err := m.page(r.Context(), time.Now()).sections()
		if err != nil {
			log.Printf("vibemon: dashboard render: %v", err)
			return nil
		}
		fragments := sent.update(sections)
		if len(fragments) == 0 {
			return nil
		}
		// One JSON list per event: the page parses each fragment on its own, since a table row read
		// in one go with a section after it would put the section in table context.
		data, _ := json.Marshal(fragments)
		return write(sseEvent("swap", string(data)))
	}
	if write(": connected\n\n") != nil || send() != nil {
		return
	}
	refresh, keepalive := time.NewTicker(webRefresh), time.NewTicker(webKeepOpen)
	defer refresh.Stop()
	defer keepalive.Stop()
	var gap <-chan time.Time
	pending := false
	wake := func() error {
		if gap != nil {
			pending = true
			return nil
		}
		gap = time.After(webMinGap)
		return send()
	}
	for {
		var err error
		select {
		case <-r.Context().Done():
			return
		case <-ch:
			err = wake()
		case <-refresh.C:
			err = wake()
		case <-gap:
			gap = nil
			if pending {
				pending = false
				err = wake()
			}
		case <-keepalive.C:
			err = write(": ping\n\n")
		}
		if err != nil {
			return
		}
	}
}

// sseEvent is one SSE event; every line of data becomes a data line, and a lone CR, which would end
// a line for the browser, becomes a newline first.
func sseEvent(event, data string) string {
	data = strings.ReplaceAll(strings.ReplaceAll(data, "\r\n", "\n"), "\r", "\n")
	var b strings.Builder
	fmt.Fprintf(&b, "event: %s\n", event)
	for _, line := range strings.Split(strings.TrimRight(data, "\n"), "\n") {
		fmt.Fprintf(&b, "data: %s\n", line)
	}
	b.WriteString("\n")
	return b.String()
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
