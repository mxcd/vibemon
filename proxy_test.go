package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// proxyTo starts the auth proxy in front of upstream with read as its token source, so no test
// touches the real keychain.
func proxyTo(t *testing.T, upstream http.HandlerFunc, read func() (proxyCreds, error), moveOn moveOnFunc) string {
	t.Helper()
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	p := httptest.NewServer(newAuthProxy(u, read, proxyHooks{moveOn: moveOn}, nil))
	t.Cleanup(p.Close)
	return p.URL
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

func TestProxyInjectsActiveToken(t *testing.T) {
	logs := captureLog(t)
	var got *http.Request
	var body string
	base := proxyTo(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got, body = r, string(b)
	}, func() (proxyCreds, error) { return proxyCreds{token: "tok-active", email: "a@x.io"}, nil }, nil)

	req, _ := http.NewRequest("POST", base+"/v1/messages?beta=true", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Authorization", "Bearer tok-memoized")
	req.Header.Set("X-Api-Key", "sk-ant-api-x")
	req.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if a := got.Header.Get("Authorization"); a != "Bearer tok-active" {
		t.Errorf("Authorization upstream = %q, want the active token", a)
	}
	if got.Header.Get("X-Api-Key") != "" {
		t.Error("x-api-key must be dropped: it outranks the bearer")
	}
	if b := got.Header.Get("Anthropic-Beta"); b != "oauth-2025-04-20" {
		t.Errorf("anthropic-beta = %q, want it as sent", b)
	}
	if got.URL.Path != "/v1/messages" || got.URL.RawQuery != "beta=true" || body != `{"model":"m"}` {
		t.Errorf("path, query or body changed: %s?%s %s", got.URL.Path, got.URL.RawQuery, body)
	}
	if !strings.Contains(logs.String(), "POST /v1/messages 200 as a@x.io") {
		t.Errorf("log line missing: %q", logs.String())
	}
	if strings.Contains(logs.String(), "tok-") {
		t.Error("a token reached the log")
	}
}

func TestProxyStreamsIncrementally(t *testing.T) {
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	base := proxyTo(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, "data: two\n\n")
	}, func() (proxyCreds, error) { return proxyCreds{token: "t"}, nil }, nil)

	resp, err := http.Get(base + "/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q", ct)
	}
	first := make(chan string, 1)
	br := bufio.NewReader(resp.Body)
	go func() {
		line, _ := br.ReadString('\n')
		first <- line
	}()
	select {
	case line := <-first:
		if line != "data: one\n" {
			t.Fatalf("first line = %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the first event was held back until the stream ended: the proxy buffers")
	}
	unblock()
	rest, _ := io.ReadAll(br)
	if string(rest) != "\ndata: two\n\n" {
		t.Errorf("rest of stream = %q", rest)
	}
}

func TestProxy401RereadsKeychain(t *testing.T) {
	reads, calls := 0, 0
	var seen []string
	base := proxyTo(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		seen = append(seen, r.Header.Get("Authorization"))
		if calls == 1 {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}, func() (proxyCreds, error) {
		reads++
		return proxyCreds{token: fmt.Sprintf("tok-%d", reads)}, nil
	}, nil)

	for range 3 {
		resp, err := http.Get(base + "/v1/messages")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if reads != 2 {
		t.Errorf("keychain reads = %d, want 2: one at start, one after the 401, then the cache", reads)
	}
	want := []string{"Bearer tok-1", "Bearer tok-2", "Bearer tok-2"}
	if strings.Join(seen, ",") != strings.Join(want, ",") {
		t.Errorf("tokens upstream = %v, want %v", seen, want)
	}
}

func TestProxyFallsBackToClientCredentials(t *testing.T) {
	logs := captureLog(t)
	var auth string
	base := proxyTo(t, func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
	}, func() (proxyCreds, error) { return proxyCreds{}, errors.New("keychain locked") }, nil)

	req, _ := http.NewRequest("POST", base+"/v1/messages", nil)
	req.Header.Set("Authorization", "Bearer tok-own")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || auth != "Bearer tok-own" {
		t.Errorf("status %d, Authorization upstream %q: a failed read must not fail the request", resp.StatusCode, auth)
	}
	if !strings.Contains(logs.String(), "client's own credentials (keychain locked)") {
		t.Errorf("the fallback was not logged: %q", logs.String())
	}
}

