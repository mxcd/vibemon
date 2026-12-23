package core

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// upstreamStub stands in for every upstream: it records what reached it and answers with answer,
// keyed by the credential the request carried.
type upstreamStub struct {
	url  *url.URL
	mu   sync.Mutex
	seen []*http.Request // header clones and URLs, bodies drained
}

func (u *upstreamStub) requests() []*http.Request {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]*http.Request(nil), u.seen...)
}

// credOf is the credential a request reached upstream with.
func credOf(r *http.Request) string {
	if k := r.Header.Get("X-Api-Key"); k != "" {
		return k
	}
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

func ok200(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"ok":true}`) }

// limit429 answers as Anthropic does for a spent window.
func limit429(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Anthropic-Ratelimit-Unified-Status", "rejected")
	w.Header().Set("Anthropic-Ratelimit-Unified-Reset", strconv.FormatInt(time.Now().Add(3*time.Hour).Unix(), 10))
	w.Header().Set("Anthropic-Ratelimit-Unified-Representative-Claim", "five_hour")
	w.WriteHeader(http.StatusTooManyRequests)
	io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"limit"}}`)
}

// proxyServe is a server whose every upstream is one stub; answers maps a credential to how
// upstream answers it (ok200 when absent).
func proxyServe(t *testing.T, v Vault, p prefs, answers map[string]http.HandlerFunc) (*server, *upstreamStub) {
	t.Helper()
	s := pickServe(t, v, p)
	stub := &upstreamStub{}
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		c := r.Clone(r.Context())
		c.Host = r.Host
		stub.mu.Lock()
		stub.seen = append(stub.seen, c)
		stub.mu.Unlock()
		mu.Lock()
		h := answers[credOf(r)]
		mu.Unlock()
		if h == nil {
			h = ok200
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	stub.url, _ = url.Parse(srv.URL)
	s.upstream = func(string, *Account) *url.URL { return stub.url }
	return s, stub
}

// tokenFor is the lease token of run n; one token serves either harness.
func tokenFor(_ string, n int) string { return "vmt_" + workerID(n) }

func send(s *server, kind string, n int) *httptest.ResponseRecorder {
	path := "/v1/messages"
	if kind == kindCodex {
		path = "/backend-api/codex/responses"
	}
	return call(s, "POST", path, tokenFor(kind, n), nil)
}

func TestServeSendsWithTheRunsAccount(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), nil)
	s.cfg.RunsPerAccount = 1
	for _, n := range []int{1, 2, 1, 2} {
		if w := send(s, kindClaude, n); w.Code != 200 {
			t.Fatalf("run %d: %d %s", n, w.Code, w.Body)
		}
	}
	var got []string
	for _, r := range stub.requests() {
		got = append(got, credOf(r))
		if r.Host != stub.url.Host {
			t.Errorf("upstream got Host %q, want its own %q", r.Host, stub.url.Host)
		}
	}
	if fmt.Sprint(got) != "[tok-a@x.io tok-b@x.io tok-a@x.io tok-b@x.io]" {
		t.Fatalf("each run must go out with its own account: %v", got)
	}
}

func TestServeNeverForwardsTheRunToken(t *testing.T) {
	v := claudeLogins("a@x.io")
	v["key:k1"] = &Account{UUID: "key:k1", Email: "k1", APIKey: "sk-ant-api03-k"}
	for _, order := range [][]string{{"u-a@x.io"}, {"key:k1"}} {
		s, stub := proxyServe(t, v, prefs{Order: order}, nil)
		tok := tokenFor(kindClaude, 1)
		call(s, "POST", "/v1/messages", "", func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer "+tok)
			r.Header.Set("X-Api-Key", tok)
		})
		for _, r := range stub.requests() {
			for k, vals := range r.Header {
				for _, val := range vals {
					if strings.Contains(val, "vmr1.") {
						t.Errorf("order %v: the run token went upstream in %s", order, k)
					}
				}
			}
		}
		if len(stub.requests()) != 1 {
			t.Fatalf("order %v: %d requests", order, len(stub.requests()))
		}
	}
}

// codexVault: a pooled ChatGPT login and an OpenAI key. Their homes come from codexLogins, called
// after the server's sandbox exists.
func codexVault() Vault {
	return Vault{
		"codex:gpt@x.io": {UUID: "codex:gpt@x.io", Email: "gpt@x.io", Kind: kindCodex},
		"codex:key:o1":   {UUID: "codex:key:o1", Email: "o1", Kind: kindCodex, APIKey: "sk-proj-o"},
	}
}

// codexLogins logs each email in with its access token, in a homes dir of its own.
func codexLogins(t *testing.T, tokens map[string]string) {
	t.Helper()
	homes := codexHomes(t)
	for email, tok := range tokens {
		writeCodexAuth(t, filepath.Join(homes, email), tok)
	}
}

