package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// A stub of holo at holo's exact paths (phase 2 C7.6, C8): it answers only
// GET /api/v1/vibemon-endpoints/<id>/grants and POST /api/v1/vibemon/usage, each with the
// endpoint's own key as a bearer; every other path is 404, a wrong key 401.

const (
	holoEndpointX = "6f1d2a7b-0d4f-4c0b-9a57-8a53e0010001" // Claude, key ids claude-1 and claude-2
	holoEndpointY = "6f1d2a7b-0d4f-4c0b-9a57-8a53e0010002" // Codex, key id codex-1
)

var holoKeys = map[string]string{holoEndpointX: "holo-key-x", holoEndpointY: "holo-key-y"}

type usageCall struct {
	endpoint string // resolved from the caller's key, as holo does
	entries  []usageEntry
}

type holoStub struct {
	mu      sync.Mutex
	grants  map[string]func() (int, string)                     // by endpoint: the answer of its grants read
	usage   func(endpoint string, e []usageEntry) (int, string) // nil: 200 with nothing refused
	calls   []usageCall
	grantsN int
}

func (h *holoStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	endpoint := ""
	for e, k := range holoKeys {
		if r.Header.Get("Authorization") == "Bearer "+k {
			endpoint = e
		}
	}
	answer := func(status int, body string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}
	switch {
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/v1/vibemon-endpoints/") && strings.HasSuffix(r.URL.Path, "/grants"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/vibemon-endpoints/"), "/grants")
		h.grantsN++
		if f := h.grants[id]; f == nil {
			answer(404, `{"code":"not_found"}`)
		} else if endpoint != id {
			answer(401, `{"code":"unauthenticated"}`)
		} else {
			answer(f())
		}
	case r.Method == "POST" && r.URL.Path == "/api/v1/vibemon/usage":
		if endpoint == "" {
			answer(401, `{"code":"unauthenticated"}`)
			return
		}
		var req struct {
			Entries []usageEntry `json:"entries"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || len(req.Entries) == 0 || len(req.Entries) > usageBatchMax {
			answer(400, `{"code":"invalid","fields":{"entries":"1 to 500"}}`)
			return
		}
		h.calls = append(h.calls, usageCall{endpoint, req.Entries})
		if h.usage != nil {
			answer(h.usage(endpoint, req.Entries))
			return
		}
		answer(200, `{"refused":[]}`)
	default:
		answer(404, `{"code":"not_found"}`)
	}
}

func (h *holoStub) takeCalls() []usageCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.calls
	h.calls = nil
	return c
}

func grantsOf(status int, workers ...string) func() (int, string) {
	raw, _ := json.Marshal(map[string]any{"workers": workers})
	return func() (int, string) { return status, string(raw) }
}

// holoServe is a server whose three endpoints report to the stub: claude-1 and claude-2 are one
// endpoint during a rotation (X), codex-1 another (Y).
func holoServe(t *testing.T, stub *holoStub) *server {
	t.Helper()
	cfg, err := loadServerConfig(holoServeConfig(t, stub))
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(cfg)
	s.now = func() time.Time { return serveNow }
	return s
}

// holoServeConfig sandboxes the test and writes holoServe's server.json, for a test that opens serve
// from it.
func holoServeConfig(t *testing.T, stub *holoStub) string {
	t.Helper()
	sandbox(t)
	hs := httptest.NewServer(stub)
	t.Cleanup(hs.Close)
	return serveConfigFile(t, func(d map[string]any) {
		dir := t.TempDir()
		keyX, keyY := writeSecret(t, dir, "x", holoKeys[holoEndpointX]+"\n", 0o600), writeSecret(t, dir, "y", holoKeys[holoEndpointY], 0o600)
		holo := func(e, key string) map[string]any {
			return map[string]any{"url": hs.URL + "/", "endpointId": e, "keyFile": key}
		}
		d["endpoints"] = []any{
			map[string]any{"keyId": claudeKeyID, "harness": "claude", "secretFile": writeSecret(t, dir, "c1", claudeSecret, 0o600), "holo": holo(holoEndpointX, keyX)},
			map[string]any{"keyId": "claude-2", "harness": "claude", "secretFile": writeSecret(t, dir, "c2", strings.Repeat("d", 32), 0o600), "holo": holo(holoEndpointX, keyX)},
			map[string]any{"keyId": codexKeyID, "harness": "codex", "secretFile": writeSecret(t, dir, "x1", codexSecret, 0o600), "holo": holo(holoEndpointY, keyY)},
		}
	})
}

// meteredRun gives worker's run (created on keyID's endpoint when missing) one answer of model.
func meteredRun(s *server, worker, keyID, model string, billed bool, input int64) {
	s.mu.Lock()
	if s.runs[worker] == nil {
		s.runs[worker] = &run{KeyID: keyID, EndpointID: s.cfg.endpointOf[keyID], Expires: serveNow.Add(time.Hour).Unix(),
			FirstAt: serveNow, LastAt: serveNow}
	}
	s.mu.Unlock()
	a := &Account{UUID: "u-a", Email: "a@x.io"}
	if billed {
		a = &Account{UUID: "key:k", Email: "k", APIKey: "sk-ant-api-x"}
	}
	s.recordUsage(worker, s.cfg.harness[keyID], a, usage{Model: model, Input: input, Output: 1}, true)
}

var bg = context.Background()

func TestGrantsAtHolosPath(t *testing.T) {
	stub := &holoStub{grants: map[string]func() (int, string){holoEndpointX: grantsOf(200, testWorker)}}
	s := holoServe(t, stub)
	s.readGrants(bg)
	tok := runToken{KeyID: claudeKeyID, Worker: testWorker}
	if !s.endedLocked(tok) || s.metrics.get("vibemon_holo_calls_total", "call", "grants", "outcome", "ok") != 1 {
		t.Fatalf("the listed worker must be ended, read at holo's path with the endpoint's key: %v", s.ended)
	}
	tokenOf := func() string {
		return signRunToken([]byte(claudeSecret), claudeKeyID, testWorker, serveNow.Add(time.Hour))
	}
	if w := call(s, "POST", "/v1/messages", tokenOf(), nil); w.Code != 401 || !strings.Contains(w.Body.String(), "ended") {
		t.Fatalf("an ended run: %d %s", w.Code, w.Body)
	}
	stub.grants[holoEndpointX] = func() (int, string) { return 503, "" }
	s.readGrants(bg)
	if w := call(s, "POST", "/v1/messages", tokenOf(), nil); w.Code != 401 {
		t.Fatalf("after a failed read the run stays ended: %d", w.Code)
	}
}

func TestGrantsReplaceTheList(t *testing.T) {
	stub := &holoStub{grants: map[string]func() (int, string){holoEndpointX: grantsOf(200, workerID(1), workerID(2))}}
	s := holoServe(t, stub)
	s.readGrants(bg)
	stub.grants[holoEndpointX] = grantsOf(200, workerID(3))
	s.readGrants(bg)
	for n, want := range map[int]bool{1: false, 2: false, 3: true} {
		if got := s.endedLocked(runToken{KeyID: claudeKeyID, Worker: workerID(n)}); got != want {
			t.Errorf("worker %d ended %v, want %v", n, got, want)
		}
	}
}

func TestGrantsFailureKeepsTheLastList(t *testing.T) {
	stub := &holoStub{grants: map[string]func() (int, string){holoEndpointX: grantsOf(200, workerID(1))}}
	s := holoServe(t, stub)
	s.readGrants(bg)
	stub.grants[holoEndpointX] = func() (int, string) { return 200, "not json" }
	s.readGrants(bg)
	stub.grants[holoEndpointX] = func() (int, string) { return 502, "" }
	s.readGrants(bg)
	// A 200 without "workers" (a maintenance page, an auth proxy) must not re-admit every ended run.
	stub.grants[holoEndpointX] = func() (int, string) { return 200, `{"status":"ok"}` }
	s.readGrants(bg)
	if !s.endedLocked(runToken{KeyID: claudeKeyID, Worker: workerID(1)}) {
		t.Fatal("a failed read must keep the last list")
	}
	if n := s.metrics.get("vibemon_holo_calls_total", "call", "grants", "outcome", "failed"); n != 3 {
		t.Fatalf("failed reads counted %v", n)
	}
	stub.grants[holoEndpointX] = func() (int, string) { return 200, `{"workers":null}` }
	s.readGrants(bg)
	if s.endedLocked(runToken{KeyID: claudeKeyID, Worker: workerID(1)}) || s.metrics.get("vibemon_holo_calls_total", "call", "grants", "outcome", "ok") != 2 {
		t.Fatal(`"workers": null is an empty list`)
	}
}

// A usage call that hangs must not hold back the grants read (6.2's 10 s).
func TestHoloLoopsGrantsDoNotWaitForUsage(t *testing.T) {
	defer func(g, u time.Duration) { grantsEvery, usageEvery = g, u }(grantsEvery, usageEvery)
	grantsEvery, usageEvery = time.Millisecond, time.Millisecond
	inUsage, release, reads := make(chan struct{}, 1), make(chan struct{}), make(chan struct{}, 100)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/vibemon/usage" {
			select {
			case inUsage <- struct{}{}:
			default:
			}
			<-release
			return
		}
		select {
		case reads <- struct{}{}:
		default:
		}
		w.Write([]byte(`{"workers":[]}`))
	}))
	defer hs.Close()
	defer close(release)
	s := holoServe(t, &holoStub{})
	for _, h := range s.cfg.holos {
		h.URL = hs.URL
	}
	meteredRun(s, workerID(1), claudeKeyID, "claude-opus-5-5", false, 1)
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { s.holoLoops(ctx); close(done) }()
	// On the way out: stop the loops and wait for them, then free the hung call; the intervals are
	// restored last (the first defer), when nothing reads them.
	defer func() { <-done }()
	defer cancel()
	<-inUsage
	for len(reads) > 0 { // reads before the usage call hung
		<-reads
	}
	select {
	case <-reads:
	case <-time.After(10 * time.Second):
		t.Fatal("no grants read while a usage call hangs")
	}
}

func TestGrantsConfigErrorIsTold(t *testing.T) {
	logs := captureLog(t)
	stub := &holoStub{grants: map[string]func() (int, string){}} // no endpoint known: every read is 404
	s := holoServe(t, stub)
	s.readGrants(bg)
	s.readGrants(bg)
	if n := s.metrics.get("vibemon_holo_calls_total", "call", "grants", "outcome", "refused"); n != 4 {
		t.Fatalf("two reads of two endpoints refused, counted %v", n)
	}
	if n := strings.Count(logs.String(), "check holo.endpointId and holo.keyFile"); n != 2 {
		t.Fatalf("one line per endpoint and change, got %d:\n%s", n, logs)
	}
	if w := call(s, "POST", "/v1/messages", claudeToken(), nil); w.Code == 401 {
		t.Fatalf("a configuration error must keep admitting: %s", w.Body)
	}
	stub.grants[holoEndpointX] = func() (int, string) { return 503, "" }
	s.readGrants(bg)
	if s.metrics.get("vibemon_holo_calls_total", "call", "grants", "outcome", "failed") != 1 ||
		!strings.Contains(logs.String(), "holo unreachable (503)") {
		t.Fatalf("a 503 is holo unreachable:\n%s", logs)
	}
}

func TestGrantsOneListPerEndpoint(t *testing.T) {
	stub := &holoStub{grants: map[string]func() (int, string){holoEndpointX: grantsOf(200, workerID(1)), holoEndpointY: grantsOf(200)}}
	s := holoServe(t, stub)
	s.readGrants(bg)
	if stub.grantsN != 2 {
		t.Fatalf("two key ids of one endpoint are one read: %d reads", stub.grantsN)
	}
	for _, key := range []string{claudeKeyID, "claude-2"} {
		if !s.endedLocked(runToken{KeyID: key, Worker: workerID(1)}) {
			t.Errorf("a token of %s must be ended", key)
		}
	}
	if s.endedLocked(runToken{KeyID: codexKeyID, Worker: workerID(1)}) {
		t.Error("another endpoint's list must not end it")
	}
}

func TestEndedRunIsRefusedAfterARestart(t *testing.T) {
	stub := &holoStub{grants: map[string]func() (int, string){holoEndpointX: grantsOf(200, testWorker)}}
	s := holoServe(t, stub)
	s.readGrants(bg)
	if err := s.saveRuns(); err != nil {
		t.Fatal(err)
	}
	again := newServer(s.cfg)
	again.now = s.now
	if err := again.loadRuns(); err != nil {
		t.Fatal(err)
	}
	stub.grants[holoEndpointX] = func() (int, string) { return 503, "" } // holo unreachable after the restart
	again.readGrants(bg)
	if w := call(again, "POST", "/v1/messages", claudeToken(), nil); w.Code != 401 || !strings.Contains(w.Body.String(), "ended") {
		t.Fatalf("an ended run after a restart: %d %s", w.Code, w.Body)
	}
}

func TestUsageGoesWithTheRunsEndpoint(t *testing.T) {
	stub := &holoStub{}
	s := holoServe(t, stub)
	meteredRun(s, workerID(1), claudeKeyID, "claude-opus-5-5", false, 10)
	meteredRun(s, workerID(2), "claude-2", "claude-opus-5-5", true, 20)
	meteredRun(s, workerID(3), codexKeyID, "gpt-5.5", false, 30)
	s.reportUsage(bg)
	calls := stub.takeCalls()
	if len(calls) != 2 {
		t.Fatalf("one call per endpoint, got %d", len(calls))
	}
	for _, c := range calls {
		want := map[string]bool{workerID(1): c.endpoint == holoEndpointX, workerID(2): c.endpoint == holoEndpointX, workerID(3): c.endpoint == holoEndpointY}
		for _, e := range c.entries {
			if !want[e.WorkerID] {
				t.Errorf("endpoint %s got an entry of %s", c.endpoint, e.WorkerID)
			}
		}
	}
	// The shape of holo's VibemonUsageEntry: totals per model, kind and billing; no zero kind.
	got := map[string]usageEntry{}
	for _, c := range calls {
		for _, e := range c.entries {
			got[e.WorkerID+" "+e.Kind] = e
		}
	}
	if e := got[workerID(2)+" input"]; e.Billing != "billed" || e.Tokens != 20 || e.Model != "claude-opus-5-5" || e.CostMicroUSD <= 0 {
		t.Errorf("a key's entry: %+v", e)
	}
	if e := got[workerID(1)+" input"]; e.Billing != "list" || e.Tokens != 10 {
		t.Errorf("a subscription's entry: %+v", e)
	}
	if _, ok := got[workerID(1)+" cache-read"]; ok || len(got) != 6 {
		t.Errorf("entries: %v", got)
	}
}

func TestUsageSendsUnpricedAsAnUpperBound(t *testing.T) {
	stub := &holoStub{}
	s := holoServe(t, stub)
	meteredRun(s, workerID(1), claudeKeyID, "claude-unknown-9", false, 10)
	meteredRun(s, workerID(1), claudeKeyID, "claude-opus-5-5", false, 10)
	s.reportUsage(bg)
	for _, c := range stub.takeCalls() {
		for _, e := range c.entries {
			if e.Unpriced != (e.Model == "claude-unknown-9") {
				t.Errorf("unpriced on %+v", e)
			}
		}
	}
	raw, _ := json.Marshal(usageEntry{Model: "m"})
	if strings.Contains(string(raw), "unpriced") {
		t.Errorf("a priced entry carries no unpriced field: %s", raw)
	}
}

func TestUsageReportsTotalsOnce(t *testing.T) {
	stub := &holoStub{}
	s := holoServe(t, stub)
	meteredRun(s, workerID(1), claudeKeyID, "claude-opus-5-5", false, 10)
	s.reportUsage(bg)
	s.reportUsage(bg)
	if n := len(stub.takeCalls()); n != 1 {
		t.Fatalf("a pass without a change sends nothing: %d calls", n)
	}
	meteredRun(s, workerID(1), claudeKeyID, "claude-opus-5-5", false, 5)
	s.reportUsage(bg)
	calls := stub.takeCalls()
	if len(calls) != 1 || calls[0].entries[0].Tokens != 15 {
		t.Fatalf("a moved total goes as the total: %+v", calls)
	}
}

func TestUsageRetriesUntilAcknowledged(t *testing.T) {
	logs := captureLog(t)
	status := 404
	stub := &holoStub{grants: map[string]func() (int, string){}, // grants 404 too: holo's ingress in a rollout
		usage: func(string, []usageEntry) (int, string) { return status, `{}` }}
	s := holoServe(t, stub)
	meteredRun(s, workerID(1), claudeKeyID, "claude-opus-5-5", false, 10)
	s.readGrants(bg)
	s.reportUsage(bg)
	status = 503
	s.reportUsage(bg)
	if n := len(stub.takeCalls()); n != 2 {
		t.Fatalf("a usage 404 while grants fail, then a 503: sent again, %d calls", n)
	}
	// holo is there (grants 200), its usage route is not: before release 2b, logged once, acknowledged.
	status = 404
	stub.grants[holoEndpointX] = grantsOf(200)
	s.readGrants(bg)
	s.reportUsage(bg)
	s.reportUsage(bg)
	if n := len(stub.takeCalls()); n != 1 {
		t.Fatalf("a 404 before release 2b is acknowledged: %d calls", n)
	}
	if strings.Count(logs.String(), "before its release 2b") != 1 ||
		s.metrics.get("vibemon_holo_calls_total", "call", "usage", "outcome", "refused") != 2 {
		t.Fatalf("logged once, counted refused:\n%s", logs)
	}
}

func TestUsageBadRequestIsolatesTheRun(t *testing.T) {
	logs := captureLog(t)
	bad := workerID(2)
	stub := &holoStub{usage: func(_ string, es []usageEntry) (int, string) {
		for _, e := range es {
			if e.WorkerID == bad {
				return 400, `{"code":"invalid","fields":{"entries[0].model":"too long"}}`
			}
		}
		return 200, `{"refused":[]}`
	}}
	s := holoServe(t, stub)
	for n := 1; n <= 3; n++ {
		meteredRun(s, workerID(n), claudeKeyID, "claude-opus-5-5", false, 10)
	}
	s.reportUsage(bg)
	if c := stub.takeCalls(); len(c) != 1 || !strings.Contains(logs.String(), "invalid (fields entries[0].model)") {
		t.Fatalf("one batch answered 400: %d calls\n%s", len(c), logs)
	}
	s.reportUsage(bg)
	if c := stub.takeCalls(); len(c) != 3 {
		t.Fatalf("the next pass sends one call per run: %d", len(c))
	}
	s.reportUsage(bg)
	if c := stub.takeCalls(); len(c) != 0 {
		t.Fatalf("the others are acknowledged and the bad one refused: %d calls", len(c))
	}
	// An isolated run above 500 entries still goes in calls of at most 500.
	big := workerID(9)
	for m := range 300 {
		meteredRun(s, big, claudeKeyID, fmt.Sprintf("claude-m%d", m), false, 1)
	}
	s.mu.Lock()
	s.isolate[big] = true
	s.mu.Unlock()
	s.reportUsage(bg)
	if c := stub.takeCalls(); len(c) != 2 || len(c[0].entries) != usageBatchMax || len(c[1].entries) != 100 || s.runs[big].Acked != s.runs[big].Seq {
		t.Fatalf("an isolated run of 600 entries: %d calls", len(c))
	}
	if !s.runs[bad].Refused || s.runs[workerID(1)].Refused || s.runs[workerID(1)].Acked != s.runs[workerID(1)].Seq {
		t.Fatalf("runs: %+v %+v", s.runs[bad], s.runs[workerID(1)])
	}
}

func TestUsageRefusedWorkerIsNotSentAgain(t *testing.T) {
	stub := &holoStub{usage: func(string, []usageEntry) (int, string) {
		return 200, fmt.Sprintf(`{"refused":[{"workerId":%q,"reason":"unknown worker"}]}`, workerID(1))
	}}
	s := holoServe(t, stub)
	meteredRun(s, workerID(1), claudeKeyID, "claude-opus-5-5", false, 10)
	meteredRun(s, workerID(2), claudeKeyID, "claude-opus-5-5", false, 10)
	s.reportUsage(bg)
	meteredRun(s, workerID(1), claudeKeyID, "claude-opus-5-5", false, 10)
	meteredRun(s, workerID(2), claudeKeyID, "claude-opus-5-5", false, 10)
	stub.takeCalls()
	s.reportUsage(bg)
	calls := stub.takeCalls()
	if len(calls) != 1 || calls[0].entries[0].WorkerID != workerID(2) {
		t.Fatalf("only the accepted worker goes again: %+v", calls)
	}
}

func TestUsageBatchesOf500(t *testing.T) {
	stub := &holoStub{}
	s := holoServe(t, stub)
	// 400 runs of two entries (input, output) each: 800 entries in two calls, no run split.
	for n := 1; n <= 400; n++ {
		meteredRun(s, workerID(n), claudeKeyID, "claude-opus-5-5", false, 1)
	}
	s.reportUsage(bg)
	calls, total := stub.takeCalls(), 0
	for _, c := range calls {
		if len(c.entries) > usageBatchMax {
			t.Fatalf("a call of %d entries", len(c.entries))
		}
		total += len(c.entries)
	}
	if len(calls) != 2 || total != 800 {
		t.Fatalf("%d calls, %d entries", len(calls), total)
	}
	// A run above the bound alone spans calls, and is acknowledged once all of them answered.
	big := workerID(999)
	for m := range 300 {
		meteredRun(s, big, claudeKeyID, fmt.Sprintf("claude-m%d", m), false, 1)
	}
	s.reportUsage(bg)
	if c := stub.takeCalls(); len(c) != 2 || len(c[0].entries)+len(c[1].entries) != 600 || s.runs[big].Acked != s.runs[big].Seq {
		t.Fatalf("a run of 600 entries: %d calls", len(c))
	}
}

func TestRetention(t *testing.T) {
	logs := captureLog(t)
	stub := &holoStub{grants: map[string]func() (int, string){holoEndpointX: grantsOf(200, workerID(1), workerID(2), workerID(5))},
		usage: func(_ string, es []usageEntry) (int, string) {
			for _, e := range es {
				if e.WorkerID == workerID(2) {
					return 503, ""
				}
			}
			return 200, fmt.Sprintf(`{"refused":[{"workerId":%q,"reason":"unknown"}]}`, workerID(5))
		}}
	s := holoServe(t, stub)
	now := serveNow
	s.now = func() time.Time { return now }
	meteredRun(s, workerID(1), claudeKeyID, "claude-opus-5-5", false, 1) // ended, acknowledged
	meteredRun(s, workerID(3), claudeKeyID, "claude-opus-5-5", false, 1) // valid, not ended
	meteredRun(s, workerID(5), claudeKeyID, "claude-opus-5-5", false, 1) // ended, refused
	s.mu.Lock()
	s.runs[workerID(4)] = &run{KeyID: "gone", EndpointID: "6f1d2a7b-0d4f-4c0b-9a57-8a53e00100ff", Expires: serveNow.Add(time.Hour).Unix(),
		LastAt: serveNow, Seq: 1} // its endpoint left server.json
	s.runs[workerID(6)] = &run{KeyID: claudeKeyID, Expires: serveNow.Add(-time.Second).Unix(), LastAt: serveNow} // expired, no holo
	s.runs[workerID(1)].inflight = 1                                                                             // nothing goes while a request is in flight
	s.mu.Unlock()
	s.readGrants(bg)
	s.reportUsage(bg)
	meteredRun(s, workerID(2), "claude-2", "claude-opus-5-5", false, 1) // ended, holo unreachable for it
	s.reportUsage(bg)

	has := func(n int) bool { _, ok := s.runs[workerID(n)]; return ok }
	s.retain()
	if has(4) || !has(1) || !has(2) || !has(3) || !has(5) || !has(6) {
		t.Fatalf("at once only the run of a removed endpoint goes: %v", s.runs)
	}
	now = serveNow.Add(ackedKeep)
	s.retain()
	if !has(1) || has(5) || has(6) || !has(2) || !has(3) {
		t.Fatalf("10 minutes on: acknowledged or refused ended runs go, in flight and unacknowledged stay: %v", s.runs)
	}
	s.runs[workerID(1)].inflight = 0
	s.retain()
	if has(1) {
		t.Fatal("an acknowledged ended run goes once nothing is in flight")
	}
	now = serveNow.Add(time.Duration(s.cfg.UsageKeepDays) * 24 * time.Hour)
	s.retain()
	if has(2) || has(3) {
		t.Fatalf("after usageKeepDays an unacknowledged run goes: %v", s.runs)
	}
	if n := s.metrics.get("vibemon_usage_dropped_runs_total"); n != 2 || !strings.Contains(logs.String(), "dropped: worker "+workerID(2)) {
		t.Fatalf("dropped %v:\n%s", n, logs)
	}
}

// Before the listener admits, one grants read per endpoint: an ended run is refused from the first
// request even with runs.json lost. A holo that does not answer holds the start for the bound only.
func TestFirstGrantsBeforeAdmission(t *testing.T) {
	stub := &holoStub{grants: map[string]func() (int, string){holoEndpointX: grantsOf(200, testWorker), holoEndpointY: grantsOf(200)}}
	s := holoServe(t, stub)
	s.firstGrants(10 * time.Second)
	if w := call(s, "POST", "/v1/messages", claudeToken(), nil); w.Code != 401 || !strings.Contains(w.Body.String(), "ended") {
		t.Fatalf("the first request of an ended run: %d %s", w.Code, w.Body)
	}

	logs := captureLog(t)
	hang := make(chan struct{})
	hs := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hang }))
	defer hs.Close()
	defer close(hang) // before Close, which waits for the handler
	s = holoServe(t, &holoStub{})
	for _, h := range s.cfg.holos {
		h.URL = hs.URL
	}
	done := make(chan struct{})
	go func() { s.firstGrants(50 * time.Millisecond); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a hanging holo must hold the start for the bound only")
	}
	if !strings.Contains(logs.String(), "admitting with the last stored list") {
		t.Fatalf("the start without grants is logged:\n%s", logs)
	}
}