func TestProxyRefusesForeignHost(t *testing.T) {
	called := false
	base := proxyTo(t, func(http.ResponseWriter, *http.Request) { called = true },
		func() (proxyCreds, error) { return proxyCreds{token: "t"}, nil }, nil)
	req, _ := http.NewRequest("GET", base+"/v1/models", nil)
	req.Host = "evil.example:6661"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || called {
		t.Errorf("a DNS-rebound Host must never reach upstream with the token (status %d)", resp.StatusCode)
	}
}

// limitedAccounts is an upstream on which the refused tokens (tok-a when none are named) have hit
// their weekly limit, refused the way the real 429 of 31.10.2026 was, while every other token is
// answered with the request body it carried.
func limitedAccounts(t *testing.T, reset time.Time, refused ...string) (http.HandlerFunc, func() []string) {
	t.Helper()
	if len(refused) == 0 {
		refused = []string{"tok-a"}
	}
	var mu sync.Mutex
	var seen []string
	return func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			mu.Lock()
			seen = append(seen, tok+":"+string(b))
			mu.Unlock()
			if slices.Contains(refused, tok) {
				h := w.Header()
				h.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
				h.Set("Anthropic-Ratelimit-Unified-Reset", fmt.Sprint(reset.Unix()))
				h.Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day")
				h.Set("Anthropic-Ratelimit-Unified-Overage-Status", "rejected")
				h.Set("Anthropic-Ratelimit-Unified-Overage-Disabled-Reason", "org_level_disabled")
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"limit"}}`)
				return
			}
			w.Write(b)
		}, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), seen...)
		}
}

// switcher is the active account and a moveOn that behaves like moveOffLimit: a limit on the active
// account moves it to the next one in the chain, a limit on one moved off already changes nothing.
type switcher struct {
	mu     sync.Mutex
	active proxyCreds
	chain  []proxyCreds // the accounts after the active one, in order
	calls  int
	moved  []string // the accounts moved off, in order
	until  time.Time
	reason string
	err    error // what moveOn answers instead of switching
}

func (s *switcher) read() (proxyCreds, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active, nil
}

func (s *switcher) moveOn(limited proxyCreds, _ []proxyCreds, until time.Time, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.until, s.reason = until, reason
	switch {
	case s.err != nil:
		return s.err
	case limited.token != s.active.token:
		return nil // moved off already
	case len(s.chain) == 0:
		return errNoClaudeAccount
	}
	s.moved = append(s.moved, limited.uuid)
	s.active, s.chain = s.chain[0], s.chain[1:]
	return nil
}

func account(name string) proxyCreds {
	return proxyCreds{token: "tok-" + name, email: name + "@x.io", uuid: name}
}

func onA() *switcher {
	return &switcher{active: account("a"), chain: []proxyCreds{account("b"), account("c")}}
}

func postMessages(t *testing.T, base, body string) (*http.Response, string) {
	t.Helper()
	resp, err := http.Post(base+"/v1/messages", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, _ := io.ReadAll(resp.Body)
	return resp, string(got)
}

func TestProxyLimitSwitchesAndSendsAgain(t *testing.T) {
	logs := captureLog(t)
	reset := time.Now().Add(3 * 24 * time.Hour).Truncate(time.Second)
	upstream, seen := limitedAccounts(t, reset)
	s := onA()
	base := proxyTo(t, upstream, s.read, s.moveOn)

	resp, got := postMessages(t, base, `{"model":"m"}`)
	if resp.StatusCode != 200 || got != `{"model":"m"}` {
		t.Fatalf("the session must get b's answer, not the 429: %d %s", resp.StatusCode, got)
	}
	if want := []string{`tok-a:{"model":"m"}`, `tok-b:{"model":"m"}`}; strings.Join(seen(), " ") != strings.Join(want, " ") {
		t.Errorf("upstream saw %v, want %v", seen(), want)
	}
	if len(s.moved) != 1 || !s.until.Equal(reset.Add(2*time.Minute)) || s.reason != "weekly limit" {
		t.Errorf("moveOn: %d calls, until %v, reason %q", s.calls, s.until, s.reason)
	}
	if !strings.Contains(logs.String(), "200 as b@x.io (a@x.io: weekly limit, benched until") || !strings.Contains(logs.String(), "sent again") {
		t.Errorf("log: %q", logs.String())
	}
	// The next request goes straight out on b.
	postMessages(t, base, `{"n":2}`)
	if last := seen()[len(seen())-1]; last != `tok-b:{"n":2}` || len(s.moved) != 1 {
		t.Errorf("after the switch: %s, moved %v", last, s.moved)
	}
}

// A 429 the rate limiter did not refuse the account with (a throttle, or anything without status
// rejected) is Claude Code's to retry; no account moves.
func TestProxyThrottlePassesThrough(t *testing.T) {
	for name, status := range map[string]string{"no limiter headers": "", "allowed": "allowed", "warning": "allowed_warning"} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			s := onA()
			base := proxyTo(t, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if status != "" {
					w.Header().Set("Anthropic-Ratelimit-Unified-Status", status)
				}
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`)
			}, s.read, s.moveOn)
			resp, got := postMessages(t, base, `{}`)
			if resp.StatusCode != 429 || !strings.Contains(got, "slow down") || resp.Header.Get("Retry-After") != "3" {
				t.Errorf("the throttle must reach the session as sent: %d %s", resp.StatusCode, got)
			}
			if calls != 1 || s.calls != 0 {
				t.Errorf("upstream calls %d, moveOn calls %d: a throttle must not switch or resend", calls, s.calls)
			}
		})
	}
}