func TestServeHeadersPerAccountKind(t *testing.T) {
	claude := claudeLogins("a@x.io")
	claude["tok@x.io"] = &Account{UUID: "tok@x.io", Email: "tok@x.io", HeadlessToken: "sk-ant-oat01-t",
		OAuth: OAuth{AccessToken: "login-beside-token", ExpiresAt: time.Now().Add(6 * time.Hour).UnixMilli()}}
	claude["key:k1"] = &Account{UUID: "key:k1", Email: "k1", APIKey: "sk-ant-api03-k"}
	for _, tc := range []struct {
		name, kind, first string
		set               map[string]string
		gone              []string
	}{
		{"claude login", kindClaude, "u-a@x.io", map[string]string{"Authorization": "Bearer tok-a@x.io"}, []string{"X-Api-Key", "Accept-Encoding", "X-Real-Ip"}},
		{"setup-token over its login", kindClaude, "tok@x.io", map[string]string{"Authorization": "Bearer sk-ant-oat01-t"}, []string{"X-Api-Key", "Accept-Encoding"}},
		{"anthropic key", kindClaude, "key:k1", map[string]string{"X-Api-Key": "sk-ant-api03-k"}, []string{"Authorization", "Accept-Encoding"}},
		{"chatgpt login", kindCodex, "codex:gpt@x.io", map[string]string{"Authorization": "Bearer CODEX-A", "Chatgpt-Account-Id": "acct-1"}, []string{"X-Api-Key", "Accept-Encoding"}},
		{"openai key", kindCodex, "codex:key:o1", map[string]string{"Authorization": "Bearer sk-proj-o"}, []string{"Chatgpt-Account-Id", "X-Api-Key", "Accept-Encoding"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p prefs
			v := claude
			if tc.kind == kindCodex {
				v, p.CodexOrder = codexVault(), []string{tc.first}
			} else {
				p.Order = []string{tc.first}
			}
			s, stub := proxyServe(t, v, p, nil)
			codexLogins(t, map[string]string{"gpt@x.io": "CODEX-A"})
			path := "/v1/messages"
			if tc.kind == kindCodex {
				path = "/backend-api/codex/responses"
			}
			w := call(s, "POST", path, tokenFor(tc.kind, 1), func(r *http.Request) {
				r.Header.Set("Accept-Encoding", "br")
				r.Header.Set("X-Real-Ip", "10.0.0.1")
				r.Header.Set("Chatgpt-Account-Id", "client's")
			})
			if w.Code != 200 || len(stub.requests()) != 1 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			got := stub.requests()[0].Header
			for k, want := range tc.set {
				if got.Get(k) != want {
					t.Errorf("%s = %q, want %q", k, got.Get(k), want)
				}
			}
			for _, k := range tc.gone {
				// Go's transport asks for gzip itself and undoes it; the client's value must not pass.
				if k == "Accept-Encoding" && got.Get(k) == "br" || k != "Accept-Encoding" && got.Get(k) != "" {
					t.Errorf("%s reached upstream: %q", k, got.Get(k))
				}
			}
		})
	}
}

func TestServeOpenAIKeyRewritesThePath(t *testing.T) {
	s, stub := proxyServe(t, codexVault(), prefs{CodexOrder: []string{"codex:key:o1"}}, nil)
	codexLogins(t, map[string]string{"gpt@x.io": "CODEX-A"})
	call(s, "POST", "/backend-api/codex/responses/compact?x=1", tokenFor(kindCodex, 1), nil)
	call(s, "GET", "/backend-api/codex/models", tokenFor(kindCodex, 1), nil)
	var got []string
	for _, r := range stub.requests() {
		got = append(got, r.URL.RequestURI())
	}
	if fmt.Sprint(got) != "[/v1/responses/compact?x=1 /v1/models]" {
		t.Fatalf("paths %v", got)
	}
	// A ChatGPT login keeps the path as codex sent it.
	s.dropRankings()
	savePrefs(prefs{CodexOrder: []string{"codex:gpt@x.io"}})
	call(s, "POST", "/backend-api/codex/responses", tokenFor(kindCodex, 2), nil)
	if r := stub.requests()[2]; r.URL.Path != "/backend-api/codex/responses" {
		t.Fatalf("login path %s", r.URL.Path)
	}
}

