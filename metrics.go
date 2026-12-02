package main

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
	"vibemon_usage_dropped_runs_total":    {"counter", "Run records deleted with totals holo never acknowledged."},
	"vibemon_holo_calls_total":            {"counter", "Calls to holo, by call (grants, usage) and outcome (ok, failed, refused)."},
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
