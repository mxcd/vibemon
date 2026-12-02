package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"
)

// TestWebE2EServer serves the showcase fixture on a random loopback port for hack/web-e2e.ts (`just
// web-e2e`), with sandboxed state like every test, until the script posts /e2e/stop. The address
// goes to the file VIBEMON_E2E_ADDR_FILE names. The /e2e routes stand in for the monitor and the
// proxy: a poll that moves one account's numbers, a request on a session starting and ending, and a
// crowd of sessions on one account.
func TestWebE2EServer(t *testing.T) {
	addrFile := os.Getenv("VIBEMON_E2E_ADDR_FILE")
	if addrFile == "" {
		t.Skip("set VIBEMON_E2E_ADDR_FILE to serve the dashboard for the browser test")
	}
	m := webShowcase(t)
	const session = "3f2a9c1d-6e0b-4c55-9d1a-7b8e2f4a6c10"
	stop := make(chan struct{})
	var once sync.Once

	mux := http.NewServeMux()
	mux.Handle("/", m.webHandler())
	mux.HandleFunc("POST /e2e/bump", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		accounts := append([]panelAccount(nil), m.state.Accounts...)
		u := *accounts[1].Usage
		if u.Weekly.Percent += 4; u.Weekly.Percent > 99 {
			u.Weekly.Percent = 50
		}
		accounts[1].Usage = &u
		m.state.Accounts = accounts
		m.publish()
		m.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /e2e/begin", func(w http.ResponseWriter, r *http.Request) {
		m.watch.begin(session)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /e2e/end", func(w http.ResponseWriter, r *http.Request) {
		m.watch.answered(session, http.StatusOK)
		m.watch.end(session)
		w.WriteHeader(http.StatusNoContent)
	})
	// crowd puts 21 more sessions on b, 22 in all: a crew past the cap.
	mux.HandleFunc("POST /e2e/crowd", func(w http.ResponseWriter, r *http.Request) {
		m.sessions.mu.Lock()
		for i := range 21 {
			m.sessions.entries[fmt.Sprintf("b0%06d-crowd", i)] = sessionEntry{Account: "b", Seen: time.Now().Add(-time.Duration(i) * time.Minute)}
		}
		m.sessions.mu.Unlock()
		webWake()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /e2e/stop", func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(stop) })
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer srv.CloseClientConnections()

	if err := os.WriteFile(addrFile+".tmp", []byte(srv.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(addrFile+".tmp", addrFile); err != nil {
		t.Fatal(err)
	}
	t.Logf("serving %s", srv.URL)
	select {
	case <-stop:
	case <-time.After(5 * time.Minute):
		t.Error("the browser test did not post /e2e/stop within 5 minutes")
	}
}
