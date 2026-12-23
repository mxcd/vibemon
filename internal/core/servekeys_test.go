package core

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// keyAdmission admits the keys of users: "vmk_ada" (an admin, every account), "vmk_bob" (b@x.io
// only), "vmk_read" (no inference) and "vmk_dead" (refused), beside the tests' lease tokens
// (withLeases); usableReads counts the lookups.
func keyAdmission(usableReads *atomic.Int32, bobAccounts map[string]bool) *KeyAdmission {
	return withLeases(&KeyAdmission{
		LooksLikeKey: func(text string) bool { return strings.HasPrefix(text, "vmk_") },
		Resolve: func(_ context.Context, text string) (KeyGrant, error) {
			switch text {
			case "vmk_ada":
				return KeyGrant{UserID: "user-ada", KeyID: "key-ada"}, nil
			case "vmk_bob":
				return KeyGrant{UserID: "user-bob", KeyID: "key-bob"}, nil
			case "vmk_read":
				return KeyGrant{}, ErrKeyNotForInference
			}
			return KeyGrant{}, ErrKeyRefused
		},
		Usable: func(_ context.Context, userID string) (map[string]bool, error) {
			usableReads.Add(1)
			if userID == "user-ada" || userID == "user-lease" {
				return nil, nil
			}
			return bobAccounts, nil
		},
	}, time.Now)
}

func sendWithKey(s *server, key, session string) *httptest.ResponseRecorder {
	return call(s, "POST", "/v1/messages", "", func(r *http.Request) {
		r.Header.Set("X-Api-Key", key)
		if session != "" {
			r.Header.Set("X-Claude-Code-Session-Id", session)
		}
	})
}

// A user's key sends on the user's accounts only, its sessions keep their accounts, and the key never
// goes upstream; an admin's key uses the whole order.
func TestServeKeysSendOnTheUsersAccounts(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, map[string]bool{"u-b@x.io": true})
	for _, session := range []string{"s1", "s2", "s1", ""} {
		if w := sendWithKey(s, "vmk_bob", session); w.Code != 200 {
			t.Fatalf("bob's key, session %q: %d %s", session, w.Code, w.Body)
		}
	}
	if w := sendWithKey(s, "vmk_ada", "s1"); w.Code != 200 {
		t.Fatalf("ada's key: %d %s", w.Code, w.Body)
	}
	var got []string
	for _, r := range stub.requests() {
		got = append(got, credOf(r))
		if strings.HasPrefix(r.Header.Get("X-Api-Key"), "vmk_") || strings.Contains(r.Header.Get("Authorization"), "vmk_") {
			t.Fatal("a user's key went upstream")
		}
	}
	if strings.Join(got, " ") != "tok-b@x.io tok-b@x.io tok-b@x.io tok-b@x.io tok-a@x.io" {
		t.Fatalf("credentials upstream: %v", got)
	}
	runs := (&Serve{server: s}).Runs()
	sessions := 0
	for _, r := range runs {
		if r.UserID == "user-bob" {
			sessions++
			if r.APIKeyID != "key-bob" || r.Account != "u-b@x.io" || r.InFlight != 0 {
				t.Errorf("bob's run: %+v", r)
			}
		}
	}
	if sessions != 3 {
		t.Fatalf("bob's key ran %d sessions, want s1, s2 and default: %+v", sessions, runs)
	}
	if reads.Load() > 2 {
		t.Errorf("the usable accounts were read %d times within their cache", reads.Load())
	}
}

// A limit moves a key's run only within the user's accounts; with none left (b is benched by the
// limit) the request is refused with the time one comes back, never sent on an account the user may
// not use.
func TestServeKeysStayOnTheUsersAccountsWhenLimited(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io", "c@x.io"), ordered(nil, "a@x.io", "b@x.io", "c@x.io"),
		map[string]http.HandlerFunc{"tok-b@x.io": limit429})
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, map[string]bool{"u-b@x.io": true, "u-c@x.io": true})
	if w := sendWithKey(s, "vmk_bob", "s1"); w.Code != 200 {
		t.Fatalf("after the limit: %d %s", w.Code, w.Body)
	}
	var got []string
	for _, r := range stub.requests() {
		got = append(got, credOf(r))
	}
	if strings.Join(got, " ") != "tok-b@x.io tok-c@x.io" {
		t.Fatalf("credentials upstream: %v", got)
	}
	s.keys = keyAdmission(&reads, map[string]bool{"u-b@x.io": true})
	s.usable = map[string]usableAccounts{}
	if w := sendWithKey(s, "vmk_bob", "s2"); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "comes back") {
		t.Fatalf("with every usable account limited: %d %s", w.Code, w.Body)
	}
	if n := len(stub.requests()); n != 2 {
		t.Fatalf("%d requests upstream, want the first two only", n)
	}
}