func TestServeLimitMovesOnlyTheRunsOfThatAccount(t *testing.T) {
	answers := map[string]http.HandlerFunc{}
	s, _ := proxyServe(t, claudeLogins("a@x.io", "b@x.io", "c@x.io"), ordered(nil, "a@x.io", "b@x.io", "c@x.io"), answers)
	s.cfg.RunsPerAccount = 1
	for n := 1; n <= 3; n++ {
		send(s, kindClaude, n) // runs 1, 2, 3 on a, b, c
	}
	answers["tok-b@x.io"] = limit429
	if w := send(s, kindClaude, 2); w.Code != 200 {
		t.Fatalf("run 2 must move on and be answered: %d", w.Code)
	}
	if got := s.runs[workerID(2)].Account; got == "u-b@x.io" {
		t.Fatal("run 2 is still on its limited account")
	}
	if s.runs[workerID(1)].Account != "u-a@x.io" || s.runs[workerID(3)].Account != "u-c@x.io" {
		t.Fatal("runs of other accounts must not move")
	}
	st := readFleet()
	if b, ok := st.benched("u-b@x.io"); !ok || !strings.Contains(b.Reason, "5h limit") {
		t.Fatalf("b must be benched in fleet.json: %+v", b)
	}
	if s.metrics.get("vibemon_account_moves_total", "harness", "claude", "reason", "limit") != 1 {
		t.Error("the move must be counted")
	}
}

func TestServeLimitSendsAgainUntilAnAccountAnswers(t *testing.T) {
	answers := map[string]http.HandlerFunc{"tok-a@x.io": limit429, "tok-b@x.io": limit429}
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io", "c@x.io"), ordered(nil, "a@x.io", "b@x.io", "c@x.io"), answers)
	if w := send(s, kindClaude, 1); w.Code != 200 {
		t.Fatalf("%d", w.Code)
	}
	if n := len(stub.requests()); n != 3 || s.runs[workerID(1)].Account != "u-c@x.io" {
		t.Fatalf("%d requests, run on %s", n, s.runs[workerID(1)].Account)
	}
}

func TestServeLastAccountRefusedPassesThe429(t *testing.T) {
	answers := map[string]http.HandlerFunc{"tok-a@x.io": limit429, "tok-b@x.io": limit429}
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), answers)
	w := send(s, kindClaude, 1)
	if w.Code != 429 || w.Header().Get("Anthropic-Ratelimit-Unified-Status") != "rejected" || len(stub.requests()) != 2 {
		t.Fatalf("the real 429 must go back: %d %v, %d requests", w.Code, w.Header(), len(stub.requests()))
	}
}

func TestServeNoAccountIs503(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io"), prefs{}, nil)
	s.benchedHere["u-a@x.io"] = time.Now().Add(20 * time.Second)
	w := send(s, kindClaude, 1)
	ra, _ := strconv.Atoi(w.Header().Get("Retry-After"))
	if w.Code != 503 || ra < 1 || ra > 20 || !strings.Contains(w.Body.String(), "comes back") || len(stub.requests()) != 0 {
		t.Fatalf("%d Retry-After %d %s", w.Code, ra, w.Body)
	}
}

// A plain throttle (no unified status) is the client's to retry: no bench, no move.
func TestServeThrottlePassesThrough(t *testing.T) {
	answers := map[string]http.HandlerFunc{"tok-a@x.io": func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
	}}
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), answers)
	if w := send(s, kindClaude, 1); w.Code != 429 || len(stub.requests()) != 1 || s.runs[workerID(1)].Account != "u-a@x.io" {
		t.Fatalf("%d, %d requests", w.Code, len(stub.requests()))
	}
	st := readFleet()
	if _, ok := st.benched("u-a@x.io"); ok {
		t.Error("a throttle must not bench")
	}
}

// claudeTokenEndpoint stands in for platform.claude.com: it counts refreshes and answers each with the
// next token.
func claudeTokenEndpoint(t *testing.T) *int {
	t.Helper()
	calls := 0
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		fmt.Fprintf(w, `{"access_token":"FRESH%d","refresh_token":"RT%d","expires_in":28800}`, n, n)
	}))
	t.Cleanup(srv.Close)
	old := tokenURL
	tokenURL = srv.URL
	t.Cleanup(func() { tokenURL = old })
	return &calls
}

func TestServeRefreshesAnExpiringLogin(t *testing.T) {
	v := claudeLogins("a@x.io")
	v["u-a@x.io"].OAuth.ExpiresAt = time.Now().Add(time.Minute).UnixMilli()
	s, stub := proxyServe(t, v, prefs{}, nil)
	calls := claudeTokenEndpoint(t)
	send(s, kindClaude, 1)
	send(s, kindClaude, 2)
	if *calls != 1 || credOf(stub.requests()[0]) != "FRESH1" || credOf(stub.requests()[1]) != "FRESH1" {
		t.Fatalf("%d refreshes, sent %v", *calls, []string{credOf(stub.requests()[0]), credOf(stub.requests()[1])})
	}
	if saved, _ := loadVault(); saved["u-a@x.io"].OAuth.RefreshToken != "RT1" {
		t.Error("the refreshed login must be saved")
	}
	if s.metrics.get("vibemon_refresh_total", "harness", "claude", "outcome", "ok") != 1 {
		t.Error("the refresh must be counted")
	}
}

