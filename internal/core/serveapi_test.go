package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	filing, err := s.AddClaudeLogin([]byte(raw), func(key string, exists bool) error {
		asked = append(asked, fmt.Sprintf("%s %v", key, exists))
		return nil
	})
	if err != nil || filing.Key != "u-srv" || !slices.Equal(asked, []string{"u-srv false"}) {
		t.Fatalf("filed %+v, asked %v: %v", filing, asked, err)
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
	filing, err := s.AddCodexLogin(raw, "Moved@x.io", func(key string, exists bool) error {
		asked = append(asked, fmt.Sprintf("%s %v", key, exists))
		return nil
	})
	if err != nil || filing.Key != "codex:moved@x.io" || !slices.Equal(asked, []string{"codex:moved@x.io false"}) {
		t.Fatalf("filed %+v, asked %v: %v", filing, asked, err)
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

// Review round 5, finding 2: the undo of an add puts back what the add replaced, the token-only entry
// a login absorbed included, and keeps a login the server refreshed since.
func TestUndoPutsBackOnlyWhatTheAddBrought(t *testing.T) {
	s := quietServe(t)
	profileServer(t, "u-srv", "srv@x.io")
	admit := func(string, bool) error { return nil }
	tokenOnly := &Account{UUID: "srv@x.io", Email: "srv@x.io", Label: "srv@x.io", HeadlessToken: "sk-ant-oat01-held"}
	if err := saveVault(Vault{"srv@x.io": tokenOnly}); err != nil {
		t.Fatal(err)
	}
	login := func(access string) []byte {
		return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":"R-%s","expiresAt":%d}}`, access, access, time.Now().Add(6*time.Hour).UnixMilli()))
	}
	filing, err := s.AddClaudeLogin(login("A1"), admit)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := loadVault(); v["u-srv"] == nil || v["u-srv"].HeadlessToken != "sk-ant-oat01-held" || v["srv@x.io"] != nil {
		t.Fatalf("the login did not absorb the token: %v", v)
	}
	if err := filing.Undo(); err != nil {
		t.Fatal(err)
	}
	if v, _ := loadVault(); len(v) != 1 || v["srv@x.io"] == nil || v["srv@x.io"].HeadlessToken != "sk-ant-oat01-held" {
		t.Fatalf("after the undo the vault holds %v", v)
	}

	// a login the server refreshed after the add is kept, with what it absorbed
	filing, err = s.AddClaudeLogin(login("A2"), admit)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := loadVault()
	v["u-srv"].OAuth.AccessToken, v["u-srv"].OAuth.RefreshToken = "A3", "R-A3"
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if err := filing.Undo(); !errors.Is(err, errChangedSince) {
		t.Fatalf("the undo of a refreshed login: %v", err)
	}
	if v, _ := loadVault(); v["u-srv"] == nil || v["u-srv"].OAuth.RefreshToken != "R-A3" || v["u-srv"].HeadlessToken != "sk-ant-oat01-held" {
		t.Fatalf("the refreshed login went: %v", v)
	}

	// a token written over an account's own goes back to the one before
	filing, err = s.AddClaudeToken("srv@x.io", "sk-ant-oat01-new", admit)
	if err != nil || filing.Key != "u-srv" {
		t.Fatalf("token: %+v %v", filing, err)
	}
	if err := filing.Undo(); err != nil {
		t.Fatal(err)
	}
	if v, _ := loadVault(); v["u-srv"].HeadlessToken != "sk-ant-oat01-held" {
		t.Fatalf("the token after the undo: %q", v["u-srv"].HeadlessToken)
	}
}

// Review round 5, finding 2: the undo of a ChatGPT login puts back the home's auth.json, or deletes
// it for a new one, and keeps a login the proxy refreshed since.
func TestUndoOfAChatGPTLogin(t *testing.T) {
	s := quietServe(t)
	homes := codexHomes(t)
	usageByToken(t, map[string]string{"tok-0": "moved@x.io", "tok-1": "moved@x.io", "tok-2": "moved@x.io"})
	admit := func(string, bool) error { return nil }
	login := func(access, refreshed string) []byte {
		return []byte(`{"tokens":{"access_token":"` + access + `","refresh_token":"rt-` + access + `","account_id":"acct"},"last_refresh":"` + refreshed + `"}`)
	}
	path := filepath.Join(homes, "moved@x.io", "auth.json")
	first := login("tok-0", "2026-12-02T10:00:00Z")
	filing, err := s.AddCodexLogin(first, "", admit)
	if err != nil {
		t.Fatal(err)
	}
	if err := filing.Undo(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("the undo of a new login left its auth.json")
	}
	if v, _ := loadVault(); v["codex:moved@x.io"] != nil {
		t.Fatal("the undo of a new login left its vault entry")
	}
	if _, err := s.AddCodexLogin(first, "", admit); err != nil {
		t.Fatal(err)
	}
	filing, err = s.AddCodexLogin(login("tok-1", "2026-12-02T11:00:00Z"), "", admit)
	if err != nil {
		t.Fatal(err)
	}
	if err := filing.Undo(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(first) {
		t.Fatalf("the home after the undo: %s", got)
	}
	if v, _ := loadVault(); v["codex:moved@x.io"] == nil {
		t.Fatal("the undo dropped the account it found")
	}
	filing, err = s.AddCodexLogin(login("tok-1", "2026-12-02T11:00:00Z"), "", admit)
	if err != nil {
		t.Fatal(err)
	}
	refreshed := login("tok-2", "2026-12-02T12:00:00Z") // what the proxy's refresh wrote
	if err := os.WriteFile(path, refreshed, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := filing.Undo(); !errors.Is(err, errChangedSince) {
		t.Fatalf("the undo of a refreshed login: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(refreshed) {
		t.Fatalf("the refreshed login went: %s", got)
	}
}

// Review round 5, finding 2: the server's path spends no grant: a login inside the refresh window is
// refused before anything is asked upstream.
func TestTheServerRefreshesNoLoginItIsSent(t *testing.T) {
	s := quietServe(t)
	seen, _ := profileServer(t, "u-srv", "srv@x.io")
	soon := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"A1","refreshToken":"R1","expiresAt":%d}}`, time.Now().Add(2*time.Minute).UnixMilli())
	if _, err := s.AddClaudeLogin([]byte(soon), func(string, bool) error { return nil }); err == nil ||
		!strings.Contains(err.Error(), "expires within 5 minutes") || len(*seen) != 0 {
		t.Fatalf("a login inside the refresh window: %v, profile asked %d times", err, len(*seen))
	}
}

// Review round 6, finding 1: the undo of a setup-token written into an existing login puts back the
// token only: the login the poll refreshed in the same entry meanwhile stays.
func TestUndoOfATokenKeepsARefreshedLogin(t *testing.T) {
	s := quietServe(t)
	login := &Account{UUID: "u-srv", Email: "srv@x.io", Label: "srv@x.io", HeadlessToken: "sk-ant-oat01-old",
		OAuth: OAuth{AccessToken: "A0", RefreshToken: "R0", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}}
	if err := saveVault(Vault{"u-srv": login}); err != nil {
		t.Fatal(err)
	}
	filing, err := s.AddClaudeToken("srv@x.io", "sk-ant-oat01-new", func(string, bool) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	v, _ := loadVault()
	v["u-srv"].OAuth.AccessToken, v["u-srv"].OAuth.RefreshToken = "A1", "R1" // the poll refreshed the login
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if err := filing.Undo(); err != nil {
		t.Fatal(err)
	}
	if v, _ := loadVault(); v["u-srv"].HeadlessToken != "sk-ant-oat01-old" || v["u-srv"].OAuth.RefreshToken != "R1" {
		t.Fatalf("after the undo: token %q, refresh token %q", v["u-srv"].HeadlessToken, v["u-srv"].OAuth.RefreshToken)
	}
}

// Review round 6, finding 2, against core: two adds of one key undone the last first leave the vault
// as the first found it; an API key's budget goes back with it.
func TestTwoAddsOfAKeyUndoneLastFirst(t *testing.T) {
	s := quietServe(t)
	admit := func(string, bool) error { return nil }
	first, err := s.AddAPIKey(kindClaude, "twice", "sk-ant-api03-a", 5, admit)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.AddAPIKey(kindClaude, "twice", "sk-ant-api03-b", 9, admit)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Undo(); err != nil {
		t.Fatal(err)
	}
	if v, _ := loadVault(); v["key:twice"] == nil || v["key:twice"].APIKey != "sk-ant-api03-a" || v["key:twice"].BudgetUSD != 5 {
		t.Fatalf("after the second undo: %+v", v["key:twice"])
	}
	if err := first.Undo(); err != nil {
		t.Fatal(err)
	}
	if v, _ := loadVault(); v["key:twice"] != nil {
		t.Fatalf("after both undos the vault holds %+v", v["key:twice"])
	}
}

// Review round 6, finding 3: a login that crosses into the refresh window while the profile is looked
// up is refused, not refreshed.
func TestALoginThatExpiresDuringTheLookupIsRefused(t *testing.T) {
	s := quietServe(t)
	refreshes := 0
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		refreshes++
		fmt.Fprint(w, `{"access_token":"FRESH","refresh_token":"R2","expires_in":28800}`)
	}))
	t.Cleanup(tokens.Close)
	oldToken := tokenURL
	tokenURL = tokens.URL
	t.Cleanup(func() { tokenURL = oldToken })
	expires := time.Now().Add(5*time.Minute + 200*time.Millisecond)
	profiles := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(time.Until(expires.Add(-5*time.Minute + 100*time.Millisecond))) // the lookup takes the login inside the window
		fmt.Fprint(w, `{"account":{"uuid":"u-srv","email":"srv@x.io"},"organization":{}}`)
	}))
	t.Cleanup(profiles.Close)
	oldProfile := profileURL
	profileURL = profiles.URL
	t.Cleanup(func() { profileURL = oldProfile })
	raw := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"A1","refreshToken":"R1","expiresAt":%d}}`, expires.UnixMilli())
	if _, err := s.AddClaudeLogin([]byte(raw), func(string, bool) error { return nil }); err == nil ||
		!strings.Contains(err.Error(), "expires within 5 minutes") || refreshes != 0 {
		t.Fatalf("a login that crossed the line during the lookup: %v, refreshed %d times", err, refreshes)
	}
	if v, _ := loadVault(); len(v) != 0 {
		t.Fatalf("the vault holds %v", v)
	}
}

// Codex's review of round 6: an adopt that wrote over a home's login and then failed to register
// the account puts the login it found back, so a failed add never costs the server that login.
func TestAFailedAdoptPutsTheHomesLoginBack(t *testing.T) {
	s := quietServe(t)
	homes := codexHomes(t)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls > 1 { // the identification passes, the registration after the write fails
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, `{"email":"moved@x.io","plan_type":"pro","rate_limit":{}}`)
	}))
	t.Cleanup(srv.Close)
	old := codexUsageURL
	codexUsageURL = srv.URL
	t.Cleanup(func() { codexUsageURL = old })
	path := filepath.Join(homes, "moved@x.io", "auth.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	held := []byte(`{"tokens":{"access_token":"tok-0","refresh_token":"rt-0","account_id":"acct"},"last_refresh":"2026-12-02T10:00:00Z"}`)
	if err := os.WriteFile(path, held, 0o600); err != nil {
		t.Fatal(err)
	}
	incoming := []byte(`{"tokens":{"access_token":"tok-1","refresh_token":"rt-1","account_id":"acct"},"last_refresh":"2026-12-02T11:00:00Z"}`)
	if _, err := s.AddCodexLogin(incoming, "", func(string, bool) error { return nil }); err == nil {
		t.Fatal("the add went through although the registration failed")
	}
	if got, _ := os.ReadFile(path); string(got) != string(held) {
		t.Fatalf("the home after the failed add: %s", got)
	}
}

