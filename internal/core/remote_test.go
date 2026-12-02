package core

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRemoteStatusShowsTheServersAccounts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/overview" || r.Header.Get("Authorization") != "Bearer vmk_read" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"accounts":[{"email":"team@example.com","kind":"claude","usage":{"session":{"percent":42},"weekly":{"percent":61}},"liveRuns":2}]}`))
	}))
	defer server.Close()
	var out bytes.Buffer
	if err := remoteStatus(&out, server.URL, "vmk_read"); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "team@example.com") || !strings.Contains(got, " 42%") || !strings.Contains(got, "2 live") {
		t.Fatalf("status: %q", got)
	}
	if err := remoteStatus(&out, server.URL, "vmk_wrong"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("a refused key: %v", err)
	}
	if env := remoteEnv("https://vibemon.example.com"); !strings.Contains(env, "ANTHROPIC_BASE_URL=https://vibemon.example.com") ||
		strings.Contains(env, "vmk_") {
		t.Fatalf("env: %q", env)
	}
}

// Finding 8: the key goes over https only, plain http to a loopback address excepted, and never
// follows a redirect.
func TestServerURLsAreHTTPSOrLoopback(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://vibemon.example.com": true, "https://vibemon.example.com/": true, "http://127.0.0.1:6661": true,
		"http://localhost:8080": true, "http://vibemon.example.com": false, "http://10.0.0.5": false,
		"https://vibemon.example.com/path": false, "ftp://x": false, "https://user:pw@vibemon.example.com": false,
	} {
		if _, err := serverURL(raw); (err == nil) != ok {
			t.Errorf("serverURL(%q): %v", raw, err)
		}
	}
	if serverClient.CheckRedirect == nil {
		t.Fatal("the client follows redirects")
	}
}