func TestServe401RefreshesOnceAndSendsAgain(t *testing.T) {
	answers := map[string]http.HandlerFunc{"tok-a@x.io": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) }}
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), answers)
	calls := claudeTokenEndpoint(t)
	if w := send(s, kindClaude, 1); w.Code != 200 {
		t.Fatalf("%d", w.Code)
	}
	if *calls != 1 || len(stub.requests()) != 2 || credOf(stub.requests()[1]) != "FRESH1" || s.runs[workerID(1)].Account != "u-a@x.io" {
		t.Fatalf("%d refreshes, %d requests", *calls, len(stub.requests()))
	}
	// Refused again after its refresh: the login is dead and the run moves; one refresh per request.
	answers["FRESH1"], answers["FRESH2"] = answers["tok-a@x.io"], answers["tok-a@x.io"]
	s.dropRankings()
	if w := send(s, kindClaude, 2); w.Code != 200 || s.runs[workerID(2)].Account != "u-b@x.io" || *calls != 2 {
		t.Fatalf("%d on %s, %d refreshes", w.Code, s.runs[workerID(2)].Account, *calls)
	}
	st := readFleet()
	if b, ok := st.benched("u-a@x.io"); !ok || b.Reason != "login rejected: vibemon capture --stdin" {
		t.Fatalf("bench %+v", b)
	}
}

func TestServeDeadLoginIsBenchedAndTheRunMoves(t *testing.T) {
	v := codexVault()
	v["codex:two@x.io"] = &Account{UUID: "codex:two@x.io", Email: "two@x.io", Kind: kindCodex}
	answers := map[string]http.HandlerFunc{"CODEX-A": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) }}
	s, _ := proxyServe(t, v, prefs{CodexOrder: []string{"codex:gpt@x.io", "codex:two@x.io"}}, answers)
	codexLogins(t, map[string]string{"gpt@x.io": "CODEX-A", "two@x.io": "CODEX-B"})
	tokenServer(t, http.StatusBadRequest, `{"error":"invalid_grant"}`) // the refresh is refused
	if w := send(s, kindCodex, 1); w.Code != 200 || s.runs[workerID(1)].Account != "codex:two@x.io" {
		t.Fatalf("%d on %s", w.Code, s.runs[workerID(1)].Account)
	}
	st := readFleet()
	if b, ok := st.benched("codex:gpt@x.io"); !ok || b.Reason != "login rejected: vibemon codex add --auth-stdin gpt@x.io" {
		t.Fatalf("bench %+v", b)
	}
	if s.metrics.get("vibemon_refresh_total", "harness", "codex", "outcome", "rejected") != 1 ||
		s.metrics.get("vibemon_account_moves_total", "harness", "codex", "reason", "login") != 1 {
		t.Error("the rejected refresh and the move must be counted")
	}
}

func TestFreshOAuthUsesWhatChangedUnderTheLock(t *testing.T) {
	sandbox(t)
	v := claudeLogins("a@x.io")
	v["u-a@x.io"].OAuth.ExpiresAt = time.Now().Add(-time.Minute).UnixMilli() // expired: both wait for the lock
	saveVault(v)
	calls := claudeTokenEndpoint(t)
	id := filingID(t, "u-a@x.io")
	var wg sync.WaitGroup
	got := make([]string, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o, err := freshOAuth("u-a@x.io", id, "tok-a@x.io", false)
			if err != nil {
				t.Error(err)
			}
			got[i] = o.AccessToken
		}()
	}
	wg.Wait()
	if *calls != 1 || got[0] != "FRESH1" || got[1] != "FRESH1" {
		t.Fatalf("%d refreshes, got %v", *calls, got)
	}
}

func TestFreshOAuthDoesNotWaitForANearExpiry(t *testing.T) {
	sandbox(t)
	v := claudeLogins("a@x.io")
	v["u-a@x.io"].OAuth.ExpiresAt = time.Now().Add(time.Minute).UnixMilli()
	saveVault(v)
	calls := claudeTokenEndpoint(t)
	release, err := vaultLock(true) // the poll holds the lock
	if err != nil {
		t.Fatal(err)
	}
	o, err := freshOAuth("u-a@x.io", filingID(t, "u-a@x.io"), "tok-a@x.io", false)
	if err != nil || o.AccessToken != "tok-a@x.io" || *calls != 0 {
		t.Fatalf("a near expiry goes out as it is: %v %v, %d refreshes", o.AccessToken, err, *calls)
	}
	// An expired one waits for the lock, then refreshes.
	v["u-a@x.io"].OAuth.ExpiresAt = time.Now().Add(-time.Minute).UnixMilli()
	saveVault(v)
	id := filingID(t, "u-a@x.io")
	done := make(chan string, 1)
	go func() {
		o, _ := freshOAuth("u-a@x.io", id, "tok-a@x.io", false)
		done <- o.AccessToken
	}()
	select {
	case got := <-done:
		t.Fatalf("an expired token must wait for the lock, got %s", got)
	default:
	}
	release()
	if got := <-done; got != "FRESH1" {
		t.Fatalf("got %s", got)
	}
}