// The path cmd/vibemon takes starts from loadState: a torn runs.json is set aside and serve opens; a
// torn vault refuses the start and gives serve.lock back, so the next start after the mend opens.
func TestOpenServeStartsFromItsState(t *testing.T) {
	sandbox(t)
	captureLog(t)
	open := func() (*Serve, error) {
		return OpenServe(&ServeOptions{WithKeys: true, Listen: "127.0.0.1:0", Ops: "127.0.0.1:0"})
	}
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runsPath(), []byte(`{"runs": {"torn`), 0o600); err != nil {
		t.Fatal(err)
	}
	engine, err := open()
	if err != nil {
		t.Fatalf("a torn runs.json must not stop serve: %v", err)
	}
	engine.Close()
	if aside, _ := filepath.Glob(runsPath() + ".corrupt-*"); len(aside) != 1 {
		t.Fatalf("the torn runs.json is set aside: %v", aside)
	}

	if err := secrets.write(vaultService, `{torn`); err != nil {
		t.Fatal(err)
	}
	if _, err := open(); err == nil || !strings.Contains(err.Error(), "vault is corrupt") {
		t.Fatalf("a torn vault must refuse the start: %v", err)
	}
	if err := secrets.write(vaultService, `{}`); err != nil {
		t.Fatal(err)
	}
	engine, err = open()
	if err != nil {
		t.Fatalf("a refused start gives serve.lock back: %v", err)
	}
	engine.Close()
}

