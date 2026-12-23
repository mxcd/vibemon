package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// testWorker is the run of the tests' lease token: the token's id.
const testWorker = "0123456789abcdef0123456789abcdef"

var serveNow = time.Unix(1_800_000_000, 0)

// withLeases gives an admission the tests' lease tokens: "vmt_<id>" is a live token of user-lease,
// whose user uses every account, with an hour of lease from now(); vmt_lapsed has a lapsed lease and
// vmt_revoked is refused.
func withLeases(a *KeyAdmission, now func() time.Time) *KeyAdmission {
	a.LooksLikeLease = func(text string) bool { return strings.HasPrefix(text, "vmt_") }
	a.ResolveLease = func(_ context.Context, text string) (LeaseGrant, error) {
		switch text {
		case "vmt_lapsed":
			return LeaseGrant{}, ErrLeaseLapsed
		case "vmt_revoked":
			return LeaseGrant{}, ErrKeyRefused
		}
		return LeaseGrant{UserID: "user-lease", TokenID: strings.TrimPrefix(text, "vmt_"), Until: now().Add(time.Hour)}, nil
	}
	if a.LooksLikeKey == nil {
		a.LooksLikeKey = func(string) bool { return false }
	}
	if a.Usable == nil {
		a.Usable = func(context.Context, string) (map[string]bool, error) { return nil, nil }
	}
	return a
}