func TestProxyLimitWithNoAccountLeftPassesThe429(t *testing.T) {
	logs := captureLog(t)
	reset := time.Now().Add(time.Hour)
	upstream, seen := limitedAccounts(t, reset)
	s := onA()
	s.err = errNoClaudeAccount
	base := proxyTo(t, upstream, s.read, s.moveOn)

	resp, got := postMessages(t, base, `{}`)
	if resp.StatusCode != 429 || !strings.Contains(got, "rate_limit_error") ||
		resp.Header.Get("Anthropic-Ratelimit-Unified-Status") != "rejected" ||
		resp.Header.Get("Anthropic-Ratelimit-Unified-Reset") != fmt.Sprint(reset.Unix()) {
		t.Errorf("the original 429 must reach the session, headers and all: %d %s %v", resp.StatusCode, got, resp.Header)
	}
	if len(seen()) != 1 || s.calls != 1 {
		t.Errorf("upstream %v, moveOn calls %d", seen(), s.calls)
	}
	if !strings.Contains(logs.String(), "429 as a@x.io") || !strings.Contains(logs.String(), errNoClaudeAccount.Error()) {
		t.Errorf("log: %q", logs.String())
	}
}

// Requests refused together all carry a: the first moves off it, the others only pick up b. One
// switch, never a walk down the order.
func TestProxyConcurrentLimitsSwitchOnce(t *testing.T) {
	const n = 4
	var arrived sync.WaitGroup
	arrived.Add(n)
	limited, _ := limitedAccounts(t, time.Now().Add(time.Hour))
	s := onA()
	base := proxyTo(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer tok-a" {
			arrived.Done()
			arrived.Wait() // answer none of them before all of them went out on a
		}
		limited(w, r)
	}, s.read, s.moveOn)

	var wg sync.WaitGroup
	statuses := make(chan int, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, got := postMessages(t, base, fmt.Sprintf(`{"i":%d}`, i))
			if got != fmt.Sprintf(`{"i":%d}`, i) {
				t.Errorf("request %d got %s", i, got)
			}
			statuses <- resp.StatusCode
		}()
	}
	wg.Wait()
	close(statuses)
	for st := range statuses {
		if st != 200 {
			t.Errorf("status %d, want every request answered on b", st)
		}
	}
	if len(s.moved) != 1 {
		t.Errorf("switched %d times (%v), want once", len(s.moved), s.moved)
	}
}

// The account switched to can be refused too (parked numbers are up to 20 minutes old): the request
// moves on again, each refused account once, until one answers.
func TestProxyLimitMovesOnUntilAnAccountAnswers(t *testing.T) {
	upstream, seen := limitedAccounts(t, time.Now().Add(time.Hour), "tok-a", "tok-b")
	s := onA()
	base := proxyTo(t, upstream, s.read, s.moveOn)

	resp, got := postMessages(t, base, `{"m":1}`)
	if resp.StatusCode != 200 || got != `{"m":1}` {
		t.Fatalf("the session must get c's answer: %d %s", resp.StatusCode, got)
	}
	if want := `tok-a:{"m":1} tok-b:{"m":1} tok-c:{"m":1}`; strings.Join(seen(), " ") != want {
		t.Errorf("upstream saw %v", seen())
	}
	if strings.Join(s.moved, " ") != "a b" {
		t.Errorf("moved off %v, want a then b", s.moved)
	}

	// All three refused: three passes, then the last 429 goes back, and nothing loops.
	upstream, seen = limitedAccounts(t, time.Now().Add(time.Hour), "tok-a", "tok-b", "tok-c")
	s = onA()
	base = proxyTo(t, upstream, s.read, s.moveOn)
	if resp, _ := postMessages(t, base, `{}`); resp.StatusCode != 429 || len(seen()) != 3 || strings.Join(s.moved, " ") != "a b" {
		t.Errorf("status %d, upstream %v, moved %v", resp.StatusCode, seen(), s.moved)
	}
}

