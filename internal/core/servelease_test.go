package core

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func (s *server) inflightOfRun(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.runs[id]; r != nil {
		return r.inflight
	}
	return 0
}

// postLease sends a Claude request with a lease token over the network.
func postLease(t *testing.T, base, token string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", base+"/v1/messages", strings.NewReader(`{"model":"claude-x"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// A live token is admitted, its run's id is the token's, its usage counts under it (also as the
// usage not yet written to the database) and the token never goes upstream; two tokens of one user
// are two runs.
func TestServeLeaseTokenIsItsRun(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io"), prefs{}, map[string]http.HandlerFunc{"tok-a@x.io": sse(anthropicStream)})
	for _, token := range []string{"vmt_one", "vmt_one", "vmt_two"} {
		if w := call(s, "POST", "/v1/messages", token, nil); w.Code != 200 {
			t.Fatalf("%s: %d %s", token, w.Code, w.Body)
		}
	}
	for _, r := range stub.requests() {
		if strings.Contains(r.Header.Get("Authorization")+r.Header.Get("X-Api-Key"), "vmt_") {
			t.Fatal("a lease token went upstream")
		}
	}
	one, two := s.runs["one"], s.runs["two"]
	if one == nil || two == nil || len(s.runs) != 2 || !one.Lease || one.UserID != "user-lease" || one.Account != "u-a@x.io" {
		t.Fatalf("runs %+v", s.runs)
	}
	if one.Usage[0].Tokens["output"] != 16 || one.Pending[0].Tokens["output"] != 16 || two.Pending[0].Tokens["output"] != 8 {
		t.Fatalf("usage of one %+v, two %+v", one, two)
	}
	if s.userInflight["user-lease"] != 0 {
		t.Errorf("a lease token's requests counted against its user: %v", s.userInflight)
	}
}

// A lapsed, a revoked and a deactivated user's token (the admission answers the last two alike) are
// refused before anything goes upstream: the lapsed one with a retryable 503.
func TestServeRefusesLapsedAndRevokedTokensBeforeUpstream(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io"), prefs{}, nil)
	for token, want := range map[string]int{"vmt_lapsed": 503, "vmt_revoked": 401} {
		w := call(s, "POST", "/v1/messages", token, nil)
		if w.Code != want || !strings.Contains(w.Body.String(), `"type":"error"`) {
			t.Errorf("%s: %d %s", token, w.Code, w.Body)
		}
		if want == 503 && (w.Header().Get("Retry-After") != "30" || !strings.Contains(w.Body.String(), "overloaded_error")) {
			t.Errorf("a lapsed lease: Retry-After %q, %s", w.Header().Get("Retry-After"), w.Body)
		}
	}
	if n := len(stub.requests()); n != 0 || len(s.runs) != 0 {
		t.Fatalf("%d requests upstream, %d runs", n, len(s.runs))
	}
	// A lookup that fails is no refusal of the token: a 503 to send again, nothing upstream.
	s.keys.ResolveLease = func(context.Context, string) (string, string, time.Time, error) {
		return "", "", time.Time{}, io.ErrUnexpectedEOF
	}
	if w := call(s, "POST", "/v1/messages", "vmt_one", nil); w.Code != 503 || w.Header().Get("Retry-After") != "1" || len(stub.requests()) != 0 {
		t.Fatalf("an unreadable token: %d", w.Code)
	}
}

// runInflight bounds one token's requests in flight; userInflight does not bound a user's tokens:
// two tokens of one user hold 17 in flight together.
func TestServeLeaseBoundsPerToken(t *testing.T) {
	release := make(chan struct{})
	blocked := func(w http.ResponseWriter, r *http.Request) {
		<-release
		ok200(w, r)
	}
	s, _ := proxyServe(t, claudeLogins("a@x.io"), prefs{}, map[string]http.HandlerFunc{"tok-a@x.io": blocked})
	s.cfg.MaxInflight = 64
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	var wg sync.WaitGroup
	t.Cleanup(func() {
		close(release)
		wg.Wait()
	})
	for range s.cfg.RunInflight {
		wg.Go(func() { postLease(t, srv.URL, "vmt_one") })
	}
	waitFor(t, func() bool { return s.inflightOfRun("one") == s.cfg.RunInflight })
	if status, body := postLease(t, srv.URL, "vmt_one"); status != http.StatusTooManyRequests || !strings.Contains(body, "this run") {
		t.Fatalf("the 17th request of one token: %d %s", status, body)
	}
	wg.Go(func() { postLease(t, srv.URL, "vmt_two") })
	waitFor(t, func() bool { return s.inflightOfRun("two") == 1 })
	if got := s.inflight.Load(); got != int64(s.cfg.RunInflight)+1 {
		t.Fatalf("%d in flight, want 17 over two tokens of one user", got)
	}
}

// An answer whose usage is not complete counts in the run's unmetered: a Claude stream cut after
// message_start keeps its first counts, a Codex stream without response.completed has none.
func TestServeCountsUnmeteredAnswers(t *testing.T) {
	cut := anthropicStream[:strings.Index(anthropicStream, "event: content_block_delta")]
	v := claudeLogins("a@x.io")
	v["codex:key:o1"] = &Account{UUID: "codex:key:o1", Email: "o1", Kind: kindCodex, APIKey: "sk-proj-o"}
	s, _ := proxyServe(t, v, prefs{CodexOrder: []string{"codex:key:o1"}}, map[string]http.HandlerFunc{
		"tok-a@x.io": sse(cut), "sk-proj-o": sse("event: response.created\ndata: {\"type\":\"response.created\"}\n\n")})
	call(s, "POST", "/v1/messages", "vmt_one", nil)
	call(s, "POST", "/backend-api/codex/responses", "vmt_two", nil)
	r, codex := s.runs["one"], s.runs["two"]
	if r.Unmetered != 1 || r.PendingUnmetered != 1 || len(r.Pending) != 1 || r.Pending[0].Tokens["input"] != 3 {
		t.Fatalf("the cut Claude stream: %+v", r)
	}
	if codex.Unmetered != 1 || codex.PendingUnmetered != 1 || len(codex.Pending) != 0 {
		t.Fatalf("the Codex stream without its usage: %+v", codex)
	}
}

// The usage of lease runs leaves for the database as a batch: it is in runs.json before it is
// answered, answered again until acknowledged, read beside the pending usage until then, and kept by
// a restart.
func TestLeaseBatchTakeAckAndHeld(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io"), prefs{}, map[string]http.HandlerFunc{"tok-a@x.io": sse(anthropicStream)})
	engine := &Serve{server: s}
	call(s, "POST", "/v1/messages", "vmt_one", nil)
	held, batches := engine.HeldLeaseUsage([]string{"one", "unknown"})
	if len(held) != 1 || len(held["one"].Lines) != 4 || held["one"].InFlight != 0 || len(batches) != 0 {
		t.Fatalf("held %+v %+v", held, batches)
	}
	batch, err := engine.TakeLeaseBatch()
	if err != nil || len(batch.ID) != 32 || len(batch.Usage) != 1 || batch.Usage[0].TokenID != "one" || len(batch.Usage[0].Lines) != 4 {
		t.Fatalf("taken %+v %v", batch, err)
	}
	if raw, _ := os.ReadFile(runsPath()); !strings.Contains(string(raw), batch.ID) {
		t.Fatal("a batch is answered before it is in runs.json")
	}
	call(s, "POST", "/v1/messages", "vmt_one", nil) // pending again beside the batch
	again, _ := engine.TakeLeaseBatch()
	if again.ID != batch.ID || len(again.Usage[0].Lines) != 4 || again.Usage[0].Lines[2].Tokens != batch.Usage[0].Lines[2].Tokens {
		t.Fatalf("an unacknowledged batch is answered again, as it was: %+v", again)
	}
	held, batches = engine.HeldLeaseUsage([]string{"one"})
	if len(batches) != 1 || len(held["one"].Lines) != 4 {
		t.Fatalf("held beside the batch: %+v %+v", held, batches)
	}

	// A restart keeps the batch under its id; after the acknowledgement the next take is the pending.
	if err := s.saveRuns(); err != nil {
		t.Fatal(err)
	}
	restarted := newServer(s.cfg)
	if err := restarted.loadRuns(); err != nil {
		t.Fatal(err)
	}
	if replay, _ := (&Serve{server: restarted}).TakeLeaseBatch(); replay.ID != batch.ID {
		t.Fatalf("after a restart: %+v", replay)
	}
	engine.AckLeaseBatch(batch.ID)
	next, _ := engine.TakeLeaseBatch()
	if next.ID == "" || next.ID == batch.ID || next.Usage[0].Lines[3].Tokens != 8 {
		t.Fatalf("the pending after the acknowledgement: %+v", next)
	}
	engine.AckLeaseBatch(next.ID)
	if empty, err := engine.TakeLeaseBatch(); empty.ID != "" || err != nil {
		t.Fatalf("nothing to move: %+v %v", empty, err)
	}
}

// Review round 1, major 3: a flush whose batch was taken when the drain began loses nothing. The exit
// writes runs.json with the batch still unacknowledged (whether the database committed it or not),
// takes nothing after that, and the next start answers the batch again under its id.
func TestShutdownKeepsATakenBatch(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io"), prefs{}, map[string]http.HandlerFunc{"tok-a@x.io": sse(anthropicStream)})
	s.mon = newServerMonitor()
	engine := &Serve{server: s}
	call(s, "POST", "/v1/messages", "vmt_one", nil)
	batch, err := engine.TakeLeaseBatch() // the writer's flush, in its transaction when the signal comes
	if err != nil || batch.ID == "" {
		t.Fatal(err)
	}
	call(s, "POST", "/v1/messages", "vmt_one", nil) // a request the drain lets finish
	public, _ := net.Listen("tcp", "127.0.0.1:0")
	ops, _ := net.Listen("tcp", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.run(ctx, context.Background(), public, ops); err != nil {
		t.Fatal(err)
	}
	if late, _ := engine.TakeLeaseBatch(); late.ID != "" {
		t.Fatalf("after the exit nothing is taken: %+v", late)
	}
	restarted := newServer(s.cfg)
	if err := restarted.loadRuns(); err != nil {
		t.Fatal(err)
	}
	replay, _ := (&Serve{server: restarted}).TakeLeaseBatch()
	if replay.ID != batch.ID || restarted.runs["one"].Pending[0].Tokens["output"] != 8 {
		t.Fatalf("the next start: batch %+v, run %+v", replay, restarted.runs["one"])
	}
}

// Review round 1, major 4: a request checks its token again once it counts as in flight. A token
// revoked between the first check and the registration is refused there and sends nothing, so a
// usage read that saw no request in flight after the revocation stays true.
func TestServeLeaseChecksAgainOnceInFlight(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io"), prefs{}, nil)
	resolve := s.keys.ResolveLease
	var calls int
	s.keys.ResolveLease = func(ctx context.Context, text string) (string, string, time.Time, error) {
		calls++
		if calls == 2 { // revoked after the first check
			return "", "", time.Time{}, ErrKeyRefused
		}
		return resolve(ctx, text)
	}
	if w := call(s, "POST", "/v1/messages", "vmt_one", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked while admitted: %d %s", w.Code, w.Body)
	}
	if n := len(stub.requests()); n != 0 || s.inflightOfRun("one") != 0 {
		t.Fatalf("%d requests upstream, %d in flight", n, s.inflightOfRun("one"))
	}
	calls = 10
	if w := call(s, "POST", "/v1/messages", "vmt_one", nil); w.Code != 200 || len(stub.requests()) != 1 {
		t.Fatalf("a live token: %d", w.Code)
	}
	if s.runs["one"].UserID != "user-lease" {
		t.Fatalf("the run's user: %+v", s.runs["one"])
	}
}

// A client that goes away before the answer's usage event: the real meter counts the request as
// unmetered with its first counts, and the request is no longer in flight (review round 1, minor a).
func TestServeClientGoneBeforeTheUsageEvent(t *testing.T) {
	start := anthropicStream[:strings.Index(anthropicStream, "event: content_block_delta")]
	stalled := make(chan struct{})
	t.Cleanup(func() { close(stalled) })
	answer := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, start)
		http.NewResponseController(w).Flush()
		select { // the rest, with message_delta, never comes before the client is gone
		case <-stalled:
		case <-r.Context().Done():
		}
	}
	s, _ := proxyServe(t, claudeLogins("a@x.io"), prefs{}, map[string]http.HandlerFunc{"tok-a@x.io": answer})
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	ctx, hangUp := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/messages", strings.NewReader(`{"model":"claude-x"}`))
	req.Header.Set("Authorization", "Bearer vmt_one")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(resp.Body).ReadString('\n')
	if !strings.Contains(line, "message_start") {
		t.Fatalf("first line %q", line)
	}
	hangUp()
	resp.Body.Close()
	engine := &Serve{server: s}
	waitFor(t, func() bool {
		held, _ := engine.HeldLeaseUsage([]string{"one"})
		return held["one"].Unmetered == 1 && held["one"].InFlight == 0
	})
	held, _ := engine.HeldLeaseUsage([]string{"one"})
	for _, l := range held["one"].Lines {
		if l.Kind == "input" && l.Tokens != 3 || l.Kind == "output" && l.Tokens != 0 {
			t.Errorf("the first counts are kept: %+v", l)
		}
	}
}

// Review round 2: a batch is answered only once it is in runs.json, also when it is answered again
// after a save failed; else a commit and a crash would bring its usage back as pending, applied a
// second time under a new id.
func TestLeaseBatchIsAnsweredOnlyOnceSaved(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io"), prefs{}, map[string]http.HandlerFunc{"tok-a@x.io": sse(anthropicStream)})
	engine := &Serve{server: s}
	call(s, "POST", "/v1/messages", "vmt_one", nil)
	if err := s.saveRuns(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stateDir(), 0o500); err != nil { // runs.json cannot be replaced
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(stateDir(), 0o700) })
	for attempt := range 2 {
		if batch, err := engine.TakeLeaseBatch(); err == nil || batch.ID != "" {
			t.Fatalf("attempt %d with runs.json unwritable: %+v %v", attempt, batch, err)
		}
	}
	if err := os.Chmod(stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	batch, err := engine.TakeLeaseBatch()
	if err != nil || batch.ID == "" {
		t.Fatalf("once runs.json is writable: %+v %v", batch, err)
	}
	if raw, _ := os.ReadFile(runsPath()); !strings.Contains(string(raw), batch.ID) {
		t.Fatal("answered before it was saved")
	}
}
