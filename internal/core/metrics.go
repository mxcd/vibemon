package core

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
)

// metrics is the server's registry, written out in the Prometheus text format by hand: counters and
// gauges with label values from closed sets (plan 13.5). No worker, run, token or key id is ever a
// label value.
//
// ponytail: no histograms and no client library; the library would add about ten modules to a
// program with one. Upgrade path: the library, if a histogram is ever needed.
type metrics struct {
	mu     sync.Mutex
	values map[string]map[string]float64 // name -> rendered label set -> value
}

// metricKinds is every metric the server exposes, with its type and help line. A name not listed
// here cannot be recorded.
var metricKinds = map[string][2]string{
	"vibemon_build_info":                  {"gauge", "The running build, by version."},
	"vibemon_proxy_requests_total":        {"counter", "Requests on the public listener, by harness and status."},
	"vibemon_proxy_refused_total":         {"counter", "Requests refused by admission, by harness and reason."},
	"vibemon_refresh_total":               {"counter", "Login refreshes by the server, by harness and outcome (ok, rejected, failed)."},
	"vibemon_account_moves_total":         {"counter", "Runs moved to another account, by harness and reason (limit, login, removed)."},
	"vibemon_usage_tokens_total":          {"counter", "Tokens metered, by harness, account, model (of the price table, else other) and kind."},
	"vibemon_usage_cost_usd_total":        {"counter", "Cost metered in US dollars at list prices, by harness, account, model and billing."},
	"vibemon_usage_unpriced_tokens_total": {"counter", "Tokens of models the price table has no price for, by harness."},
	"vibemon_usage_unreadable_total":      {"counter", "Metered answers whose usage could not be read, by harness."},
	"vibemon_proxy_inflight":              {"gauge", "Requests in flight on the public listener, by harness."},
	"vibemon_runs":                        {"gauge", "Live runs, by harness and account."},
	"vibemon_account_usable":              {"gauge", "1 when the account can answer a new run now for some model, by harness and account."},
	"vibemon_account_needs_login":         {"gauge", "1 when the account's credential must be renewed or replaced, by harness and account."},
	"vibemon_account_window_percent":      {"gauge", "Utilisation of the account's limit windows, by harness, account and window (session, weekly)."},
	"vibemon_state_reset_total":           {"counter", "State files that did not parse, set aside at start, by file."},
	"vibemon_window_prompts_total":        {"counter", "Test prompts sent to start an account's weekly window at its planned start, by harness, account and outcome (ok, failed)."},
}

func newMetrics() *metrics {
	m := &metrics{values: map[string]map[string]float64{}}
	m.set("vibemon_build_info", 1, "version", version)
	return m
}

// labelSet renders name/value pairs as {a="x",b="y"}, escaped as the text format asks.
func labelSet(pairs []string) string {
	if len(pairs) == 0 {
		return ""
	}
	esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	parts := make([]string, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, pairs[i]+`="`+esc.Replace(pairs[i+1])+`"`)
	}
	return "{" + strings.Join(parts, ",") + "}"
}

func (m *metrics) record(name string, delta float64, set bool, labels []string) {
	if _, ok := metricKinds[name]; !ok {
		panic("unregistered metric " + name)
	}
	key := labelSet(labels)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.values[name] == nil {
		m.values[name] = map[string]float64{}
	}
	if set {
		m.values[name][key] = delta
	} else {
		m.values[name][key] += delta
	}
}

// add adds n to a counter.
func (m *metrics) add(name string, n float64, labels ...string) { m.record(name, n, false, labels) }

// inc adds one to a counter; labels are name/value pairs.
func (m *metrics) inc(name string, labels ...string) { m.record(name, 1, false, labels) }

// set sets a gauge.
func (m *metrics) set(name string, v float64, labels ...string) { m.record(name, v, true, labels) }

// reset drops every label set of the named gauges: a scrape writes them afresh, so an account that
// left the vault leaves the exposition too.
func (m *metrics) reset(names ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range names {
		delete(m.values, n)
	}
}

func (m *metrics) get(name string, labels ...string) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.values[name][labelSet(labels)]
}