func TestFreshOAuthRefusesWithoutTheLock(t *testing.T) {
	home := sandbox(t)
	v := claudeLogins("a@x.io")
	saveVault(v)
	calls := claudeTokenEndpoint(t)
	lock := filepath.Join(home, "state", "vault.lock")
	os.Remove(lock)
	if err := os.Mkdir(lock, 0o700); err != nil { // a directory cannot be opened read-write
		t.Fatal(err)
	}
	if _, err := freshOAuth("u-a@x.io", filingID(t, "u-a@x.io"), "tok-a@x.io", true); err == nil || *calls != 0 {
		t.Fatalf("without the lock nothing may refresh: %v, %d refreshes", err, *calls)
	}
}

func TestServeStripsAccountHeaders(t *testing.T) {
	answers := map[string]http.HandlerFunc{"tok-a@x.io": func(w http.ResponseWriter, _ *http.Request) {
		for _, h := range []string{"Anthropic-Organization-Id", "Openai-Organization", "Openai-Project", "Set-Cookie"} {
			w.Header().Set(h, "secret-org")
		}
		w.Header().Set("Anthropic-Ratelimit-Unified-Status", "allowed")
		io.WriteString(w, "{}")
	}}
	s, _ := proxyServe(t, claudeLogins("a@x.io"), prefs{}, answers)
	w := send(s, kindClaude, 1)
	for k, v := range w.Header() {
		if strings.Contains(strings.Join(v, ""), "secret-org") {
			t.Errorf("%s reached the client", k)
		}
	}
	if w.Header().Get("Anthropic-Ratelimit-Unified-Status") != "allowed" {
		t.Error("the rate limit headers stay")
	}
}

func TestServeStreamsIncrementally(t *testing.T) {
	release := make(chan struct{})
	answers := map[string]http.HandlerFunc{"tok-a@x.io": func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, "data: two\n\n")
	}}
	s, _ := proxyServe(t, claudeLogins("a@x.io"), prefs{}, answers)
	front := httptest.NewServer(s)
	defer front.Close()
	defer close(release)
	req, _ := http.NewRequest("POST", front.URL+"/v1/messages", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+tokenFor(kindClaude, 1))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != "data: one\n" {
		t.Fatalf("the first event must arrive before the stream ends: %q %v", line, err)
	}
}

// A chunked body (no Content-Length) found above 32 MiB while it is read is refused as 413 body.
func TestServeChunkedBodyTooLarge(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io"), prefs{}, nil)
	old := retryBodyMax
	retryBodyMax = 1 << 10
	defer func() { retryBodyMax = old }()
	w := call(s, "POST", "/v1/messages", tokenFor(kindClaude, 1), func(r *http.Request) {
		r.Body = io.NopCloser(strings.NewReader(strings.Repeat("x", 4<<10)))
		r.ContentLength = -1
	})
	if w.Code != 413 || len(stub.requests()) != 0 || s.metrics.get("vibemon_proxy_refused_total", "harness", "claude", "reason", "body") != 1 {
		t.Fatalf("%d %s, %d requests", w.Code, w.Body, len(stub.requests()))
	}
}

// The one refresh after a 401 is per account: a run that moves off a dead login gets it again for
// the next login, whose 401 a refresh cures.
func TestServe401RefreshIsPerAccount(t *testing.T) {
	reject := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) }
	answers := map[string]http.HandlerFunc{"tok-a@x.io": reject, "FRESH1": reject, "tok-b@x.io": reject}
	s, _ := proxyServe(t, claudeLogins("a@x.io", "b@x.io", "c@x.io"), ordered(nil, "a@x.io", "b@x.io", "c@x.io"), answers)
	calls := claudeTokenEndpoint(t)
	if w := send(s, kindClaude, 1); w.Code != 200 || s.runs[workerID(1)].Account != "u-b@x.io" || *calls != 2 {
		t.Fatalf("%d on %s, %d refreshes", w.Code, s.runs[workerID(1)].Account, *calls)
	}
	st := readFleet()
	if _, ok := st.benched("u-b@x.io"); ok {
		t.Error("b's 401 was cured by its refresh and must not be benched")
	}
	if _, ok := st.benched("u-a@x.io"); !ok {
		t.Error("a stayed dead after its refresh and must be benched")
	}
}

// failingTokenEndpoint answers every refresh with a 503 and counts the calls.
func failingTokenEndpoint(t *testing.T) *int {
	t.Helper()
	calls := 0
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	old := tokenURL
	tokenURL = srv.URL
	t.Cleanup(func() { tokenURL = old })
	return &calls
}