// serveConfigFile writes a server.json; edit may change the document before it is written.
func serveConfigFile(t *testing.T, edit func(doc map[string]any)) string {
	t.Helper()
	dir := t.TempDir()
	doc := map[string]any{"listen": "127.0.0.1:0", "ops": "127.0.0.1:0", "maxInflight": 4}
	if edit != nil {
		edit(doc)
	}
	raw, _ := json.Marshal(doc)
	path := filepath.Join(dir, "server.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// testServe is a server on the standard configuration, admitting the tests' lease tokens, whose
// backend counts what reaches it.
func testServe(t *testing.T) (*server, *int) {
	t.Helper()
	sandbox(t)
	cfg, err := loadServerConfig(serveConfigFile(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(cfg)
	s.now = func() time.Time { return serveNow }
	s.keys = withLeases(&KeyAdmission{}, func() time.Time { return s.now() })
	reached := 0
	var mu sync.Mutex // concurrent requests in some tests; the count is read once they are done
	noAccount := s.backend
	s.backend = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reached++
		mu.Unlock()
		noAccount.ServeHTTP(w, r)
	})
	return s, &reached
}

// claudeToken and codexToken are the tests' lease token: one token serves either harness.
func claudeToken() string { return "vmt_" + testWorker }

func codexToken() string { return "vmt_" + testWorker }

func call(s http.Handler, method, target, token string, edit func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(`{}`))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	if edit != nil {
		edit(r)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

// Each row of plan 8.1 that needs no account: the status, the body's shape and the counter's reason.
func TestServeAdmissionOrder(t *testing.T) {
	busy := func(s *server) { s.inflight.Store(int64(s.cfg.MaxInflight)) }
	runBusy := func(s *server) {
		s.runs[testWorker] = &run{Lease: true, Expires: serveNow.Add(time.Hour).Unix(), inflight: s.cfg.RunInflight}
	}
	codexBusy := runBusy
	huge := func(r *http.Request) { r.ContentLength = retryBodyMax + 1 }
	upgrade := func(r *http.Request) { r.Header.Set("Upgrade", "websocket") }
	for _, tc := range []struct {
		row                    string
		method, target, token  string
		edit                   func(*http.Request)
		setup                  func(*server)
		status                 int
		reason, harness        string
		retryAfter             string
		reachesBackend, logged bool
	}{
		{row: "1 hello", method: "HEAD", target: "/api/hello", status: 200},
		{row: "1 hello while busy", method: "GET", target: "/api/hello", setup: busy, status: 200},
		{row: "2 busy", method: "POST", target: "/v1/messages", token: claudeToken(), setup: busy, status: 503, reason: "busy", harness: "claude", retryAfter: "1"},
		{row: "2 busy before the token", method: "POST", target: "/v1/messages", setup: busy, status: 503, reason: "busy", harness: "claude", retryAfter: "1"},
		{row: "3 missing", method: "POST", target: "/v1/messages", status: 401, reason: "missing", harness: "claude"},
		{row: "4 malformed", method: "POST", target: "/v1/messages", token: "vmr1.nope", status: 401, reason: "malformed", harness: "claude"},
		{row: "5 revoked or unknown token", method: "POST", target: "/v1/messages", token: "vmt_revoked", status: 401, reason: "token", harness: "claude"},
		{row: "6 lapsed lease", method: "POST", target: "/backend-api/codex/responses", token: "vmt_lapsed", status: 503, reason: "lapsed", harness: "codex", retryAfter: "30"},
		{row: "6 lapsed lease before the body", method: "POST", target: "/v1/messages", token: "vmt_lapsed", edit: huge, status: 503, reason: "lapsed", harness: "claude", retryAfter: "30"},
		{row: "10 websocket", method: "GET", target: "/backend-api/codex/responses", token: codexToken(), edit: upgrade, status: 426, reason: "websocket", harness: "codex", logged: true},
		{row: "10 websocket before the allow list", method: "GET", target: "/backend-api/codex/elsewhere", token: codexToken(), edit: upgrade, status: 426, reason: "websocket", harness: "codex", logged: true},
		{row: "11 path", method: "GET", target: "/api/oauth/profile", token: claudeToken(), status: 404, reason: "path", harness: "claude", logged: true},
		{row: "11 path before the body", method: "POST", target: "/v1/files", token: claudeToken(), edit: huge, status: 404, reason: "path", harness: "claude", logged: true},
		{row: "12 body", method: "POST", target: "/v1/messages", token: claudeToken(), edit: huge, status: 413, reason: "body", harness: "claude", logged: true},
		{row: "13 run busy, claude", method: "POST", target: "/v1/messages", token: claudeToken(), setup: runBusy, status: 429, reason: "run-busy", harness: "claude", retryAfter: "1", logged: true},
		{row: "13 run busy, codex", method: "POST", target: "/backend-api/codex/responses", token: codexToken(), setup: codexBusy, status: 429, reason: "run-busy", harness: "codex", retryAfter: "1", logged: true},
		{row: "13 run busy after the body", method: "POST", target: "/v1/messages", token: claudeToken(), edit: huge, setup: runBusy, status: 413, reason: "body", harness: "claude", logged: true},
		{row: "14 no account, claude", method: "POST", target: "/v1/messages?beta=true", token: claudeToken(), status: 503, reason: "no-account", harness: "claude", retryAfter: "60", reachesBackend: true, logged: true},
		{row: "14 no account, codex", method: "POST", target: "/backend-api/codex/responses", token: codexToken(), status: 503, reason: "no-account", harness: "codex", retryAfter: "60", reachesBackend: true, logged: true},
	} {
		t.Run(tc.row, func(t *testing.T) {
			s, reached := testServe(t)
			if tc.setup != nil {
				tc.setup(s)
			}
			var logs bytes.Buffer
			log.SetOutput(&logs)
			defer log.SetOutput(os.Stderr)
			w := call(s, tc.method, tc.target, tc.token, tc.edit)
			if w.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", w.Code, tc.status, w.Body)
			}
			if got := w.Header().Get("Retry-After"); got != tc.retryAfter {
				t.Errorf("Retry-After %q, want %q", got, tc.retryAfter)
			}
			if (*reached == 1) != tc.reachesBackend {
				t.Errorf("reached the backend %d times", *reached)
			}
			if (logs.Len() > 0) != tc.logged {
				t.Errorf("logged %q", logs.String())
			}
			if tc.reason == "" {
				if w.Body.Len() != 0 {
					t.Errorf("hello must answer empty: %q", w.Body)
				}
				return
			}
			if got := s.metrics.get("vibemon_proxy_refused_total", "harness", tc.harness, "reason", tc.reason); got != 1 {
				t.Errorf("refused counter %s/%s = %v", tc.harness, tc.reason, got)
			}
			if got := s.metrics.get("vibemon_proxy_requests_total", "harness", tc.harness, "code", fmt.Sprint(tc.status)); got != 1 {
				t.Errorf("requests counter = %v", got)
			}
			var body struct {
				Type  string `json:"type"`
				Error struct{ Type, Message, Code string }
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("body %q: %v", w.Body, err)
			}
			if !strings.HasPrefix(body.Error.Message, "vibemon: ") {
				t.Errorf("message %q", body.Error.Message)
			}
			wantCode := tc.reason
			if tc.reason == "run-busy" {
				wantCode = "rate_limit_exceeded" // the 429 codex takes for a throttle, not a limit
				if tc.harness == kindClaude && w.Header().Get("Anthropic-Ratelimit-Unified-Status") != "" {
					t.Error("run-busy must carry no unified header: Claude Code retries it as a throttle")
				}
			}
			if tc.harness == kindCodex && (body.Error.Code != wantCode || body.Type != "") {
				t.Errorf("codex body %+v", body)
			}
			if tc.harness == kindClaude && (body.Type != "error" || body.Error.Type != refusals[tc.reason].claudeType || body.Error.Code != "") {
				t.Errorf("claude body %+v", body)
			}
		})
	}
}

func TestServeAllowList(t *testing.T) {
	s, reached := testServe(t)
	for _, c := range []struct{ method, target, token string }{
		{"GET", "/api/oauth/profile", claudeToken()},
		{"GET", "/api/oauth/usage", claudeToken()},
		{"GET", "/v1/models", claudeToken()},
		{"POST", "/v1/messages/batches", claudeToken()},
		{"POST", "/v1/../v1/messages", claudeToken()},
		{"POST", "/v1/messages/", claudeToken()},
		{"POST", "//v1/messages", claudeToken()},
		{"POST", "/v1%2Fmessages", claudeToken()},
		{"GET", "/v1/messages", claudeToken()},
		{"GET", "/backend-api/codex/responses", codexToken()},
		{"POST", "/backend-api/codex/models", codexToken()},
		{"POST", "/backend-api/codex/responses/../models", codexToken()},
	} {
		if w := call(s, c.method, c.target, c.token, nil); w.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404", c.method, c.target, w.Code)
		}
	}
	if *reached != 0 {
		t.Fatalf("%d refused requests reached the backend", *reached)
	}
	for _, c := range []struct{ method, target, token string }{
		{"POST", "/v1/messages", claudeToken()},
		{"POST", "/v1/messages/count_tokens?beta=true", claudeToken()},
		{"POST", "/backend-api/codex/responses", codexToken()},
		{"POST", "/backend-api/codex/responses/compact", codexToken()},
		{"GET", "/backend-api/codex/models?client_version=0.163.0", codexToken()},
	} {
		call(s, c.method, c.target, c.token, nil)
	}
	if *reached != 5 {
		t.Fatalf("%d of 5 allowed requests reached the backend", *reached)
	}
}

func TestServeCodexUpgradeIs426(t *testing.T) {
	s, reached := testServe(t)
	w := call(s, "GET", "/backend-api/codex/responses", codexToken(), func(r *http.Request) {
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Connection", "Upgrade")
	})
	if w.Code != http.StatusUpgradeRequired || *reached != 0 {
		t.Fatalf("%d, reached %d", w.Code, *reached)
	}
}

func TestServeHelloAnswersLocally(t *testing.T) {
	s, reached := testServe(t)
	for _, m := range []string{"HEAD", "GET"} {
		if w := call(s, m, "/api/hello", "", nil); w.Code != 200 || w.Body.Len() != 0 {
			t.Errorf("%s /api/hello: %d %q", m, w.Code, w.Body)
		}
	}
	if w := call(s, "POST", "/api/hello", "", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("POST /api/hello is no hello: %d", w.Code)
	}
	if *reached != 0 || s.metrics.get("vibemon_proxy_requests_total", "harness", "claude", "code", "200") != 2 {
		t.Errorf("reached %d", *reached)
	}
}

// A lease token opens both harnesses' paths (the client decides what runs under it), as a bearer
// or in x-api-key as ANTHROPIC_API_KEY sends it; without an admission (no app) nothing is admitted.
func TestServeLeaseTokenOnEitherHarness(t *testing.T) {
	s, reached := testServe(t)
	for _, c := range []struct {
		target string
		edit   func(*http.Request)
	}{
		{"/v1/messages", nil},
		{"/backend-api/codex/responses", nil},
		{"/v1/messages", func(r *http.Request) { r.Header.Set("X-Api-Key", claudeToken()) }},
	} {
		token := claudeToken()
		if c.edit != nil {
			token = ""
		}
		if w := call(s, "POST", c.target, token, c.edit); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "no account") {
			t.Errorf("%s: %d %s", c.target, w.Code, w.Body)
		}
	}
	if *reached != 3 {
		t.Fatalf("%d of 3 requests reached the backend", *reached)
	}
	s.keys = nil
	if w := call(s, "POST", "/v1/messages", claudeToken(), nil); w.Code != http.StatusUnauthorized || *reached != 3 {
		t.Fatalf("without an admission: %d", w.Code)
	}
}