func (m *metrics) write(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := make([]string, 0, len(m.values))
	for n := range m.values {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", n, metricKinds[n][1], n, metricKinds[n][0])
		keys := make([]string, 0, len(m.values[n]))
		for k := range m.values[n] {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(w, "%s%s %g\n", n, k, m.values[n][k])
		}
	}
}

func (m *metrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	m.write(w)
}

// collectGauges sets the gauges of plan 13.5 from the server's state, at each scrape. Label values
// are the closed sets of 13.5: a harness, an account of the vault (V11), a window name; never a
// worker, run, token or key id.
func (s *server) collectGauges() {
	now := s.now()
	for _, h := range []string{kindClaude, kindCodex} {
		s.metrics.set("vibemon_proxy_inflight", float64(s.inflightOf[h].Load()), "harness", h)
	}
	rows := s.readinessNow()
	s.mu.Lock()
	live := s.liveCountsLocked("", now)
	s.mu.Unlock()

	s.metrics.reset(accountGauges...) // a vault that cannot be read leaves them empty, not stale
	for _, r := range rows {
		a := r.c.Account
		l := []string{"harness", a.kind(), "account", a.Email}
		s.metrics.set("vibemon_runs", float64(live[a.UUID]), l...)
		s.metrics.set("vibemon_account_usable", b2f(r.ready), l...)
		s.metrics.set("vibemon_account_needs_login", b2f(needsLogin(a, r.c.Reason)), l...)
		if u := r.c.Usage; u != nil {
			s.metrics.set("vibemon_account_window_percent", u.Session.Percent, append(l, "window", "session")...)
			s.metrics.set("vibemon_account_window_percent", u.Weekly.Percent, append(l, "window", "weekly")...)
		}
	}
}

// accountGauges are what collectGauges writes of the accounts and their runs.
var accountGauges = []string{"vibemon_runs", "vibemon_account_usable", "vibemon_account_needs_login", "vibemon_account_window_percent"}

// forgetGauges drops them: once another replica is active they are its to show.
func (s *server) forgetGauges() {
	s.scrapeMu.Lock()
	defer s.scrapeMu.Unlock()
	s.metrics.reset(accountGauges...)
}

// readiness is an account as the ranking sees it now, and whether it can take a new run.
type readiness struct {
	c     candidate
	ready bool
}

// readinessNow is every ranked account by vault key: what the metric vibemon_account_usable and a named
// pool's count of ready accounts are both read from.
func (s *server) readinessNow() map[string]readiness {
	// The candidates come from the ranking that judges every model's window (its reasons, its usage);
	// an account is ready when a request of some model can have it, as pick judges by the request's
	// model (package 5): one full per-model window does not make it unusable.
	views := map[string]rankView{}
	var byFamily []rankView
	for _, kind := range []string{kindClaude, kindCodex} {
		if view, err := s.ranking(kind, ""); err == nil {
			views[kind] = view
		}
	}
	for _, family := range modelOrder {
		if view, err := s.ranking(kindClaude, family); err == nil {
			byFamily = append(byFamily, view)
		}
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	runnable := map[string]bool{}
	for _, view := range append(byFamily, views[kindClaude], views[kindCodex]) {
		for _, c := range view.runnable {
			runnable[c.Account.UUID] = true
		}
	}
	rows := map[string]readiness{}
	for _, view := range views {
		for _, c := range append(view.runnable, view.skipped...) {
			a := c.Account
			rows[a.UUID] = readiness{c, runnable[a.UUID] && !now.Before(s.benchedHere[a.UUID]) && !s.overBudgetLocked(a, now)}
		}
	}
	return rows
}

// needsLogin: the account's credential must be renewed or replaced. A dead login (needsReauth, or
// none that can send), or a bench for a credential upstream rejected: a login after its forced
// refresh failed, a setup-token or a key (the reasons of serveproxy.go). A passing refusal benches
// in this process only and never reaches these reasons.
func needsLogin(a *Account, reason string) bool {
	if a.NeedsReauth || a.APIKey == "" && a.unsendable() != "" {
		return true
	}
	for _, dead := range []string{"login rejected", "token rejected: replace", "key rejected"} {
		if strings.Contains(reason, dead) {
			return true
		}
	}
	return false
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
