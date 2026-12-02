package core

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// handoverVault is a Mac's vault: Claude Code's login a@x.io (active), a parked login b@x.io with a
// reserve, a token-only c@x.io, an API key and a pooled ChatGPT login, with some history.
func handoverVault(t *testing.T) (Vault, string) {
	t.Helper()
	sandbox(t)
	v := claudeLogins("a@x.io", "b@x.io")
	v["u-c@x.io"] = &Account{UUID: "u-c@x.io", Email: "c@x.io", HeadlessToken: "sk-ant-oat01-c"}
	v["key:k1"] = &Account{UUID: "key:k1", Email: "k1", APIKey: "sk-ant-api03-k"}
	v["codex:d@x.io"] = &Account{UUID: "codex:d@x.io", Kind: kindCodex, Email: "d@x.io"}
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if err := secrets.write(ccService, `{"claudeAiOauth":{"accessToken":"tok-a@x.io","refreshToken":"rt-a@x.io"},"mcpOAuth":{"x":1}}`); err != nil {
		t.Fatal(err)
	}
	if err := savePrefs(prefs{Reserve: map[string]float64{"u-b@x.io": 30}}); err != nil {
		t.Fatal(err)
	}
	home := codexHome("d@x.io")
	writeCodexAuth(t, home, fakeJWT("d", time.Now().Add(time.Hour)))
	if err := recordHistory(map[string]Usage{"u-b@x.io": {Session: Gauge{Label: "Session", Percent: 12}}, "u-a@x.io": {Session: Gauge{Label: "Session", Percent: 50}}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	return v, home
}

// The bundle holds every account but Claude Code's own login, the pooled login's auth.json, the
// history of the handed-over accounts and their reserves.
func TestHandoverBundleLeavesTheLoginOut(t *testing.T) {
	v, _ := handoverVault(t)
	bundle, releases, err := handoverOf(v, nil)
	for _, release := range releases {
		release()
	}
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, account := range bundle.Accounts {
		keys = append(keys, account.Entry.UUID)
		if account.Entry.UUID == "codex:d@x.io" && !strings.Contains(string(account.CodexAuth), `"refresh_token": "rt-1"`) {
			t.Errorf("the pooled login's auth.json: %s", account.CodexAuth)
		}
	}
	if strings.Join(keys, " ") != "u-b@x.io u-c@x.io codex:d@x.io key:k1" && len(keys) != 4 {
		t.Fatalf("handed over %v", keys)
	}
	for _, key := range keys {
		if key == "u-a@x.io" {
			t.Fatal("Claude Code's own login is in the bundle")
		}
	}
	if len(bundle.History) != 1 || bundle.History[0].Account != "u-b@x.io" {
		t.Fatalf("history: %+v", bundle.History)
	}
	if bundle.Reserves["u-b@x.io"] != 30 {
		t.Fatalf("reserves: %v", bundle.Reserves)
	}
}

// A server files the bundle as it came: the vault entries with their tokens, the ChatGPT login in its
// home, the reserves; a bundle of another version or with an unknown field is refused.
func TestImportHandoverFilesTheAccounts(t *testing.T) {
	v, _ := handoverVault(t)
	bundle, releases, err := handoverOf(v, []string{"b@x.io", "d@x.io"})
	for _, release := range releases {
		release()
	}
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(bundle)
	sandbox(t) // the server: another state directory, an empty vault
	handover, err := ParseHandover(raw)
	if err != nil {
		t.Fatal(err)
	}
	s := &Serve{server: newServer(&serverConfig{})}
	s.server.mon = newServerMonitor()
	keys, err := s.ImportHandover(handover)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(keys, " ") != "u-b@x.io codex:d@x.io" {
		t.Fatalf("filed %v", keys)
	}
	filed, _ := loadVault()
	if filed["u-b@x.io"].OAuth.RefreshToken != "rt-b@x.io" || filed["codex:d@x.io"] == nil {
		t.Fatalf("the server's vault: %+v", filed)
	}
	if auth, err := os.ReadFile(filepath.Join(codexHome("d@x.io"), "auth.json")); err != nil || !strings.Contains(string(auth), "rt-1") {
		t.Fatalf("the server's Codex home: %s, %v", auth, err)
	}
	if loadPrefs().reserve("u-b@x.io") != 30 {
		t.Fatal("the reserve did not come along")
	}
	for name, edit := range map[string]string{
		"another version":  strings.Replace(string(raw), `"version":1`, `"version":2`, 1),
		"an unknown field": strings.Replace(string(raw), `"version":1`, `"version":1,"extra":true`, 1),
	} {
		if _, err := ParseHandover([]byte(edit)); err == nil {
			t.Errorf("%s was read", name)
		}
	}
}

// The Mac forgets the accounts only after the server answered 2xx, and leaves the pooled login's
// home without a login it could refresh; a refusal forgets nothing.
func TestHandoverForgetsOnlyAfterTheServerStoredThem(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusOK} {
		_, home := handoverVault(t)
		free, _ := net.Listen("tcp", "127.0.0.1:0")
		t.Setenv("VIBEMON_PROXY_ADDR", free.Addr().String())
		free.Close()
		var received handoverBundle
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			json.Unmarshal(raw, &received)
			if r.URL.Path != HandoverPath || r.Header.Get("Authorization") != "Bearer vmk_test" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(status)
		}))
		t.Setenv("VIBEMON_SERVER_KEY", "vmk_test")
		err := cmdHandover([]string{"--server", server.URL, "--yes"})
		server.Close()
		v, _ := loadVault()
		if status != http.StatusOK {
			if err == nil || len(v) != 5 {
				t.Fatalf("a refused handover: %v, vault %d", err, len(v))
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(received.Accounts) != 4 || len(v) != 1 || v["u-a@x.io"] == nil {
			t.Fatalf("after the handover: sent %d, the vault keeps %v", len(received.Accounts), v)
		}
		if _, err := os.Stat(filepath.Join(home, "auth.json")); !os.IsNotExist(err) {
			t.Fatal("the pooled home still holds its login")
		}
		if raw, _ := secrets.read(ccService); !strings.Contains(string(raw), "mcpOAuth") {
			t.Fatal("Claude Code's own credentials were touched")
		}
	}
}