func TestServeRefusesASecondInstance(t *testing.T) {
	sandbox(t)
	release, err := serveLock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := serveLock(); err == nil || !strings.Contains(err.Error(), "another vibemon serve") {
		t.Fatalf("a second serve on one state directory must be refused: %v", err)
	}
	release()
	again, err := serveLock()
	if err != nil {
		t.Fatalf("the lock must be free once released: %v", err)
	}
	again()
}

func TestServeConfigPath(t *testing.T) {
	home := sandbox(t)
	if got := serverConfigPath(""); got != filepath.Join(home, "state", "server.json") {
		t.Errorf("default: %s", got)
	}
	t.Setenv("VIBEMON_CONFIG", "/config/server.json")
	if got := serverConfigPath(""); got != "/config/server.json" {
		t.Errorf("VIBEMON_CONFIG: %s", got)
	}
	if got := serverConfigPath("/x/server.json"); got != "/x/server.json" {
		t.Errorf("--config: %s", got)
	}
}

func TestServeConfigErrors(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		edit       func(map[string]any)
	}{
		{"unknown field", "unknown field", func(d map[string]any) { d["listn"] = ":1" }},
		// A deployment that still configures the HMAC run tokens fails loudly, naming what replaced them.
		{"endpoints", "POST /api/v1/tokens", func(d map[string]any) {
			d["endpoints"] = []any{map[string]any{"keyId": "claude-1", "harness": "claude", "secretFile": "/secrets/s",
				"holo": map[string]any{"url": "https://holo.example.org"}}}
		}},
		{"empty endpoints", "scope lease", func(d map[string]any) { d["endpoints"] = []any{} }},
		{"usageKeepDays", "usageKeepDays: removed", func(d map[string]any) { d["usageKeepDays"] = 30 }},
		{"runInflight 0", "runInflight", func(d map[string]any) { d["runInflight"] = 0 }},
		{"userInflight 0", "userInflight", func(d map[string]any) { d["userInflight"] = 0 }},
		{"keyRuns 0", "keyRuns", func(d map[string]any) { d["keyRuns"] = 0 }},
		{"bodySeconds 0", "bodySeconds", func(d map[string]any) { d["bodySeconds"] = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadServerConfig(serveConfigFile(t, tc.edit))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want an error naming %q, got %v", tc.want, err)
			}
		})
	}

	t.Run("dashboard off loopback", func(t *testing.T) {
		for addr, ok := range map[string]bool{"": true, "off": true, "127.0.0.1:6660": true, "[::1]:6660": true,
			"localhost:6660": true, "0.0.0.0:6660": false, ":6660": false, "10.0.0.5:6660": false} {
			t.Setenv("VIBEMON_WEB", addr)
			if _, err := loadServerConfig(serveConfigFile(t, nil)); (err == nil) != ok {
				t.Errorf("VIBEMON_WEB=%q: %v", addr, err)
			}
		}
	})

	t.Run("accepted", func(t *testing.T) {
		cfg, err := loadServerConfig(serveConfigFile(t, nil))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.RunsPerAccount != 3 || cfg.RunInflight != 16 || cfg.MaxInflight != 4 || cfg.DrainSeconds != 100 ||
			cfg.UserInflight != 16 || cfg.KeyRuns != 32 || cfg.BodySeconds != 60 || !cfg.SpreadWindows || cfg.SpreadModel != "" {
			t.Errorf("loaded %+v", cfg)
		}
		off, err := loadServerConfig(serveConfigFile(t, func(d map[string]any) { d["spreadWindows"] = false }))
		if err != nil || off.SpreadWindows {
			t.Errorf("spreadWindows false: %+v %v", off, err)
		}
		missing, err := loadServerConfig(filepath.Join(t.TempDir(), "none.json"))
		if err != nil || missing.Listen != ":6661" || missing.MaxInflight != 64 {
			t.Errorf("no file is the defaults: %+v %v", missing, err)
		}
	})
}

