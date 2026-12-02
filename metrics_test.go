package main

import (
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// The exposition parses as the text format, and no label value is a worker id or a token.
func TestMetricsExposition(t *testing.T) {
	s, _ := testServe(t)
	call(s, "POST", "/v1/messages", claudeToken(), nil)
	call(s, "POST", "/backend-api/codex/responses", "vmr1.x", nil)
	call(s, "HEAD", "/api/hello", "", nil)
	s.metrics.inc("vibemon_proxy_refused_total", "harness", "claude", "reason", "a \"quoted\"\nvalue\\")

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
		`vibemon_proxy_refused_total{harness="claude",reason="no-account"} 1`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %s in\n%s", want, out)
		}
	}
	for _, secret := range []string{testWorker, claudeToken(), claudeSecret} {
		if strings.Contains(out, secret) {
			t.Errorf("the metrics carry %q", secret)
		}
	}
}
