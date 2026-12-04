package core

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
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
	// A lookup that fails is no refusal of the token: a 500, nothing upstream.
	s.keys.ResolveLease = func(context.Context, string) (string, string, time.Time, error) {
		return "", "", time.Time{}, io.ErrUnexpectedEOF
	}
	if w := call(s, "POST", "/v1/messages", "vmt_one", nil); w.Code != 500 || len(stub.requests()) != 0 {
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

// The usage of lease runs leaves for the database by take, comes back on a failed write, and what
// the process holds is read beside it with the requests in flight.
func TestLeaseUsageTakeReturnAndHeld(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io"), prefs{}, map[string]http.HandlerFunc{"tok-a@x.io": sse(anthropicStream)})
	engine := &Serve{server: s}
	call(s, "POST", "/v1/messages", "vmt_one", nil)
	held := engine.HeldLeaseUsage([]string{"one", "unknown"})
	if len(held) != 1 || len(held["one"].Lines) != 4 || held["one"].InFlight != 0 {
		t.Fatalf("held %+v", held)
	}
	taken := engine.TakeLeaseUsage()
	if len(taken) != 1 || taken[0].TokenID != "one" || len(taken[0].Lines) != 4 {
		t.Fatalf("taken %+v", taken)
	}
	if again := engine.TakeLeaseUsage(); len(again) != 0 || len(engine.HeldLeaseUsage([]string{"one"})["one"].Lines) != 0 {
		t.Fatalf("taken twice: %+v", again)
	}
	delete(s.runs, "one") // retain let it go meanwhile
	engine.ReturnLeaseUsage(taken)
	back := engine.HeldLeaseUsage([]string{"one"})["one"]
	if len(back.Lines) != 4 {
		t.Fatalf("returned %+v", back)
	}
	for _, l := range back.Lines {
		if l.Kind == "output" && (l.Tokens != 8 || l.Billing != "list" || l.Model != "claude-haiku-5-5" || l.CostMicroUSD == 0) {
			t.Errorf("output line %+v", l)
		}
	}
	s.retain()
	if s.runs["one"] == nil {
		t.Fatal("retain let unwritten usage go")
	}
}