// SIGTERM (here: the context) stops accepting and lets a request in flight finish.
func TestServeDrainsOnShutdown(t *testing.T) {
	s, _ := testServe(t)
	s.mon = newServerMonitor()
	entered, release := make(chan struct{}), make(chan struct{})
	s.backend = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.Write([]byte("first part "))
		http.NewResponseController(w).Flush()
		close(entered)
		<-release
		w.Write([]byte("the rest"))
	})
	public, _ := net.Listen("tcp", "127.0.0.1:0")
	ops, _ := net.Listen("tcp", "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.run(ctx, context.Background(), public, ops) }()

	body := make(chan string, 1)
	go func() {
		req, _ := http.NewRequest("POST", "http://"+public.Addr().String()+"/v1/messages", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+claudeToken())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			body <- err.Error()
			return
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		body <- string(raw)
	}()
	<-entered
	if resp, err := http.Get("http://" + ops.Addr().String() + "/healthz"); err != nil || resp.StatusCode != 200 {
		t.Fatalf("healthz: %v", err)
	}
	cancel()
	// The drain has begun once the public listener stops accepting; serve must still be waiting.
	for deadline := time.Now().Add(5 * time.Second); ; {
		c, err := net.Dial("tcp", public.Addr().String())
		if err != nil {
			break
		}
		c.Close()
		if time.Now().After(deadline) {
			t.Fatal("the public listener still accepts after SIGTERM")
		}
	}
	select {
	case err := <-done:
		t.Fatalf("serve returned with a stream in flight: %v", err)
	default:
	}
	close(release)
	if got := <-body; got != "first part the rest" {
		t.Errorf("the stream was cut: %q", got)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// The run table is on disk, and the process ends holding the poll and the vault.
	raw, err := os.ReadFile(runsPath())
	if err != nil || !strings.Contains(string(raw), testWorker) {
		t.Errorf("runs.json after the drain: %s %v", raw, err)
	}
	runtime.GC() // the lock's *os.File must stay reachable: a finalizer would release the flock
	runtime.GC()
	if _, err := vaultLock(false); err != errVaultBusy {
		t.Errorf("serve must exit holding vault.lock: %v", err)
	}
	if !s.mon.stopping.Load() || s.mon.mu.TryLock() {
		t.Error("serve must stop the poll and exit holding it")
	}
}

// ccWatch is the secret store with Claude Code's credentials off limits: a server never reads or
// writes them (8.3).
type ccWatch struct {
	secretStore
	t *testing.T
}

func (c ccWatch) read(service string) (string, error) {
	if service == ccService {
		c.t.Errorf("Claude Code's credentials were read")
	}
	return c.secretStore.read(service)
}

func (c ccWatch) write(service, secret string) error {
	if service == ccService {
		c.t.Errorf("Claude Code's credentials were written")
	}
	return c.secretStore.write(service, secret)
}

func watchCC(t *testing.T) {
	old := secrets
	secrets = ccWatch{old, t}
	t.Cleanup(func() { secrets = old })
}

func TestServeNeverReadsClaudeCodeCredentials(t *testing.T) {
	answers := map[string]http.HandlerFunc{"tok-a@x.io": limit429}
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), answers)
	watchCC(t)
	if w := send(s, kindClaude, 1); w.Code != 200 || len(stub.requests()) != 2 {
		t.Fatalf("a round trip with a limit move: %d", w.Code)
	}
	m := newServerMonitor()
	m.pollOnce(true)
}

