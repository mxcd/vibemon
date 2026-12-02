package main

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// The watch counts a request from its arrival until the answer is written out, and keeps the status.
func TestSessionWatchWrap(t *testing.T) {
	w := newSessionWatch(nil)
	release := make(chan struct{})
	inside := make(chan struct{})
	h := w.wrap(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(http.StatusTooManyRequests)
		close(inside)
		<-release
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set(sessionHeader, "feedface-0000")
	done := make(chan struct{})
	go func() { h.ServeHTTP(httptest.NewRecorder(), req); close(done) }()
	<-inside
	if got := w.snapshot()["feedface-0000"]; got.InFlight != 1 || got.Status != http.StatusTooManyRequests {
		t.Errorf("while streaming: %+v", got)
	}
	close(release)
	<-done
	if got := w.snapshot()["feedface-0000"]; got.InFlight != 0 || got.Status != http.StatusTooManyRequests {
		t.Errorf("after the answer: %+v", got)
	}
	var nilWatch *sessionWatch
	if nilWatch.wrap(h) == nil || len(nilWatch.snapshot()) != 0 {
		t.Error("a nil watch wraps nothing and has no traffic")
	}
}

// Through the auth proxy: a streamed answer is in flight until its last byte, its chunks still
// reach the client as they come (the recorder passes flushes through), and a request the Host check
// refuses is never counted.
func TestAuthProxyFeedsTheWatch(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte("event: message_start\n\n"))
		w.(http.Flusher).Flush()
		<-release
		w.Write([]byte("event: message_stop\n\n"))
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	watch := newSessionWatch(nil)
	read := func() (proxyCreds, error) { return proxyCreds{token: "tok", email: "a@x.io"}, nil }
	p := httptest.NewServer(newAuthProxy(u, read, proxyHooks{watch: watch}, nil))
	defer p.Close()

	req, _ := http.NewRequest(http.MethodPost, p.URL+"/v1/messages", strings.NewReader("{}"))
	req.Header.Set(sessionHeader, "abcdef12-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != "event: message_start\n" {
		t.Fatalf("the first event must arrive before the stream ends: %q %v", line, err)
	}
	if got := watch.snapshot()["abcdef12-stream"]; got.InFlight != 1 || got.Status != http.StatusOK {
		t.Errorf("mid-stream: %+v", got)
	}
	close(release)
	resp.Body.Close()
	waitFor(t, func() bool { return watch.snapshot()["abcdef12-stream"].InFlight == 0 })

	foreign, _ := http.NewRequest(http.MethodPost, p.URL+"/v1/messages", strings.NewReader("{}"))
	foreign.Host = "evil.example:6661"
	foreign.Header.Set(sessionHeader, "evil0000-session")
	if resp, err := http.DefaultClient.Do(foreign); err == nil {
		resp.Body.Close()
	}
	if _, seen := watch.snapshot()["evil0000-session"]; seen {
		t.Error("a request the Host check refused must not show")
	}

	// The proxy's own answers (its 429 and 503, here a 502 for an upstream gone) are a session's last
	// status like any other.
	up.Close()
	req, _ = http.NewRequest(http.MethodPost, p.URL+"/v1/messages", strings.NewReader("{}"))
	req.Header.Set(sessionHeader, "abcdef12-stream")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
	}
	if got := watch.snapshot()["abcdef12-stream"]; got.Status != http.StatusBadGateway || got.InFlight != 0 {
		t.Errorf("after the proxy's own answer: %+v", got)
	}
}

// waitFor polls cond for up to two seconds: the end of a proxied exchange lands after the client
// has its last byte.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met within 2s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The dashboard's view of the Codex proxy: the sticky account and the exchanges in flight, each
// change announced.
func TestCodexProxyLive(t *testing.T) {
	sandbox(t) // the bench is written to fleet.json
	p := &codexProxy{now: time.Now, benched: map[string]time.Time{}}
	woken := 0
	p.onActivity = func() { woken++ }
	if email, n, _ := p.live(); email != "" || n != 0 {
		t.Errorf("before any pick: %q %d", email, n)
	}
	p.setCurrent(codexCreds{codexAccount: codexAccount{Key: "codex:c@x.io", Email: "c@x.io"}})
	_, end := p.claim(time.Now())
	if email, n, _ := p.live(); email != "c@x.io" || n != 1 {
		t.Errorf("one exchange on c: %q %d", email, n)
	}
	end()
	end()
	if _, n, last := p.live(); n != 0 || woken != 2 || last.IsZero() {
		t.Errorf("after the end: %d in flight, %d wakes, last end %s; want 0, 2 and a time", n, woken, last)
	}
	p.benchLocked(codexAccount{Key: "codex:c@x.io", Email: "c@x.io"}, time.Now().Add(time.Hour), "test")
	if email, _, _ := p.live(); email != "" {
		t.Errorf("a bench drops the sticky account, still %q", email)
	}
}

// Requests of one session run in parallel, and a prune window opens while they do: whatever starts
// the prune must not read the session's entry outside the lock. Run with -race.
func TestSessionWatchPruneWhileOneSessionRunsInParallel(t *testing.T) {
	w := newSessionWatch(nil)
	for range 200 {
		w.mu.Lock()
		w.pruned = time.Time{} // the window is open for the next change
		w.mu.Unlock()
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w.begin("same-session")
				w.end("same-session")
			}()
		}
		wg.Wait()
	}
	if got := w.snapshot()["same-session"]; got.InFlight != 0 {
		t.Errorf("in flight after every request ended: %d", got.InFlight)
	}
}