// Refusals: a refused key is 401, a key without inference 403, both in the harness's error shape; a
// failing lookup of the usable accounts sends nothing.
func TestServeKeyRefusals(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io"), ordered(nil, "a@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, nil)
	for key, want := range map[string]int{"vmk_dead": 401, "vmk_read": 403} {
		w := sendWithKey(s, key, "")
		if w.Code != want || !strings.Contains(w.Body.String(), `"type":"error"`) {
			t.Errorf("%s: %d %s", key, w.Code, w.Body)
		}
	}
	usable := s.keys.Usable
	s.keys.Usable = func(context.Context, string) (map[string]bool, error) { return nil, errors.New("database down") }
	if w := sendWithKey(s, "vmk_bob", "s9"); w.Code < 500 {
		t.Errorf("an unreadable share list: %d %s", w.Code, w.Body)
	}
	if n := len(stub.requests()); n != 0 {
		t.Fatalf("%d requests went upstream", n)
	}
	// A lease token passes beside the keys.
	s.keys.Usable = usable
	if w := send(s, kindClaude, 1); w.Code != 200 {
		t.Fatalf("a lease token with keys admitted: %d %s", w.Code, w.Body)
	}
}

// Review round 1, finding 19: one key runs at most keyRuns sessions at once, as server.json sets it.
func TestServeKeysBoundTheirRuns(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io"), ordered(nil, "a@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, nil)
	for i := range s.cfg.KeyRuns {
		if w := sendWithKey(s, "vmk_ada", fmt.Sprintf("session-%d", i)); w.Code != 200 {
			t.Fatalf("session %d: %d", i, w.Code)
		}
	}
	if w := sendWithKey(s, "vmk_ada", "one-too-many"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("one session above the bound: %d %s", w.Code, w.Body)
	}
	if w := sendWithKey(s, "vmk_ada", "session-3"); w.Code != 200 {
		t.Fatalf("a running session goes on: %d", w.Code)
	}
}

// Finding 20: ForgetUsable makes the next request ask which accounts the user may use.
func TestForgetUsableAsksAgain(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, map[string]bool{"u-b@x.io": true})
	sendWithKey(s, "vmk_bob", "s1")
	sendWithKey(s, "vmk_bob", "s1")
	if reads.Load() != 1 {
		t.Fatalf("read %d times within the cache", reads.Load())
	}
	(&Serve{server: s}).ForgetUsable()
	sendWithKey(s, "vmk_bob", "s1")
	if reads.Load() != 2 {
		t.Fatalf("after ForgetUsable: read %d times", reads.Load())
	}
}

// Review round 2, I: a lookup that began before ForgetUsable is not cached, so the request after the
// change asks again; and a run that went idle counts against the key's bound when it comes back.
func TestUsableLookupsOfAnOlderGenerationAreNotCached(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, map[string]bool{"u-b@x.io": true})
	usable := s.keys.Usable
	s.keys.Usable = func(ctx context.Context, userID string) (map[string]bool, error) {
		accounts, err := usable(ctx, userID)
		(&Serve{server: s}).ForgetUsable() // a share changes while this lookup runs
		return accounts, err
	}
	sendWithKey(s, "vmk_bob", "s1")
	sendWithKey(s, "vmk_bob", "s1")
	if reads.Load() != 2 {
		t.Fatalf("a lookup older than the change was cached: %d reads", reads.Load())
	}
}

func TestServeKeysBoundCountsARunComingBack(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io"), ordered(nil, "a@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, nil)
	sendWithKey(s, "vmk_ada", "old")
	s.mu.Lock()
	for _, r := range s.runs {
		r.LastAt = time.Now().Add(-2 * runIdle) // gone idle
	}
	s.mu.Unlock()
	for i := range s.cfg.KeyRuns {
		if w := sendWithKey(s, "vmk_ada", fmt.Sprintf("new-%d", i)); w.Code != 200 {
			t.Fatalf("session %d: %d", i, w.Code)
		}
	}
	if w := sendWithKey(s, "vmk_ada", "old"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("an idle run coming back above the bound: %d", w.Code)
	}
}