// A token endpoint that fails (not a rejected grant) is asked once per backoff: an expired login sits
// out meanwhile, one near its expiry goes out as it is.
func TestServeRefreshBacksOffAfterAFailure(t *testing.T) {
	v := claudeLogins("a@x.io", "b@x.io")
	v["u-a@x.io"].OAuth.ExpiresAt = time.Now().Add(-time.Minute).UnixMilli()
	s, stub := proxyServe(t, v, ordered(nil, "a@x.io", "b@x.io"), nil)
	calls := failingTokenEndpoint(t)
	for n := 1; n <= 3; n++ {
		if w := send(s, kindClaude, n); w.Code != 200 {
			t.Fatalf("run %d: %d", n, w.Code)
		}
	}
	if *calls != 1 || credOf(stub.requests()[0]) != "tok-b@x.io" || s.metrics.get("vibemon_refresh_total", "harness", "claude", "outcome", "failed") != 1 {
		t.Fatalf("%d refresh calls, first sent %s", *calls, credOf(stub.requests()[0]))
	}
	st := readFleet()
	if _, ok := st.benched("u-a@x.io"); ok {
		t.Error("a failing token endpoint says nothing about the login: no bench in fleet.json")
	}

	// Near its expiry, not expired: it goes out as it is, and is not refreshed again in the backoff.
	v = claudeLogins("a@x.io")
	v["u-a@x.io"].OAuth.ExpiresAt = time.Now().Add(time.Minute).UnixMilli()
	s, stub = proxyServe(t, v, prefs{}, nil)
	calls = failingTokenEndpoint(t)
	send(s, kindClaude, 1)
	send(s, kindClaude, 2)
	if *calls != 1 || len(stub.requests()) != 2 || credOf(stub.requests()[1]) != "tok-a@x.io" {
		t.Fatalf("%d refresh calls, %d requests", *calls, len(stub.requests()))
	}
}

// vibemon_refresh_total counts calls at the token endpoint, the poll's too, not tokens handed out.
func TestRefreshCounterCountsRefreshes(t *testing.T) {
	v := claudeLogins("a@x.io")
	v["u-a@x.io"].OAuth.ExpiresAt = time.Now().Add(-time.Minute).UnixMilli()
	s, _ := proxyServe(t, v, prefs{}, nil)
	claudeTokenEndpoint(t)
	var wg sync.WaitGroup
	for n := 1; n <= 8; n++ {
		wg.Add(1)
		go func() { defer wg.Done(); send(s, kindClaude, n) }()
	}
	wg.Wait()
	if got := s.metrics.get("vibemon_refresh_total", "harness", "claude", "outcome", "ok"); got != 1 {
		t.Fatalf("a burst on one expired login is one refresh, counted %v", got)
	}
	// The poll's refresh of a parked login counts too.
	saved, _ := loadVault()
	saved["u-a@x.io"].OAuth.ExpiresAt = time.Now().Add(time.Minute).UnixMilli()
	saveVault(saved)
	newServerMonitor().pollOnce(true)
	if got := s.metrics.get("vibemon_refresh_total", "harness", "claude", "outcome", "ok"); got != 2 {
		t.Fatalf("the poll's refresh must count: %v", got)
	}
}

// A 401 whose refresh fails for a passing reason gets one resend on the same account with the same
// token (the desktop proxy's rule, 3a9e269): a passing 401 keeps the run where it is; a second 401
// moves it, and nothing benches the login as dead.
func TestServe401WithAFailingRefreshIsSentOnceMore(t *testing.T) {
	var mu sync.Mutex
	rejected := 0
	once := func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if rejected++; rejected == 1 {
			w.WriteHeader(401)
			return
		}
		io.WriteString(w, "{}")
	}
	answers := map[string]http.HandlerFunc{"tok-a@x.io": once}
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), answers)
	calls := failingTokenEndpoint(t)
	if w := send(s, kindClaude, 1); w.Code != 200 || s.runs[workerID(1)].Account != "u-a@x.io" || *calls != 1 || len(stub.requests()) != 2 {
		t.Fatalf("a passing 401: %d on %s, %d refreshes, %d requests", w.Code, s.runs[workerID(1)].Account, *calls, len(stub.requests()))
	}

	answers["tok-a@x.io"] = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) }
	if w := send(s, kindClaude, 2); w.Code != 200 || s.runs[workerID(2)].Account != "u-b@x.io" {
		t.Fatalf("a second 401 moves the run: %d on %s", w.Code, s.runs[workerID(2)].Account)
	}
	st := readFleet()
	if _, ok := st.benched("u-a@x.io"); ok {
		t.Error("a failing refresh says nothing about the login: no bench in fleet.json")
	}
	if saved, _ := loadVault(); saved["u-a@x.io"].NeedsReauth {
		t.Error("no needsReauth either")
	}
}

func sse(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, body)
	}
}

func jsonAnswer(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}
}