// Nothing a stranger sends reaches the log, and a valid token's refusal logs its method and escaped
// path only: no token, secret, query or decoded newline.
func TestServeLogsCarryNoSecret(t *testing.T) {
	s, _ := testServe(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)

	for _, tok := range []string{"", "vmr1.x", "vmt_revoked", "vmt_lapsed"} {
		call(s, "POST", "/v1/messages?key=sk-ant-api03-secret", tok, nil)
	}
	s.inflight.Store(int64(s.cfg.MaxInflight))
	call(s, "POST", "/v1/messages", claudeToken(), nil)
	s.inflight.Store(0)
	if logs.Len() != 0 {
		t.Fatalf("refusals before a valid token were logged: %q", logs.String())
	}

	call(s, "POST", "/v1/x%0Ay?token=sk-ant-api03-secret", claudeToken(), nil)
	call(s, "POST", "/v1/"+strings.Repeat("a", 300), claudeToken(), nil)
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want two lines, got %q", logs.String())
	}
	if !strings.Contains(lines[0], "POST /v1/x%0Ay 404 worker="+testWorker+" refused=path") {
		t.Errorf("line %q", lines[0])
	}
	if !strings.Contains(lines[1], "/v1/"+strings.Repeat("a", 196)+" ") || strings.Contains(lines[1], strings.Repeat("a", 197)) {
		t.Errorf("a long path must be cut at 200 bytes: %q", lines[1])
	}
	for _, secret := range []string{claudeToken(), "sk-ant-api03-secret", "?"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log carries %q", secret)
		}
	}
}

