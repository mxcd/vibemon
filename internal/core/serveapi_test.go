package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/model"
)

// quietServe is a Serve whose monitor is stopped: the poll an account operation asks for would save
// its own copy of the vault back.
func quietServe(t *testing.T) *Serve {
	t.Helper()
	sandbox(t)
	s := &Serve{server: newServer(&serverConfig{})}
	s.server.mon = newServerMonitor()
	s.server.mon.stop()
	return s
}

// What moves an account from a Mac to a server (README, "Moving accounts to a server"): the
// claudeAiOauth object of the Mac's vault entry under the key Claude Code's .credentials.json uses.
// Only that object is read; any other key of the blob (mcpOAuth) is never stored.
func TestAddClaudeLoginTakesTheCredentialsJSON(t *testing.T) {
	s := quietServe(t)
	profileServer(t, "u-srv", "srv@x.io")
	expires := time.Now().Add(6 * time.Hour).UnixMilli()
	raw := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"sk-ant-oat01-A","refreshToken":"sk-ant-ort01-R","expiresAt":%d,`+
		`"refreshTokenExpiresAt":%d,"scopes":["user:inference","user:profile"],"subscriptionType":"max","rateLimitTier":"default_claude_max_20x"},`+
		`"mcpOAuth":{"server|abc":{"accessToken":"mcp-secret"}}}`, expires, expires+1)
	var asked []string
	key, err := s.AddClaudeLogin([]byte(raw), func(key string, exists bool) error {
		asked = append(asked, fmt.Sprintf("%s %v", key, exists))
		return nil
	})
	if err != nil || key != "u-srv" || !slices.Equal(asked, []string{"u-srv false"}) {
		t.Fatalf("filed %q, asked %v: %v", key, asked, err)
	}
	v, _ := loadVault()
	want := OAuth{AccessToken: "sk-ant-oat01-A", RefreshToken: "sk-ant-ort01-R", ExpiresAt: expires, RefreshTokenExpiresAt: expires + 1,
		Scopes: []string{"user:inference", "user:profile"}, SubscriptionType: "max", RateLimitTier: "default_claude_max_20x"}
	if a := v["u-srv"]; a == nil || a.Email != "srv@x.io" || !reflect.DeepEqual(a.OAuth, want) {
		t.Fatalf("vault entry: %+v", a)
	}
	stored, _ := json.Marshal(v)
	if strings.Contains(string(stored), "mcp") {
		t.Fatalf("an MCP token reached the vault: %s", stored)
	}
}

// A codex auth.json as it lies in a pooled home on the Mac is filed into the server's home of that
// login byte for byte.
func TestAddCodexLoginTakesTheAuthJSON(t *testing.T) {
	s := quietServe(t)
	homes := codexHomes(t)
	usageByToken(t, map[string]string{"tok-moved": "moved@x.io"})
	raw := []byte(`{"OPENAI_API_KEY":null,"tokens":{"id_token":"id","access_token":"tok-moved","refresh_token":"rt","account_id":"acct"},"last_refresh":"2026-12-02T10:00:00Z"}`)
	var asked []string
	key, err := s.AddCodexLogin(raw, "Moved@x.io", func(key string, exists bool) error {
		asked = append(asked, fmt.Sprintf("%s %v", key, exists))
		return nil
	})
	if err != nil || key != "codex:moved@x.io" || !slices.Equal(asked, []string{"codex:moved@x.io false"}) {
		t.Fatalf("filed %q, asked %v: %v", key, asked, err)
	}
	if got, _ := os.ReadFile(filepath.Join(homes, "moved@x.io", "auth.json")); string(got) != string(raw) {
		t.Fatalf("the home holds %s", got)
	}
}

// Review round 2, A (proof N3): the server's removal of a ChatGPT account deletes its login, so no
// later filing finds it in the home.
func TestServerRemoveDeletesTheChatGPTLogin(t *testing.T) {
	s := quietServe(t)
	home := codexHome("d@x.io")
	writeCodexAuth(t, home, fakeJWT("d", time.Now().Add(time.Hour)))
	if err := saveVault(Vault{"codex:d@x.io": {UUID: "codex:d@x.io", Kind: kindCodex, Email: "d@x.io"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove("codex:d@x.io"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "auth.json")); !os.IsNotExist(err) {
		t.Fatal("the removal left the login in the home")
	}
}

// Review round 2, G: the server's removal fails closed when vault.lock cannot be taken.
func TestRemoveFailsClosedWithoutTheLock(t *testing.T) {
	s := quietServe(t)
	if err := saveVault(Vault{"key:k1": {UUID: "key:k1", Email: "k1", APIKey: "sk-ant-api03-k"}}); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(stateDir(), "vault.lock")
	_ = os.Remove(lockPath)
	if err := os.Mkdir(lockPath, 0o700); err != nil { // a lock that cannot be opened
		t.Fatal(err)
	}
	if err := s.Remove("key:k1"); err == nil {
		t.Fatal("removed without vault.lock")
	}
	if v, _ := loadVault(); v["key:k1"] == nil {
		t.Fatal("the account went without the lock")
	}
}

// Review round 4, finding 3: a ChatGPT login posted again after the server refreshed it is refused
// and the home keeps the newer login; a login refreshed later still replaces it.
func TestAnOlderChatGPTLoginIsRefused(t *testing.T) {
	s := quietServe(t)
	homes := codexHomes(t)
	usageByToken(t, map[string]string{"tok-0": "moved@x.io", "tok-1": "moved@x.io", "tok-2": "moved@x.io"})
	login := func(access, refreshed string) []byte {
		return []byte(`{"tokens":{"access_token":"` + access + `","refresh_token":"rt-` + access + `","account_id":"acct"},"last_refresh":"` + refreshed + `"}`)
	}
	admit := func(string, bool) error { return nil }
	if _, err := s.AddCodexLogin(login("tok-0", "2026-12-02T10:00:00Z"), "", admit); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(homes, "moved@x.io", "auth.json")
	refreshed := login("tok-1", "2026-12-02T11:00:00Z") // what the proxy's refresh wrote
	if err := os.WriteFile(path, refreshed, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddCodexLogin(login("tok-0", "2026-12-02T10:00:00Z"), "", admit); !errors.Is(err, model.ErrInvalid) ||
		!strings.Contains(err.Error(), "newer login of moved@x.io") {
		t.Fatalf("the first login posted again: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(refreshed) {
		t.Fatalf("the home holds %s", got)
	}
	if _, err := s.AddCodexLogin(login("tok-2", "2026-12-02T12:00:00Z"), "", admit); err != nil {
		t.Fatalf("a later login: %v", err)
	}
}

func TestRefreshedLater(t *testing.T) {
	for _, c := range []struct {
		held, incoming string
		later          bool
	}{
		{`{"last_refresh":"2026-12-02T11:00:00Z"}`, `{"last_refresh":"2026-12-02T10:00:00Z"}`, true},
		{`{"last_refresh":"2026-12-02T10:00:00Z"}`, `{"last_refresh":"2026-12-02T10:00:00Z"}`, false},
		{`{"last_refresh":"2026-12-02T10:00:00Z"}`, `{"last_refresh":"2026-12-02T11:00:00Z"}`, false},
		{`{"last_refresh":"2026-12-02T10:00:00Z"}`, `{"tokens":{}}`, true},
		{`{"tokens":{}}`, `{"last_refresh":"2026-12-02T10:00:00Z"}`, false},
		{`not json`, `{"last_refresh":"2026-12-02T10:00:00Z"}`, false},
	} {
		if got := refreshedLater([]byte(c.held), []byte(c.incoming)); got != c.later {
			t.Errorf("refreshedLater(%s, %s) = %v", c.held, c.incoming, got)
		}
	}
}