// A run's answers are metered into its totals per model and billing, priced by the table; a key
// account's spend grows; count_tokens bills nothing.
func TestServeMetersARun(t *testing.T) {
	v := claudeLogins("a@x.io")
	answers := map[string]http.HandlerFunc{"tok-a@x.io": sse(anthropicStream)}
	s, _ := proxyServe(t, v, prefs{}, answers)
	if w := send(s, kindClaude, 1); w.Code != 200 || w.Body.String() != anthropicStream {
		t.Fatalf("%d, body changed", w.Code)
	}
	call(s, "POST", "/v1/messages/count_tokens", tokenFor(kindClaude, 1), nil)
	r := s.runs[workerID(1)]
	if len(r.Usage) != 1 {
		t.Fatalf("usage %+v", r.Usage)
	}
	u := r.Usage[0]
	p, _, _ := s.cfg.prices.priceOf(kindClaude, "claude-haiku-5-5")
	want := costMicroUSD(p, usage{Input: 4, Output: 8, CacheRead: 34856, CacheWrite5m: 900, CacheWrite1h: 1500})
	if u.Model != "claude-haiku-5-5" || u.Billing != "list" || u.Unpriced || u.Tokens["cache-read"] != 34856 ||
		u.Tokens["cache-write"] != 2400 || u.CostMicroUSD["cache-write"] != want["cache-write"] {
		t.Fatalf("total %+v, want cost %v", u, want)
	}
	if got := s.metrics.get("vibemon_usage_tokens_total", "harness", "claude", "account", "a@x.io", "model", "claude-haiku-5-5", "kind", "output"); got != 8 {
		t.Errorf("tokens counter %v", got)
	}
	// A second answer adds to the same total.
	send(s, kindClaude, 1)
	if r.Usage[0].Tokens["output"] != 16 || len(r.Usage) != 1 {
		t.Errorf("totals must add up: %+v", r.Usage)
	}

	// codex on an OpenAI key: the compaction is a billed model call too, and the key's spend grows.
	ckey := Vault{"codex:key:o1": {UUID: "codex:key:o1", Email: "o1", Kind: kindCodex, APIKey: "sk-proj-o", BudgetUSD: 100}}
	answers = map[string]http.HandlerFunc{"sk-proj-o": jsonAnswer(`{"model":"gpt-4.1-2025-04-14","usage":{"input_tokens":1000,"input_tokens_details":{"cached_tokens":0},"output_tokens":100}}`)}
	s, _ = proxyServe(t, ckey, prefs{CodexOrder: []string{"codex:key:o1"}}, answers)
	call(s, "POST", "/backend-api/codex/responses/compact", tokenFor(kindCodex, 1), nil)
	u = s.runs[workerID(1)].Usage[0]
	if u.Billing != "billed" || u.Model != "gpt-4.1-2025-04-14" || u.CostMicroUSD["input"] != 2000 || u.CostMicroUSD["output"] != 800 {
		t.Fatalf("compact on a key: %+v", u)
	}
	if sp := s.spend["codex:key:o1"]; sp.MicroUSD != 2800 || sp.Month != month(time.Now()) {
		t.Fatalf("spend %+v", sp)
	}
}

// An answer the meter cannot read (an encoding, no usage) records nothing and is counted; an unpriced
// model is counted at the highest prices and marked.
func TestServeUnreadableAndUnpriced(t *testing.T) {
	answers := map[string]http.HandlerFunc{"tok-a@x.io": func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "br")
		io.WriteString(w, "\x00\x01")
	}}
	s, _ := proxyServe(t, claudeLogins("a@x.io"), prefs{}, answers)
	send(s, kindClaude, 1)
	if s.metrics.get("vibemon_usage_unreadable_total", "harness", "claude") != 1 || len(s.runs[workerID(1)].Usage) != 0 {
		t.Fatal("an encoded answer must count as unreadable")
	}
	answers["tok-a@x.io"] = jsonAnswer(`{"model":"claude-new-9","usage":{"input_tokens":10,"output_tokens":1}}`)
	send(s, kindClaude, 1)
	u := s.runs[workerID(1)].Usage[0]
	if !u.Unpriced || u.CostMicroUSD["input"] == 0 || s.metrics.get("vibemon_usage_unpriced_tokens_total", "harness", "claude") != 11 ||
		s.metrics.get("vibemon_usage_tokens_total", "harness", "claude", "account", "a@x.io", "model", "other", "kind", "input") != 10 {
		t.Fatalf("unpriced %+v", u)
	}
}

