package main

import (
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// The exposition parses as the text format, and no label value is a worker id or a token.
func TestMetricsExposition(t *testing.T) {
	s, _ := testServe(t)
	call(s, "POST", "/v1/messages", claudeToken(), nil)
	call(s, "POST", "/backend-api/codex/responses", "vmr1.x", nil)
	call(s, "HEAD", "/api/hello", "", nil)
	s.metrics.inc("vibemon_proxy_refused_total", "harness", "claude", "reason", "a \"quoted\"\nvalue\\")
	// Accounts for the gauges: a usable login with cached windows, a dead login, a login whose
	// refresh was rejected (benched), a Codex key; a live run on the first, one unreported run.
	// Also: a setup-token and a key whose credentials upstream rejected, and an account full on one
	// model's window only (usable: other models still go there, as pick judges by the model).
	v := claudeLogins("a@x.io", "b@x.io", "c@x.io", "f@x.io")
	v["u-b@x.io"].NeedsReauth = true
	v["codex:key:k"] = &Account{UUID: "codex:key:k", Email: "k", Kind: kindCodex, APIKey: "sk-x"}
	v["d@x.io"] = &Account{UUID: "d@x.io", Email: "d@x.io", HeadlessToken: "sk-ant-oat-x"}
	v["key:e"] = &Account{UUID: "key:e", Email: "e", APIKey: "sk-ant-api-x"}
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	cacheUsage(map[string]Usage{"u-a@x.io": {Session: Gauge{Percent: 12.5, ResetsAt: &later}, Weekly: Gauge{Percent: 40, ResetsAt: &later}, FetchedAt: time.Now()}})
	benchAccount("u-c@x.io", time.Now().Add(24*time.Hour), "login rejected: vibemon capture --stdin")
	benchAccount("d@x.io", time.Now().Add(24*time.Hour), "token rejected: replace with vibemon add-token")
	benchAccount("key:e", time.Now().Add(24*time.Hour), "key rejected: replace with vibemon add-key")
	updateFleet(func(st *fleetState) {
		st.Usage["u-f@x.io"] = Usage{Session: Gauge{Label: "Session"}, Weekly: Gauge{Label: "Weekly", Percent: 10},
			Scoped: &Gauge{Label: "Fable", Percent: 100, ResetsAt: &later}, FetchedAt: time.Now()}
	})
	s.mu.Lock()
	s.runs[testWorker] = &run{KeyID: claudeKeyID, EndpointID: s.cfg.endpointOf[claudeKeyID], Account: "u-a@x.io",
		Expires: serveNow.Add(time.Hour).Unix(), FirstAt: serveNow, LastAt: serveNow, Seq: 2, Acked: 1}
	s.mu.Unlock()
	s.started = serveNow.Add(-90 * time.Second)
	s.inflightOf[kindCodex].Add(2)
	s.dropRankings() // the request above ranked the empty vault; the ranking is cached for 5 s

	w := httptest.NewRecorder()
	s.opsHandler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Errorf("content type %q", ct)
	}
	out := w.Body.String()
	sample := regexp.MustCompile(`^[a-z_]+(\{[a-z_]+="(?:[^"\\\n]|\\.)*"(,[a-z_]+="(?:[^"\\\n]|\\.)*")*\})? [0-9.e+-]+$`)
	typed := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		switch {
		case strings.HasPrefix(line, "# HELP "):
		case strings.HasPrefix(line, "# TYPE "):
			f := strings.Fields(line)
			if len(f) != 4 || (f[3] != "counter" && f[3] != "gauge") {
				t.Errorf("type line %q", line)
			}
			typed[f[2]] = true
		case !sample.MatchString(line):
			t.Errorf("not a sample line: %q", line)
		case !typed[line[:strings.IndexAny(line, "{ ")]]:
			t.Errorf("sample before its TYPE: %q", line)
		}
	}
	for _, want := range []string{
		`vibemon_build_info{version="dev"} 1`,
		`vibemon_proxy_requests_total{harness="claude",code="503"} 1`,
		`vibemon_proxy_requests_total{harness="claude",code="200"} 1`,
		`vibemon_proxy_refused_total{harness="codex",reason="malformed"} 1`,
		`vibemon_proxy_inflight{harness="claude"} 0`,
		`vibemon_proxy_inflight{harness="codex"} 2`,
		`vibemon_runs{harness="claude",account="a@x.io"} 1`,
		`vibemon_runs{harness="claude",account="b@x.io"} 0`,
		`vibemon_account_usable{harness="claude",account="a@x.io"} 1`,
		`vibemon_account_usable{harness="claude",account="b@x.io"} 0`,
		`vibemon_account_usable{harness="claude",account="c@x.io"} 0`,
		`vibemon_account_usable{harness="codex",account="k"} 1`,
		`vibemon_account_needs_login{harness="claude",account="a@x.io"} 0`,
		`vibemon_account_needs_login{harness="claude",account="b@x.io"} 1`,
		`vibemon_account_needs_login{harness="claude",account="c@x.io"} 1`,
		`vibemon_account_needs_login{harness="codex",account="k"} 0`,
		`vibemon_account_needs_login{harness="claude",account="d@x.io"} 1`,
		`vibemon_account_needs_login{harness="claude",account="e"} 1`,
		`vibemon_account_usable{harness="claude",account="d@x.io"} 0`,
		`vibemon_account_usable{harness="claude",account="f@x.io"} 1`,
		`vibemon_account_window_percent{harness="claude",account="a@x.io",window="session"} 12.5`,
		`vibemon_account_window_percent{harness="claude",account="a@x.io",window="weekly"} 40`,
		`vibemon_usage_unreported_runs 1`,
		`vibemon_holo_grants_age_seconds 90`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %s in\n%s", want, out)
		}
	}
	for _, secret := range []string{testWorker, claudeToken(), claudeSecret, "sk-x", "u-a@x.io", claudeKeyID} {
		if strings.Contains(out, secret) {
			t.Errorf("the metrics carry %q", secret)
		}
	}

	// A grants read that answered resets the age; an account that left the vault leaves the gauges.
	s.mu.Lock()
	s.grantsAt[s.cfg.endpointOf[claudeKeyID]] = serveNow.Add(-5 * time.Second)
	s.mu.Unlock()
	delete(v, "u-c@x.io")
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	s.dropRankings()
	w = httptest.NewRecorder()
	s.opsHandler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if out := w.Body.String(); !strings.Contains(out, "vibemon_holo_grants_age_seconds 5\n") || strings.Contains(out, "c@x.io") {
		t.Errorf("after a grants read and a removal:\n%s", out)
	}
}

// Concurrent scrapes each see every account series: collect resets them before it sets them.
func TestMetricsConcurrentScrapesAreWhole(t *testing.T) {
	s, _ := testServe(t)
	if err := saveVault(claudeLogins("a@x.io", "b@x.io", "c@x.io")); err != nil {
		t.Fatal(err)
	}
	h := s.opsHandler()
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 20 {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
				if n := strings.Count(w.Body.String(), "vibemon_account_usable{"); n != 3 {
					t.Errorf("a scrape saw %d of 3 accounts", n)
					return
				}
			}
		})
	}
	wg.Wait()
}