// slowBody sends a key's request to addr whose body stops after its first byte (the headers promise
// 1000), as a client holding a slot would.
func slowBody(t *testing.T, addr, key, session string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	fmt.Fprintf(conn, "POST /v1/messages HTTP/1.1\r\nHost: %s\r\nX-Api-Key: %s\r\nX-Claude-Code-Session-Id: %s\r\n"+
		"Content-Type: application/json\r\nContent-Length: 1000\r\n\r\n{", addr, key, session)
	return conn
}

// postWithKey sends a whole body over the network, as Claude Code does.
func postWithKey(t *testing.T, base, key, session string) (int, string) {
	t.Helper()
	return postBodyWithKey(t, base, key, session, `{"model":"claude-x"}`)
}

func postBodyWithKey(t *testing.T, base, key, session, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", base+"/v1/messages", strings.NewReader(body))
	req.Header.Set("X-Api-Key", key)
	req.Header.Set("X-Claude-Code-Session-Id", session)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func (s *server) inflightOfUser(userID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.userInflight[userID]
}

// Review round 7: a user's and a key's bounds answer like run-busy, as throttles each harness retries
// (codex's rate_limit_exceeded, no unified header for Claude Code), and make no run.
func TestServeKeyBoundsAnswerAsThrottles(t *testing.T) {
	for _, harness := range []string{kindClaude, kindCodex} {
		for reason, fill := range map[string]func(s *server){
			"user-busy": func(s *server) { s.userInflight["user-bob"] = s.cfg.UserInflight },
			"key-runs": func(s *server) {
				for i := range s.cfg.KeyRuns {
					s.runs[keyWorker("key-bob", fmt.Sprint(i))] = &run{UserID: "user-bob", APIKeyID: "key-bob",
						LastAt: time.Now(), Expires: time.Now().Add(keyRunIdle).Unix()}
				}
			},
		} {
			s, stub := proxyServe(t, claudeLogins("a@x.io"), ordered(nil, "a@x.io"), nil)
			var reads atomic.Int32
			s.keys = keyAdmission(&reads, nil)
			fill(s)
			runs := len(s.runs)
			path := "/v1/messages"
			if harness == kindCodex {
				path = "/backend-api/codex/responses"
			}
			w := call(s, "POST", path, "", func(r *http.Request) { r.Header.Set("X-Api-Key", "vmk_bob") })
			var body struct {
				Error struct{ Code string }
			}
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			switch {
			case w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "1":
				t.Errorf("%s %s: %d, Retry-After %q", harness, reason, w.Code, w.Header().Get("Retry-After"))
			case harness == kindCodex && body.Error.Code != "rate_limit_exceeded":
				t.Errorf("%s %s: %s", harness, reason, w.Body)
			case harness == kindClaude && w.Header().Get("Anthropic-Ratelimit-Unified-Status") != "":
				t.Errorf("%s %s carries a unified header", harness, reason)
			case len(s.runs) != runs || len(stub.requests()) != 0:
				t.Errorf("%s %s: %d runs (had %d), %d requests upstream", harness, reason, len(s.runs), runs, len(stub.requests()))
			}
			if got := s.metrics.get("vibemon_proxy_refused_total", "harness", harness, "reason", reason); got != 1 {
				t.Errorf("%s %s: refused counter %v", harness, reason, got)
			}
		}
	}
}

// Review round 7, finding 1: one user's keys hold at most userInflight of the server's slots, however
// long their bodies take, so another user's request is still served; once they end, the user sends
// again.
func TestServeKeysBoundWhatAUserHasInFlight(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, map[string]bool{"u-b@x.io": true})
	s.cfg.MaxInflight, s.cfg.UserInflight = 3, 2
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close) // after the slow connections' own cleanups: Close waits for their handlers
	addr := strings.TrimPrefix(srv.URL, "http://")

	slow := []net.Conn{slowBody(t, addr, "vmk_bob", "slow-1"), slowBody(t, addr, "vmk_bob", "slow-2")}
	waitFor(t, func() bool { return s.inflightOfUser("user-bob") == 2 })
	if status, body := postWithKey(t, srv.URL, "vmk_bob", "s3"); status != http.StatusTooManyRequests || !strings.Contains(body, "this user") {
		t.Fatalf("bob's third request with two in flight: %d %s", status, body)
	}
	if got := s.metrics.get("vibemon_proxy_refused_total", "harness", kindClaude, "reason", "user-busy"); got != 1 {
		t.Errorf("user-busy refusals: %v", got)
	}
	if status, body := postWithKey(t, srv.URL, "vmk_ada", "s1"); status != http.StatusOK {
		t.Fatalf("ada's request beside bob's held slots: %d %s", status, body)
	}
	if n := len(stub.requests()); n != 1 {
		t.Fatalf("%d requests upstream, want ada's only", n)
	}
	for _, conn := range slow {
		conn.Close()
	}
	waitFor(t, func() bool { return s.inflightOfUser("user-bob") == 0 && s.inflight.Load() == 0 })
	if status, body := postWithKey(t, srv.URL, "vmk_bob", "s3"); status != http.StatusOK {
		t.Fatalf("bob once his bodies ended: %d %s", status, body)
	}
}