func TestPickBudget(t *testing.T) {
	v := Vault{
		"key:k1": {UUID: "key:k1", Email: "k1", APIKey: "sk-ant-api03-a", BudgetUSD: 1},
		"key:k2": {UUID: "key:k2", Email: "k2", APIKey: "sk-ant-api03-b"},
	}
	s := pickServe(t, v, prefs{Order: []string{"key:k1", "key:k2"}})
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	w := addRun(s, 1, kindClaude)
	s.runs[w].Expires = now.Add(time.Hour).Unix()
	s.runs[w].LastAt = now
	if got := mustPick(t, s, w, kindClaude, nil); got != "k1" {
		t.Fatalf("below its ceiling: %s", got)
	}
	// An unpriced model is counted at the vendor's highest prices: the ceiling is reached early.
	s.recordUsage(w, "", kindClaude, v["key:k1"], usage{Model: "claude-new-9", Output: 20000}, true)
	if sp := s.spend["key:k1"]; sp.MicroUSD < 1e6 {
		t.Fatalf("20k output tokens of an unpriced model must reach $1: %+v", sp)
	}
	if got := mustPick(t, s, w, kindClaude, nil); got != "k2" {
		t.Fatalf("over its ceiling: %s", got)
	}
	// Only k1 left: no account, back on the first of next month.
	_, err := s.pick(w, kindClaude, "", map[string]bool{"key:k2": true})
	if none, ok := err.(*noAccountError); !ok || !none.until.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("%v", err)
	}
	// A new month clears it.
	now = time.Date(2027, 1, 1, 0, 0, 1, 0, time.UTC)
	s.runs[w].Expires, s.runs[w].LastAt = now.Add(time.Hour).Unix(), now
	s.dropRankings()
	if got := mustPick(t, s, w, kindClaude, map[string]bool{"key:k2": true}); got != "k1" {
		t.Fatalf("a new month: %s", got)
	}
}

// A setup-token alone has no usage poll: its windows come from the answers' headers, a fraction
// stored times 100, at most once a minute.
func TestStandingFromHeaders(t *testing.T) {
	v := Vault{"tok@x.io": {UUID: "tok@x.io", Email: "tok@x.io", HeadlessToken: "sk-ant-oat01-t"}}
	reset := time.Now().Add(3 * time.Hour).Unix()
	util := "0.05"
	answers := map[string]http.HandlerFunc{"sk-ant-oat01-t": func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", util)
		w.Header().Set("Anthropic-Ratelimit-Unified-5h-Reset", strconv.FormatInt(reset, 10))
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.5")
		io.WriteString(w, "{}")
	}}
	s, _ := proxyServe(t, v, prefs{}, answers)
	send(s, kindClaude, 1)
	st := readFleet()
	u, ok := st.Usage["tok@x.io"]
	if !ok || u.Session.Percent != 5 || u.Weekly.Percent != 50 || u.Session.ResetsAt == nil || u.Session.ResetsAt.Unix() != reset {
		t.Fatalf("usage %+v", u)
	}
	util = "0.9"
	send(s, kindClaude, 1)
	if st := readFleet(); st.Usage["tok@x.io"].Session.Percent != 5 {
		t.Error("within a minute nothing is written again")
	}
}

// The server judges accounts for the model a request asks for (MaPa's 88a15ae on the desktop): an
// account full on Fable's window serves Sonnet, not Fable.
func TestServeJudgesTheRequestsModel(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), nil)
	reset := time.Now().Add(48 * time.Hour)
	updateFleet(func(st *fleetState) {
		st.Usage["u-a@x.io"] = Usage{Session: Gauge{Label: "Session"}, Weekly: Gauge{Label: "Weekly", Percent: 10},
			Scoped: &Gauge{Label: "Fable", Percent: 100, ResetsAt: &reset}, FetchedAt: time.Now()}
	})
	body := func(model string) func(*http.Request) {
		return func(r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader(`{"model":"` + model + `","messages":[]}`))
		}
	}
	call(s, "POST", "/v1/messages", tokenFor(kindClaude, 1), body("claude-sonnet-5-5"))
	call(s, "POST", "/v1/messages", tokenFor(kindClaude, 2), body("claude-fable-5-2"))
	got := []string{credOf(stub.requests()[0]), credOf(stub.requests()[1])}
	if got[0] != "tok-a@x.io" || got[1] != "tok-b@x.io" {
		t.Fatalf("sonnet must go to a, fable to b: %v", got)
	}
}

// Carried from #4: a refresh backing off benches nothing, so a login filed during the backoff is used
// by the next request.
func TestServeFreshLoginDuringARefreshBackoff(t *testing.T) {
	v := claudeLogins("a@x.io")
	v["u-a@x.io"].OAuth.ExpiresAt = time.Now().Add(-time.Minute).UnixMilli()
	s, stub := proxyServe(t, v, prefs{}, nil)
	failingTokenEndpoint(t)
	if w := send(s, kindClaude, 1); w.Code != 503 {
		t.Fatalf("an expired login whose refresh fails: %d", w.Code)
	}
	fresh := claudeLogins("a@x.io")
	fresh["u-a@x.io"].OAuth.AccessToken = "FILED"
	saveVault(fresh) // vibemon capture --stdin, or the poll's refresh
	offset := proxyTokenTTL + time.Second
	s.now = func() time.Time { return time.Now().Add(offset) } // the ranking's cache has run out
	if w := send(s, kindClaude, 1); w.Code != 200 || credOf(stub.requests()[0]) != "FILED" {
		t.Fatalf("the filed login must be used at once: %d", w.Code)
	}
}