// A read can pair the keychain's new token with the identity of the account before (b's token, a's
// uuid). b is refused and the switch goes to a: inside the proxy only the token says that is another
// account, so the request goes out again on a instead of passing b's 429 on.
func TestProxyKeysAccountsByToken(t *testing.T) {
	upstream, seen := limitedAccounts(t, time.Now().Add(time.Hour), "tok-b")
	s := &switcher{active: proxyCreds{token: "tok-b", email: "a@x.io", uuid: "a"}, chain: []proxyCreds{account("a")}}
	base := proxyTo(t, upstream, s.read, s.moveOn)
	if resp, got := postMessages(t, base, `{"m":1}`); resp.StatusCode != 200 || got != `{"m":1}` || len(seen()) != 2 {
		t.Errorf("status %d %s, upstream %v", resp.StatusCode, got, seen())
	}
}

// The real path on the sandbox's files: activeCreds, moveOnLimit, switchTo. a and b are both
// refused; both end up benched and the session gets c's answer.
func TestProxyLimitOnTheSandboxBenchesEveryRefusedAccount(t *testing.T) {
	_, _, _, v := switchFixture(t)
	later := time.Now().Add(24 * time.Hour).UnixMilli()
	v["uuid-b"].OAuth.ExpiresAt = later
	v["uuid-c"] = &Account{UUID: "uuid-c", Email: "c@x.io", OAuth: OAuth{AccessToken: "C-ACCESS", ExpiresAt: later},
		OAuthAccount: json.RawMessage(`{"accountUuid":"uuid-c","emailAddress":"c@x.io"}`)}
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if err := savePrefs(prefs{Order: []string{"uuid-a", "uuid-b", "uuid-c"}}); err != nil {
		t.Fatal(err)
	}
	upstream, seen := limitedAccounts(t, time.Now().Add(5*time.Hour), "OLD-ACCESS", "B-ACCESS")
	base := proxyTo(t, upstream, activeCreds, moveOnLimit)

	resp, got := postMessages(t, base, `{"m":1}`)
	if resp.StatusCode != 200 || got != `{"m":1}` || len(seen()) != 3 {
		t.Fatalf("status %d %s, upstream %v", resp.StatusCode, got, seen())
	}
	st := readFleet()
	for _, k := range []string{"uuid-a", "uuid-b"} {
		if _, ok := st.benched(k); !ok {
			t.Errorf("%s must be benched", k)
		}
	}
	if c, _ := activeCreds(); c.token != "C-ACCESS" {
		t.Errorf("Claude Code must end on c: %+v", c)
	}
}

// switchDuringRead is a store whose next read of Claude Code's credentials is followed at once by
// during, a switch landing between that read and the read of ~/.claude.json after it.
type switchDuringRead struct {
	secretStore
	during func()
}

func (s *switchDuringRead) read(service string) (string, error) {
	out, err := s.secretStore.read(service)
	if f := s.during; service == ccService && f != nil {
		s.during = nil
		f()
	}
	return out, err
}

// A read that straddles a switch from a to b must not pair a's token with b's identity: a's limit
// would then bench b, for as long as a week.
func TestActiveCredsNeverMixesTwoAccounts(t *testing.T) {
	_, _, _, v := switchFixture(t)
	old := secrets
	secrets = &switchDuringRead{secretStore: old, during: func() {
		if err := switchTo(v, "uuid-b"); err != nil {
			t.Error(err)
		}
	}}
	t.Cleanup(func() { secrets = old })

	c, err := activeCreds()
	if err != nil || c.token != "B-ACCESS" || c.uuid != "uuid-b" {
		t.Errorf("want b's token with b's identity, got %+v, %v", c, err)
	}
}