// Review round 7, finding 1: a body that stalls is cut bodySeconds after its headers with 408, and its
// slots come back; a body that arrived in time lifts the deadline, so an answer that streams for
// longer than it is not cut, and neither is one to a request without a body.
func TestServeCutsAStalledBodyNotALongAnswer(t *testing.T) {
	const wait = 300 * time.Millisecond
	streams := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: first\n\n")
		http.NewResponseController(w).Flush()
		time.Sleep(4 * wait)
		io.WriteString(w, "event: last\n\n")
	}
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"),
		map[string]http.HandlerFunc{"tok-b@x.io": streams})
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, map[string]bool{"u-b@x.io": true})
	s.bodyWait = wait
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close) // after the slow connections' own cleanups: Close waits for their handlers
	addr := strings.TrimPrefix(srv.URL, "http://")

	conn := slowBody(t, addr, "vmk_bob", "slow")
	sent := time.Now()
	conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer to a stalled body: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusRequestTimeout || !strings.Contains(string(raw), "in time") {
		t.Fatalf("a stalled body: %d %s", resp.StatusCode, raw)
	}
	// sent is taken once the headers are out, so the server's clock can start a little before it:
	// a cut a few milliseconds short of wait is the deadline, not an early one.
	if took := time.Since(sent); took < wait-20*time.Millisecond {
		t.Errorf("cut after %s, before the deadline of %s", took, wait)
	}
	waitFor(t, func() bool { return s.inflightOfUser("user-bob") == 0 && s.inflight.Load() == 0 })
	if n := len(stub.requests()); n != 0 {
		t.Fatalf("%d requests upstream for a body that never arrived", n)
	}

	for name, sent := range map[string]string{"a body": `{"model":"claude-x"}`, "no body": ""} {
		status, body := postBodyWithKey(t, srv.URL, "vmk_bob", "stream", sent)
		if status != http.StatusOK || !strings.Contains(body, "event: last") {
			t.Errorf("an answer streaming past the deadline, %s: %d %q", name, status, body)
		}
	}
}

// Review round 7, finding 1: a user without a usable account is answered before the body is read.
func TestServeKeysAnswerAUserWithoutAccountsBeforeTheBody(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io"), ordered(nil, "a@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, map[string]bool{})
	body := &watchedBody{Reader: strings.NewReader(`{}`)}
	w := call(s, "POST", "/v1/messages", "", func(r *http.Request) {
		r.Header.Set("X-Api-Key", "vmk_bob")
		r.Body = body
	})
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "no account") {
		t.Fatalf("a user without accounts: %d %s", w.Code, w.Body)
	}
	if body.read.Load() {
		t.Error("the body was read for a user without accounts")
	}
	if n := len(stub.requests()); n != 0 {
		t.Fatalf("%d requests upstream", n)
	}
}

// watchedBody records whether anything read it.
type watchedBody struct {
	io.Reader
	read atomic.Bool
}

func (b *watchedBody) Read(p []byte) (int, error) {
	b.read.Store(true)
	return b.Reader.Read(p)
}

func (b *watchedBody) Close() error { return nil }