// Run reads every endpoint's ended runs before the public listener admits: the first request of a
// run holo ended is refused although runs.json never held it.
func TestServeRunReadsGrantsBeforeAdmitting(t *testing.T) {
	stub := &holoStub{grants: map[string]func() (int, string){holoEndpointX: grantsOf(200, testWorker), holoEndpointY: grantsOf(200)}}
	path := holoServeConfig(t, stub)
	t.Setenv("VIBEMON_WEB", "off")
	engine, err := OpenServe(&ServeOptions{ConfigPath: path, Listen: "127.0.0.1:0", Ops: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	cut, cutNow := context.WithCancel(context.Background())
	defer cutNow()
	done := make(chan error, 1)
	go func() { done <- engine.Run(ctx, cut) }()

	token := signRunToken([]byte(claudeSecret), claudeKeyID, testWorker, time.Now().Add(time.Hour))
	request, _ := http.NewRequest("POST", "http://"+engine.PublicAddress+"/v1/messages", strings.NewReader(`{}`))
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := (&http.Client{Timeout: 20 * time.Second}).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 401 || !strings.Contains(string(body), "ended") {
		t.Fatalf("the first request of an ended run: %d %s", response.StatusCode, body)
	}

	stop()
	cutNow()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("serve did not stop")
	}
}