// The monitor's side of a limit: the notice, the switch remembered as its own, a re-poll asked for,
// and m.mu free afterwards whatever happened.
func TestMonitorMoveOnLimit(t *testing.T) {
	_, _, _, v := switchFixture(t)
	v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(24 * time.Hour).UnixMilli()
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	m := &monitor{switched: make(chan struct{}, 1)}
	limited := proxyCreds{token: "OLD-ACCESS", email: "a@x.io", uuid: "uuid-a"}

	if err := m.moveOnLimit(limited, nil, time.Now().Add(-time.Hour), "weekly limit"); err != nil {
		t.Fatal(err)
	}
	if !m.mu.TryLock() {
		t.Fatal("m.mu is still held")
	}
	m.mu.Unlock()
	if l := readFleet().Login; l == nil || l.Account != "uuid-b" || l.ByHand || !strings.Contains(m.state.Notice, "switched to b@x.io") || len(m.switched) != 1 {
		t.Errorf("login %+v, notice %q, re-poll asked %d", l, m.state.Notice, len(m.switched))
	}

	// b is refused too and nothing is left: an error, a notice, and the lock free again.
	err := m.moveOnLimit(proxyCreds{token: "B-ACCESS", email: "b@x.io", uuid: "uuid-b"}, nil, time.Now().Add(time.Hour), "5h limit")
	if !errors.Is(err, errNoClaudeAccount) || !strings.Contains(m.state.Notice, "b@x.io hit its 5h limit") {
		t.Errorf("err %v, notice %q", err, m.state.Notice)
	}
	if !m.mu.TryLock() {
		t.Fatal("m.mu is still held after a failed move")
	}
	m.mu.Unlock()
}