// A second signal cuts the drain: streams are closed, and the exit order still runs.
func TestServeSecondSignalCutsTheDrain(t *testing.T) {
	s, _ := testServe(t)
	s.mon = newServerMonitor()
	entered := make(chan struct{})
	s.backend = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		http.NewResponseController(w).Flush()
		close(entered)
		<-r.Context().Done() // a stream that would run for minutes
	})
	public, _ := net.Listen("tcp", "127.0.0.1:0")
	ops, _ := net.Listen("tcp", "127.0.0.1:0")
	ctx, first := context.WithCancel(context.Background())
	cut, second := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.run(ctx, cut, public, ops) }()
	go func() {
		req, _ := http.NewRequest("POST", "http://"+public.Addr().String()+"/v1/messages", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+claudeToken())
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	<-entered
	first()
	second()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(runsPath()); err != nil || !strings.Contains(string(raw), testWorker) {
		t.Errorf("runs.json after a cut drain: %s %v", raw, err)
	}
	if _, err := vaultLock(false); err != errVaultBusy {
		t.Errorf("serve must exit holding vault.lock after a cut drain too: %v", err)
	}
}

// Beside a server (VIBEMON_CONFIG set, a server.json or a serve.lock in the state directory) the
// verbs name the server's ways in; elsewhere they keep the desktop's words.
func TestNoAccountsWording(t *testing.T) {
	sandbox(t)
	t.Setenv("VIBEMON_CONFIG", "")
	if out := captureStdout(t, func() { cmdList() }); !strings.Contains(out, "while Claude Code is logged in") {
		t.Errorf("desktop: %q", out)
	}
	if out := captureStdout(t, func() { cmdAddToken("t@x.io", []string{"sk-ant-oat01-x"}) }); !strings.Contains(out, "`claude auth login`") {
		t.Errorf("desktop add-token: %q", out)
	}
	server := func(name string) {
		if out := captureStdout(t, func() { cmdList() }); !strings.Contains(out, "capture --stdin") {
			t.Errorf("%s, list: %q", name, out)
		}
		if out := captureStdout(t, func() { cmdAddToken("t@x.io", []string{"sk-ant-oat01-x"}) }); !strings.Contains(out, "answers' headers") {
			t.Errorf("%s, add-token: %q", name, out)
		}
		if err := saveVault(Vault{}); err != nil {
			t.Fatal(err)
		}
	}
	saveVault(Vault{})
	t.Setenv("VIBEMON_CONFIG", "/config/server.json")
	server("VIBEMON_CONFIG")
	t.Setenv("VIBEMON_CONFIG", "")
	os.MkdirAll(stateDir(), 0o700)
	os.WriteFile(filepath.Join(stateDir(), "serve.lock"), nil, 0o600)
	server("serve.lock")
}
