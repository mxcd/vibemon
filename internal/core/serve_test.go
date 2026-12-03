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

const (
	claudeKeyID = "claude-1"
	codexKeyID  = "codex-1"
)

var (
	claudeSecret = strings.Repeat("c", 32)
	codexSecret  = strings.Repeat("x", 40)
	serveNow     = time.Unix(1_800_000_000, 0)
)

// writeSecret writes a secret file with mode 0600 into dir.
func writeSecret(t *testing.T, dir, name, value string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(value), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// serveConfigFile writes a server.json with a Claude and a Codex endpoint; edit may change the
// document before it is written.
func serveConfigFile(t *testing.T, edit func(doc map[string]any)) string {
	t.Helper()
	dir := t.TempDir()
	doc := map[string]any{
		"listen": "127.0.0.1:0", "ops": "127.0.0.1:0", "maxInflight": 4,
		"endpoints": []any{
			map[string]any{"keyId": claudeKeyID, "harness": "claude", "secretFile": writeSecret(t, dir, "claude", claudeSecret+"\n", 0o600),
				"holo": map[string]any{"url": "https://holo.example.org/", "endpointId": "6f1d2a7b-0d4f-4c0b-9a57-8a53e0010001",
					"keyFile": writeSecret(t, dir, "holo-claude", "holo-key-claude\n", 0o400)}},
			map[string]any{"keyId": codexKeyID, "harness": "codex", "secretFile": writeSecret(t, dir, "codex", codexSecret, 0o600)},
		},
	}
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

// testServe is a server on the standard configuration whose backend counts what reaches it.
func testServe(t *testing.T) (*server, *int) {
	t.Helper()
	sandbox(t)
	cfg, err := loadServerConfig(serveConfigFile(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(cfg)
	s.now = func() time.Time { return serveNow }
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

func claudeToken() string {
	return signRunToken([]byte(claudeSecret), claudeKeyID, testWorker, serveNow.Add(time.Hour))
}

func codexToken() string {
	return signRunToken([]byte(codexSecret), codexKeyID, testWorker, serveNow.Add(time.Hour))
}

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
	expired := signRunToken([]byte(claudeSecret), claudeKeyID, testWorker, serveNow.Add(-time.Minute))
	busy := func(s *server) { s.inflight.Store(int64(s.cfg.MaxInflight)) }
	ended := func(s *server) { s.setEnded(s.cfg.endpointOf[claudeKeyID], []string{testWorker}) }
	runBusy := func(s *server) {
		s.runs[testWorker] = &run{KeyID: claudeKeyID, Expires: serveNow.Add(time.Hour).Unix(), inflight: s.cfg.RunInflight}
	}
	codexBusy := func(s *server) {
		s.runs[testWorker] = &run{KeyID: codexKeyID, Expires: serveNow.Add(time.Hour).Unix(), inflight: s.cfg.RunInflight}
	}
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
		{row: "5 unknown key", method: "POST", target: "/v1/messages", token: signRunToken([]byte(claudeSecret), "k9", testWorker, serveNow.Add(time.Hour)), status: 401, reason: "unknown-key", harness: "claude"},
		{row: "6 mac", method: "POST", target: "/v1/messages", token: signRunToken([]byte(codexSecret), claudeKeyID, testWorker, serveNow.Add(time.Hour)), status: 401, reason: "mac", harness: "claude"},
		{row: "7 expired", method: "POST", target: "/backend-api/codex/responses", token: expired, status: 401, reason: "expired", harness: "codex"},
		{row: "8 ended", method: "POST", target: "/v1/messages", token: claudeToken(), setup: ended, status: 401, reason: "ended", harness: "claude"},
		{row: "8 ended before the harness", method: "POST", target: "/backend-api/codex/responses", token: claudeToken(), setup: ended, status: 401, reason: "ended", harness: "codex"},
		{row: "8 another endpoint's list", method: "POST", target: "/backend-api/codex/responses", token: codexToken(), setup: ended, status: 503, reason: "no-account", harness: "codex", retryAfter: "60", reachesBackend: true, logged: true},
		{row: "9 harness", method: "POST", target: "/backend-api/codex/responses", token: claudeToken(), status: 401, reason: "harness", harness: "codex", logged: true},
		{row: "9 harness before the upgrade", method: "GET", target: "/backend-api/codex/responses", token: claudeToken(), edit: upgrade, status: 401, reason: "harness", harness: "codex", logged: true},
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

// An endpoint's tokens open its own harness's paths only, and the refusal has that path's shape.
func TestServeHarnessOfTheToken(t *testing.T) {
	s, _ := testServe(t)
	w := call(s, "POST", "/v1/messages", codexToken(), nil)
	if w.Code != 401 || !strings.Contains(w.Body.String(), `"type":"authentication_error"`) {
		t.Errorf("codex token on Claude's path: %d %s", w.Code, w.Body)
	}
	w = call(s, "POST", "/backend-api/codex/responses", claudeToken(), nil)
	if w.Code != 401 || !strings.Contains(w.Body.String(), `"code":"harness"`) {
		t.Errorf("claude token on codex's path: %d %s", w.Code, w.Body)
	}
	// The token in x-api-key, as ANTHROPIC_API_KEY sends it, is admitted the same.
	w = call(s, "POST", "/v1/messages", "", func(r *http.Request) { r.Header.Set("X-Api-Key", claudeToken()) })
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("x-api-key: %d %s", w.Code, w.Body)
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
	endpoint := func(doc map[string]any, i int) map[string]any { return doc["endpoints"].([]any)[i].(map[string]any) }
	holo := func(doc map[string]any) map[string]any { return endpoint(doc, 0)["holo"].(map[string]any) }
	secretFile := func(doc map[string]any, value string, mode os.FileMode) string {
		return writeSecret(t, filepath.Dir(endpoint(doc, 1)["secretFile"].(string)), fmt.Sprintf("s%d", time.Now().UnixNano()), value, mode)
	}
	for _, tc := range []struct {
		name, want string
		edit       func(map[string]any)
	}{
		{"unknown field", "unknown field", func(d map[string]any) { d["listn"] = ":1" }},
		{"no endpoints", "endpoints", func(d map[string]any) { d["endpoints"] = []any{} }},
		{"short secret", "at least 32", func(d map[string]any) {
			endpoint(d, 1)["secretFile"] = secretFile(d, strings.Repeat("a", 31)+"\n", 0o600)
		}},
		{"world-readable secret", "readable by others", func(d map[string]any) { endpoint(d, 1)["secretFile"] = secretFile(d, claudeSecret, 0o644) }},
		{"missing secret file", "endpoints[1].secretFile", func(d map[string]any) { endpoint(d, 1)["secretFile"] = "/nonexistent/secret" }},
		{"duplicate key id", "configured twice", func(d map[string]any) { endpoint(d, 1)["keyId"] = claudeKeyID }},
		{"bad key id", "endpoints[1].keyId", func(d map[string]any) { endpoint(d, 1)["keyId"] = "a.b" }},
		{"bad harness", "endpoints[1].harness", func(d map[string]any) { endpoint(d, 1)["harness"] = "opencode" }},
		{"holo without endpointId", "all required", func(d map[string]any) { delete(holo(d), "endpointId") }},
		{"endpointId no UUID", "no UUID", func(d map[string]any) { holo(d)["endpointId"] = "endpoint-1" }},
		{"url with /api/v1", "holo.url", func(d map[string]any) { holo(d)["url"] = "https://h/api/v1" }},
		{"url with a path", "holo.url", func(d map[string]any) { holo(d)["url"] = "https://h/x" }},
		{"url of ftp", "holo.url", func(d map[string]any) { holo(d)["url"] = "ftp://h" }},
		{"url with a query", "holo.url", func(d map[string]any) { holo(d)["url"] = "https://h?x=1" }},
		{"url with user info", "holo.url", func(d map[string]any) { holo(d)["url"] = "https://u:p@h" }},
		{"empty key file", "is empty", func(d map[string]any) { holo(d)["keyFile"] = secretFile(d, " \n", 0o600) }},
		{"world-readable key file", "readable by others", func(d map[string]any) { holo(d)["keyFile"] = secretFile(d, "k", 0o604) }},
		{"one endpointId, another keyFile", "configured twice", func(d map[string]any) {
			e := endpoint(d, 1)
			e["harness"] = "claude"
			e["holo"] = map[string]any{"url": holo(d)["url"], "endpointId": holo(d)["endpointId"], "keyFile": secretFile(d, "other", 0o600)}
		}},
		{"one endpointId, another harness", "configured twice", func(d map[string]any) {
			endpoint(d, 1)["holo"] = map[string]any{"url": holo(d)["url"], "endpointId": holo(d)["endpointId"], "keyFile": holo(d)["keyFile"]}
		}},
		{"runInflight 0", "runInflight", func(d map[string]any) { d["runInflight"] = 0 }},
		{"userInflight 0", "userInflight", func(d map[string]any) { d["userInflight"] = 0 }},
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
		var paths []string
		for _, u := range []string{"https://h", "https://h/"} {
			cfg, err := loadServerConfig(serveConfigFile(t, func(d map[string]any) {
				holo(d)["url"] = u
				// A rotation: a second key id of the same endpoint with the same holo block.
				second := map[string]any{"keyId": "claude-2", "harness": "claude", "secretFile": endpoint(d, 0)["secretFile"], "holo": holo(d)}
				d["endpoints"] = append(d["endpoints"].([]any), second)
			}))
			if err != nil {
				t.Fatal(err)
			}
			h := cfg.Endpoints[0].Holo
			paths = append(paths, h.grantsURL())
			if h.key != "holo-key-claude" || string(cfg.secrets[claudeKeyID]) != claudeSecret || cfg.harness[codexKeyID] != kindCodex ||
				cfg.RunsPerAccount != 3 || cfg.RunInflight != 16 || cfg.MaxInflight != 4 || cfg.DrainSeconds != 100 ||
				cfg.UserInflight != 16 || cfg.BodySeconds != 60 {
				t.Errorf("loaded %+v, key %q", cfg, h.key)
			}
		}
		want := "https://h/api/v1/vibemon-endpoints/6f1d2a7b-0d4f-4c0b-9a57-8a53e0010001/grants"
		if paths[0] != want || paths[1] != want {
			t.Errorf("grants URLs %v, want %s", paths, want)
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

	forged := signRunToken([]byte(codexSecret), claudeKeyID, testWorker, serveNow.Add(time.Hour))
	for _, tok := range []string{"", "vmr1.x", forged, signRunToken([]byte(claudeSecret), claudeKeyID, testWorker, serveNow.Add(-time.Hour))} {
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
	for _, secret := range []string{claudeSecret, codexSecret, claudeToken(), "sk-ant-api03-secret", "holo-key-claude", "?"} {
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