// fakeTokens answers parked-account refreshes: B-REFRESH gets a fresh pair, anything else is a dead
// grant. No test may reach the real token endpoint.
func fakeTokens(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var grant map[string]string
		_ = json.NewDecoder(r.Body).Decode(&grant)
		if grant["refresh_token"] != "B-REFRESH" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"invalid_grant"}`)
			return
		}
		io.WriteString(w, `{"access_token":"B-FRESH","refresh_token":"B-REFRESH-2","expires_in":28800}`)
	}))
	t.Cleanup(srv.Close)
	old := tokenURL
	tokenURL = srv.URL
	t.Cleanup(func() { tokenURL = old })
}

// The whole move on the sandbox's files: a is benched, the order is walked past a benched account,
// one that needs a login and one whose refresh is refused, b's token about to expire is refreshed
// before it goes in, and the switch keeps every other key of Claude Code's credentials.
func TestMoveOffLimitSwitchesToTheFirstUsable(t *testing.T) {
	_, _, _, v := switchFixture(t)
	fakeTokens(t)
	later := time.Now().Add(24 * time.Hour).UnixMilli()
	v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(time.Minute).UnixMilli()
	v["uuid-c"] = &Account{UUID: "uuid-c", Email: "c@x.io", OAuth: OAuth{AccessToken: "C", RefreshToken: "C-DEAD", ExpiresAt: 1}}
	v["uuid-d"] = &Account{UUID: "uuid-d", Email: "d@x.io", OAuth: OAuth{AccessToken: "D", ExpiresAt: later}, NeedsReauth: true}
	v["uuid-f"] = &Account{UUID: "uuid-f", Email: "f@x.io", OAuth: OAuth{AccessToken: "F", ExpiresAt: later}}
	v["codex:e@x.io"] = &Account{UUID: "codex:e@x.io", Email: "e@x.io", Kind: kindCodex}
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if err := savePrefs(prefs{Order: []string{"uuid-f", "uuid-d", "uuid-c", "auto"}}); err != nil {
		t.Fatal(err)
	}
	benchAccount("uuid-f", time.Now().Add(time.Hour), "5h limit")
	until := time.Now().Add(72 * time.Hour).Truncate(time.Second)
	limited := proxyCreds{token: "OLD-ACCESS", email: "a@x.io", uuid: "uuid-a"}

	to, notice, err := moveOffLimit(limited, nil, until, "weekly limit")
	if err != nil || to == nil || to.UUID != "uuid-b" {
		t.Fatalf("want a switch to b, got %v, %v", to, err)
	}
	if !strings.Contains(notice, "a@x.io hit its weekly limit") || !strings.Contains(notice, "switched to b@x.io") {
		t.Errorf("notice: %q", notice)
	}
	if c, _ := activeCreds(); c.token != "B-FRESH" || c.uuid != "uuid-b" {
		t.Errorf("Claude Code must now hold b's refreshed token: %+v", c)
	}
	if st := readFleet(); !st.Bench["uuid-a"].Until.Equal(until) || st.Bench["uuid-a"].Reason != "weekly limit" {
		t.Errorf("a must be benched to its reset: %+v", st.Bench["uuid-a"])
	}
	blob, err := readCCBlob()
	if err != nil {
		t.Fatal(err)
	}
	var before map[string]json.RawMessage
	_ = json.Unmarshal([]byte(ccBlobFixture), &before)
	var want, got bytes.Buffer
	_ = json.Compact(&want, before["mcpOAuth"])
	_ = json.Compact(&got, blob["mcpOAuth"])
	if got.String() != want.String() {
		t.Error("the switch altered mcpOAuth")
	}
	stored, err := loadVault()
	if err != nil {
		t.Fatal(err)
	}
	if !stored["uuid-c"].NeedsReauth || stored["uuid-b"].OAuth.RefreshToken != "B-REFRESH-2" || stored["uuid-a"].OAuth.AccessToken != "OLD-ACCESS" {
		t.Errorf("vault after the move: c reauth %v, b refresh %q, a re-captured %q",
			stored["uuid-c"].NeedsReauth, stored["uuid-b"].OAuth.RefreshToken, stored["uuid-a"].OAuth.AccessToken)
	}

	// A request refused on a that arrives after the move (another process moved first) changes nothing.
	if to, notice, err := moveOffLimit(limited, nil, until, "weekly limit"); to != nil || notice != "" || err != nil {
		t.Errorf("a stale limit moved again: %v %q %v", to, notice, err)
	}
	if _, ok := readFleet().Bench["uuid-b"]; ok {
		t.Error("b was benched for a's limit")
	}

	// b runs out too, and nothing is left: the 429 goes back and Claude Code keeps b.
	to, notice, err = moveOffLimit(proxyCreds{token: "B-FRESH", email: "b@x.io", uuid: "uuid-b"}, nil, until, "5h limit")
	if !errors.Is(err, errNoClaudeAccount) || to != nil || !strings.Contains(notice, "b@x.io hit its 5h limit") {
		t.Errorf("want no account left, got %v %q %v", to, notice, err)
	}
	if c, _ := activeCreds(); c.token != "B-FRESH" {
		t.Errorf("a failed move must leave Claude Code as it was: %+v", c)
	}
}

// A refusal naming a reset already past (clock skew, or the window closed while the request was in
// flight) still benches the account into the future and moves off it; it once left the refused
// account first in the order, and the switch dereferenced a nil account.
func TestMoveOffLimitWithAResetAlreadyPast(t *testing.T) {
	_, _, _, v := switchFixture(t)
	v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(24 * time.Hour).UnixMilli()
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if err := savePrefs(prefs{Order: []string{"uuid-a", "uuid-b"}}); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(-time.Minute)
	to, _, err := moveOffLimit(proxyCreds{token: "OLD-ACCESS", email: "a@x.io", uuid: "uuid-a"}, nil, until, "weekly limit")
	if err != nil || to == nil || to.UUID != "uuid-b" {
		t.Fatalf("want a switch to b, got %v, %v", to, err)
	}
	if b, ok := readFleet().Bench["uuid-a"]; !ok || !b.Until.After(time.Now()) {
		t.Errorf("a's bench must end in the future: %+v", b)
	}
	if got := limitBench(until.Unix(), &http.Response{Header: http.Header{}}, time.Now()); !got.After(time.Now()) {
		t.Errorf("limitBench of a past reset = %v, want a time ahead", got)
	}
}

// The accounts a request was refused on before are not switched to again, even once their benches
// have run out, and a request refused on as many accounts as there are stops.
func TestMoveOffLimitSkipsWhatTheRequestWasRefusedOn(t *testing.T) {
	_, _, _, v := switchFixture(t)
	later := time.Now().Add(24 * time.Hour).UnixMilli()
	v["uuid-c"] = &Account{UUID: "uuid-c", Email: "c@x.io", OAuth: OAuth{AccessToken: "C-ACCESS", ExpiresAt: later},
		OAuthAccount: json.RawMessage(`{"accountUuid":"uuid-c","emailAddress":"c@x.io"}`)}
	if err := switchTo(v, "uuid-b"); err != nil { // a's live token is re-captured into the vault
		t.Fatal(err)
	}
	v["uuid-a"].OAuth.ExpiresAt = later // a is fine in every way but having refused this request
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if err := savePrefs(prefs{Order: []string{"uuid-a", "uuid-b", "uuid-c"}}); err != nil {
		t.Fatal(err)
	}
	a := proxyCreds{token: "OLD-ACCESS", email: "a@x.io", uuid: "uuid-a"} // refused before, no bench left
	to, _, err := moveOffLimit(proxyCreds{token: "B-ACCESS", email: "b@x.io", uuid: "uuid-b"}, []proxyCreds{a}, time.Now().Add(time.Hour), "weekly limit")
	if err != nil || to == nil || to.UUID != "uuid-c" {
		t.Fatalf("want c, not a again: %v, %v", to, err)
	}

	stale := proxyCreds{token: "REFRESHED-SINCE", email: "?"}
	if _, _, err := moveOffLimit(stale, []proxyCreds{a}, time.Now().Add(time.Hour), "weekly limit"); err != nil {
		t.Errorf("an unknown token with accounts left: %v", err)
	}
	three := []proxyCreds{a, {token: "x"}, {token: "y"}}
	if _, _, err := moveOffLimit(stale, three, time.Now().Add(time.Hour), "weekly limit"); !errors.Is(err, errNoClaudeAccount) {
		t.Errorf("refused on all three accounts: %v, want errNoClaudeAccount", err)
	}
}

// A login vibemon never captured is never switched away from: its refresh token exists nowhere else.
func TestMoveOffLimitKeepsAnUncapturedLogin(t *testing.T) {
	_, _, claudeJSON, _ := switchFixture(t)
	if err := os.WriteFile(claudeJSON, []byte(`{"oauthAccount":{"accountUuid":"uuid-z","emailAddress":"z@x.io"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	to, notice, err := moveOffLimit(proxyCreds{token: "OLD-ACCESS", email: "z@x.io", uuid: "uuid-z"}, nil, time.Now().Add(time.Hour), "weekly limit")
	if err == nil || to != nil || !strings.Contains(notice, "vibemon capture") {
		t.Errorf("want a refusal, got %v %q %v", to, notice, err)
	}
	if c, _ := activeCreds(); c.token != "OLD-ACCESS" {
		t.Errorf("the uncaptured login was replaced: %+v", c)
	}
}

func TestClaudeLimit(t *testing.T) {
	now := time.Date(2026, 10, 31, 18, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		status  int
		headers map[string]string
		limited bool
		until   time.Time
		reason  string
	}{
		{"weekly, as recorded", 429, map[string]string{"Status": "rejected", "Reset": "1793718000", "Representative-Claim": "seven_day"},
			true, time.Unix(1793718000, 0).Add(2 * time.Minute), "weekly limit"},
		{"5h window", 429, map[string]string{"Status": "rejected", "Reset": "1793700000.4", "Representative-Claim": "five_hour"},
			true, time.Unix(1793700000, 0).Add(2 * time.Minute), "5h limit"},
		{"per-model window", 429, map[string]string{"Status": "rejected", "Reset": "1793718000", "Representative-Claim": "seven_day_opus"},
			true, time.Unix(1793718000, 0).Add(2 * time.Minute), "seven_day_opus limit"},
		{"no reset: an hour", 429, map[string]string{"Status": "rejected"}, true, now.Add(time.Hour), "usage limit"},
		{"throttle", 429, map[string]string{}, false, time.Time{}, ""},
		{"not refused", 429, map[string]string{"Status": "allowed_warning", "Representative-Claim": "seven_day"}, false, time.Time{}, ""},
		{"not a 429", 200, map[string]string{"Status": "rejected"}, false, time.Time{}, ""},
	}
	for _, tc := range cases {
		resp := &http.Response{StatusCode: tc.status, Header: http.Header{}}
		for k, v := range tc.headers {
			resp.Header.Set("Anthropic-Ratelimit-Unified-"+k, v)
		}
		until, reason, limited := claudeLimit(resp, now)
		if limited != tc.limited || !until.Equal(tc.until) || reason != tc.reason {
			t.Errorf("%s: %v %v %q, want %v %v %q", tc.name, limited, until, reason, tc.limited, tc.until, tc.reason)
		}
	}
}
