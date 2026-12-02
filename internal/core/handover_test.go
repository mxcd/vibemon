package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

func bundleKeys(bundle *handoverBundle) []string {
	var keys []string
	for _, account := range bundle.Accounts {
		keys = append(keys, account.Entry.UUID)
	}
	return keys
}

func gather(t *testing.T, v Vault, emails []string) *handoverBundle {
	t.Helper()
	bundle, releases, err := handoverOf(v, emails)
	for _, release := range releases {
		release()
	}
	if err != nil {
		t.Fatal(err)
	}
	return bundle
}

// The bundle holds every account but Claude Code's own login, the pooled login's auth.json, the
// history of the handed-over accounts and their reserves.
func TestHandoverBundleLeavesTheLoginOut(t *testing.T) {
	v, _ := handoverVault(t)
	bundle := gather(t, v, nil)
	keys := bundleKeys(bundle)
	if len(keys) != 4 || strings.Contains(strings.Join(keys, " "), "u-a@x.io") {
		t.Fatalf("handed over %v", keys)
	}
	for _, account := range bundle.Accounts {
		if account.Entry.UUID == "codex:d@x.io" && !strings.Contains(string(account.CodexAuth), `"refresh_token": "rt-1"`) {
			t.Errorf("the pooled login's auth.json: %s", account.CodexAuth)
		}
	}
	if len(bundle.History) != 1 || bundle.History[0].Account != "u-b@x.io" || bundle.Reserves["u-b@x.io"] != 30 || len(bundle.Transfer) < 16 {
		t.Fatalf("bundle: %+v", bundle)
	}
}

type unreadableCC struct{ secretStore }

func (u unreadableCC) read(service string) (string, error) {
	if service == ccService {
		return "", errors.New("security: SecKeychainSearchCopyNext: User interaction is not allowed.")
	}
	return u.secretStore.read(service)
}

// Review round 1, finding 5, proof P7: a keychain that cannot be read stops the handover, and the
// account ~/.claude.json names is kept even when its token is not the keychain's.
func TestHandoverStopsWhenTheLoginCannotBeRead(t *testing.T) {
	v, _ := handoverVault(t)
	old := secrets
	secrets = unreadableCC{old}
	if _, _, err := handoverOf(v, nil); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		secrets = old
		t.Fatalf("an unreadable keychain: %v", err)
	}
	secrets = old
	if err := secrets.remove(ccService); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeJSONPath(), []byte(`{"oauthAccount":{"accountUuid":"u-b@x.io"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	keys := bundleKeys(gather(t, v, nil))
	if strings.Contains(strings.Join(keys, " "), "u-b@x.io") || !strings.Contains(strings.Join(keys, " "), "u-a@x.io") {
		t.Fatalf("with no keychain login, ~/.claude.json's account must stay: %v", keys)
	}
}

// Finding 9: a running exec turn on an account of the bundle stops the handover.
func TestHandoverWaitsForRunningTurns(t *testing.T) {
	v, _ := handoverVault(t)
	_, release, lockErr := markTurn("codex:d@x.io")
	if lockErr != nil {
		t.Fatal(lockErr)
	}
	_, releases, err := handoverOf(v, nil)
	for _, r := range releases {
		r()
	}
	release()
	if !errors.Is(err, errTurnRuns) || !strings.Contains(err.Error(), "lsof "+turnLockPath("codex:d@x.io")) ||
		!strings.Contains(err.Error(), "nothing was handed over") {
		t.Fatalf("a turn in flight: %v", err)
	}
}

func importer(t *testing.T) *Serve {
	t.Helper()
	sandbox(t)
	s := &Serve{server: newServer(&serverConfig{})}
	s.server.mon = newServerMonitor()
	s.server.mon.stop() // the poll an import asks for would save its own copy of the vault back
	return s
}

func admitAll(string, bool) error { return nil }

// A server files the bundle as it came: the vault entries with their tokens, the ChatGPT login in its
// home, the reserves; a bundle of another version, without a transfer or with an unknown field is
// refused; keys that are no account's are refused.
func TestImportHandoverFilesTheAccounts(t *testing.T) {
	v, _ := handoverVault(t)
	bundle := gather(t, v, []string{"b@x.io", "d@x.io"})
	raw, _ := json.Marshal(bundle)
	s := importer(t)
	handover, err := ParseHandover(raw)
	if err != nil {
		t.Fatal(err)
	}
	filing, err := s.ImportHandover(handover, admitAll)
	if err != nil {
		t.Fatal(err)
	}
	if len(filing.Accounts) != 2 || len(filing.New) != 2 || filing.Transfer != bundle.Transfer {
		t.Fatalf("filing %+v", filing)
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
		"another version":  strings.Replace(string(raw), `"version":2`, `"version":1`, 1),
		"an unknown field": strings.Replace(string(raw), `"version":2`, `"version":2,"extra":true`, 1),
		"no transfer":      strings.Replace(string(raw), bundle.Transfer, "", 1),
	} {
		if _, err := ParseHandover([]byte(edit)); err == nil {
			t.Errorf("%s was read", name)
		}
	}
	for _, bad := range []*Account{
		{UUID: "auto", Email: "x@x.io", OAuth: OAuth{AccessToken: "a"}},
		{UUID: "key:k9", Email: "k9", OAuth: OAuth{AccessToken: "a"}},
		{UUID: "codex:e@x.io", Email: "e@x.io", OAuth: OAuth{AccessToken: "a"}},
	} {
		entry, _ := json.Marshal(bad)
		one, _ := json.Marshal(map[string]any{"version": 2, "transfer": "transfer-0123456789abcdef", "accounts": []map[string]any{{"entry": json.RawMessage(entry)}}})
		handover, err := ParseHandover(one)
		if err == nil {
			_, err = s.ImportHandover(handover, admitAll)
		}
		if err == nil {
			t.Errorf("%s was filed", bad.UUID)
		}
	}
}

// Finding 1: one refused key refuses the whole bundle, and nothing is written.
func TestImportHandoverIsAllOrNothing(t *testing.T) {
	v, _ := handoverVault(t)
	raw, _ := json.Marshal(gather(t, v, []string{"b@x.io", "k1"}))
	s := importer(t)
	if err := saveVault(Vault{"key:k1": {UUID: "key:k1", Email: "k1", APIKey: "sk-ant-api03-server"}}); err != nil {
		t.Fatal(err)
	}
	handover, _ := ParseHandover(raw)
	refuse := errors.New("not yours")
	_, err := s.ImportHandover(handover, func(key string, exists bool) error {
		if exists {
			return refuse
		}
		return nil
	})
	if !errors.Is(err, refuse) {
		t.Fatalf("a foreign key in the bundle: %v", err)
	}
	if filed, _ := loadVault(); len(filed) != 1 || filed["key:k1"].APIKey != "sk-ant-api03-server" {
		t.Fatalf("a refused bundle wrote %+v", filed)
	}
}

// Finding 3, proof P8: a retried handover keeps the login the server refreshed since.
func TestImportHandoverKeepsANewerLogin(t *testing.T) {
	s := importer(t)
	entry, _ := json.Marshal(&Account{UUID: "u-b", Email: "b@x.io", OAuth: OAuth{AccessToken: "at-mac", RefreshToken: "rt-mac", ExpiresAt: 1}})
	raw, _ := json.Marshal(map[string]any{"version": 2, "transfer": "transfer-0123456789abcdef", "accounts": []map[string]any{{"entry": json.RawMessage(entry)}}})
	handover, err := ParseHandover(raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportHandover(handover, admitAll); err != nil {
		t.Fatal(err)
	}
	v, _ := loadVault()
	v["u-b"].OAuth = OAuth{AccessToken: "at-server", RefreshToken: "rt-server", ExpiresAt: time.Now().Add(6 * time.Hour).UnixMilli()}
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	filing, err := s.ImportHandover(handover, admitAll)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := loadVault(); v["u-b"].OAuth.RefreshToken != "rt-server" || !filing.Accounts[0].Kept || len(filing.New) != 0 {
		t.Fatalf("the retry put the spent login back: %+v, filing %+v", v["u-b"].OAuth, filing)
	}
}

// handoverServer answers the handover route with answer and the status route with the keys held.
func handoverServer(t *testing.T, answer func(w http.ResponseWriter, bundle handoverBundle), held []string) (*httptest.Server, *handoverBundle) {
	t.Helper()
	var received handoverBundle
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer vmk_test" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case HandoverPath:
			json.Unmarshal(raw, &received)
			answer(w, received)
		case HandoverStatusPath:
			json.NewEncoder(w).Encode(HandoverStatus{Held: held})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server, &received
}

func receiptFor(bundle handoverBundle, keys ...string) []byte {
	receipt := HandoverReceipt{Transfer: bundle.Transfer}
	for _, key := range keys {
		receipt.Accounts = append(receipt.Accounts, HandoverReceiptItem{Key: key, Held: true})
	}
	raw, _ := json.Marshal(receipt)
	return raw
}

func runHandover(t *testing.T, server string) error {
	t.Helper()
	free, _ := net.Listen("tcp", "127.0.0.1:0")
	t.Setenv("VIBEMON_PROXY_ADDR", free.Addr().String())
	free.Close()
	t.Setenv("VIBEMON_SERVER_KEY", "vmk_test")
	return cmdHandover([]string{"--server", server, "--yes"})
}

// Finding 3: the Mac forgets only after a receipt that names the transfer and every key sent, and
// then leaves no refresh token of a pooled login behind; anything else forgets nothing.
func TestHandoverForgetsOnlyWhatTheReceiptNames(t *testing.T) {
	answers := map[string]func(w http.ResponseWriter, bundle handoverBundle){
		"a refusal":                func(w http.ResponseWriter, _ handoverBundle) { w.WriteHeader(http.StatusForbidden) },
		"a 200 that is no receipt": func(w http.ResponseWriter, _ handoverBundle) { w.Write([]byte(`<html>login</html>`)) },
		"another transfer": func(w http.ResponseWriter, b handoverBundle) {
			b.Transfer = "another-transfer-0123"
			w.Write(receiptFor(b, "u-b@x.io", "u-c@x.io", "codex:d@x.io", "key:k1"))
		},
		"a receipt missing a key": func(w http.ResponseWriter, b handoverBundle) { w.Write(receiptFor(b, "u-b@x.io")) },
		"a redirect": func(w http.ResponseWriter, _ handoverBundle) {
			w.Header().Set("Location", "https://elsewhere.example.com/")
			w.WriteHeader(http.StatusTemporaryRedirect)
		},
	}
	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			_, home := handoverVault(t)
			server, _ := handoverServer(t, answer, nil)
			if err := runHandover(t, server.URL); err == nil {
				t.Fatal("handed over")
			}
			if v, _ := loadVault(); len(v) != 5 {
				t.Fatalf("forgot accounts: %d left", len(v))
			}
			if _, err := os.Stat(filepath.Join(home, "auth.json")); err != nil {
				t.Fatal("the pooled login is gone")
			}
		})
	}
	t.Run("a full receipt", func(t *testing.T) {
		_, home := handoverVault(t)
		server, received := handoverServer(t, func(w http.ResponseWriter, b handoverBundle) {
			w.Write(receiptFor(b, "u-b@x.io", "u-c@x.io", "codex:d@x.io", "key:k1"))
		}, nil)
		if err := runHandover(t, server.URL); err != nil {
			t.Fatal(err)
		}
		v, _ := loadVault()
		if len(received.Accounts) != 4 || len(v) != 1 || v["u-a@x.io"] == nil {
			t.Fatalf("after the handover: sent %d, the vault keeps %v", len(received.Accounts), v)
		}
		entries, _ := os.ReadDir(home)
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "auth.json") {
				t.Fatalf("the pooled home still holds %s", entry.Name())
			}
		}
		if raw, _ := secrets.read(ccService); !strings.Contains(raw, "mcpOAuth") {
			t.Fatal("Claude Code's own credentials were touched")
		}
	})
	t.Run("a 5xx after the vault held two", func(t *testing.T) {
		handoverVault(t)
		server, _ := handoverServer(t, func(w http.ResponseWriter, _ handoverBundle) { w.WriteHeader(http.StatusBadGateway) },
			[]string{"u-b@x.io", "key:k1"})
		err := runHandover(t, server.URL)
		if err == nil || !strings.Contains(err.Error(), "holds 2 of 4") {
			t.Fatalf("a lost answer: %v", err)
		}
		if v, _ := loadVault(); v["u-b@x.io"] != nil || v["key:k1"] != nil || v["u-c@x.io"] == nil {
			t.Fatalf("after asking: %v", v)
		}
	})
}

// Finding 8: the bundle and the key go over https only, plain http to a loopback address excepted.
func TestServerURLsAreHTTPSOrLoopback(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://vibemon.example.com": true, "https://vibemon.example.com/": true, "http://127.0.0.1:6661": true,
		"http://localhost:8080": true, "http://vibemon.example.com": false, "http://10.0.0.5": false,
		"https://vibemon.example.com/path": false, "ftp://x": false, "https://user:pw@vibemon.example.com": false,
	} {
		if _, err := serverURL(raw); (err == nil) != ok {
			t.Errorf("serverURL(%q): %v", raw, err)
		}
	}
	if serverClient.CheckRedirect == nil {
		t.Fatal("the client follows redirects")
	}
}

// Review round 2, A (proof N3): the server's removal of a ChatGPT account deletes its login, and a
// later filing of that key never revives a login the vault no longer held: a junk bundle files junk.
func TestARemovedChatGPTLoginStaysGone(t *testing.T) {
	s := importer(t)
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
	writeCodexAuth(t, home, fakeJWT("d", time.Now().Add(time.Hour))) // a home a CLI removal left behind
	entry, _ := json.Marshal(&Account{UUID: "codex:d@x.io", Kind: kindCodex, Email: "d@x.io"})
	junk := `{"tokens":{"access_token":"junk","account_id":"junk"}}`
	raw, _ := json.Marshal(map[string]any{"version": 2, "transfer": "transfer-0123456789abcdef",
		"accounts": []map[string]any{{"entry": json.RawMessage(entry), "codexAuth": json.RawMessage(junk)}}})
	handover, err := ParseHandover(raw)
	if err != nil {
		t.Fatal(err)
	}
	filing, err := s.ImportHandover(handover, admitAll)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(filepath.Join(home, "auth.json"))
	if filing.Accounts[0].Kept || strings.Contains(string(after), "rt-1") || !strings.Contains(string(after), "junk") {
		t.Fatalf("the home's old login was kept: %+v %s", filing.Accounts, after)
	}
}

// Review round 2, C (proof N2): the status answers by transfer: an entry an earlier handover filed is
// not held by a later transfer that never arrived.
func TestHeldByAnswersByTransfer(t *testing.T) {
	s := importer(t)
	entry, _ := json.Marshal(&Account{UUID: "u-b", Email: "b@x.io", OAuth: OAuth{AccessToken: "a", RefreshToken: "r", ExpiresAt: 1}})
	raw, _ := json.Marshal(map[string]any{"version": 2, "transfer": "first-transfer-0123456789", "accounts": []map[string]any{{"entry": json.RawMessage(entry)}}})
	handover, _ := ParseHandover(raw)
	if _, err := s.ImportHandover(handover, admitAll); err != nil {
		t.Fatal(err)
	}
	if held, _ := s.HeldBy("first-transfer-0123456789", []string{"u-b"}); !held["u-b"] {
		t.Fatal("the filing transfer does not see its account")
	}
	if held, _ := s.HeldBy("later-transfer-0123456789", []string{"u-b"}); held["u-b"] {
		t.Fatal("a transfer the server never received reads as held")
	}
	// a retry of the same transfer that keeps the newer login still names it
	v, _ := loadVault()
	v["u-b"].OAuth = OAuth{AccessToken: "s", RefreshToken: "rs", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	_ = saveVault(v)
	raw2, _ := json.Marshal(map[string]any{"version": 2, "transfer": "retry-transfer-0123456789", "accounts": []map[string]any{{"entry": json.RawMessage(entry)}}})
	retry, _ := ParseHandover(raw2)
	if filing, err := s.ImportHandover(retry, admitAll); err != nil || !filing.Accounts[0].Kept {
		t.Fatalf("retry: %+v %v", filing, err)
	}
	if held, _ := s.HeldBy("retry-transfer-0123456789", []string{"u-b"}); !held["u-b"] {
		t.Fatal("a kept login does not carry the transfer that kept it")
	}
}

// Review round 2, D: a login filed over a token-only entry of the same email asks the admission for
// that entry too, and a refusal files nothing.
func TestCaptureAsksForEveryMergedEntry(t *testing.T) {
	sandbox(t)
	if err := saveVault(Vault{"srv@x.io": {UUID: "srv@x.io", Email: "srv@x.io", HeadlessToken: "sk-ant-oat01-t"}}); err != nil {
		t.Fatal(err)
	}
	profileServer(t, "u-srv", "srv@x.io")
	refuse := errors.New("not yours")
	var asked []string
	login := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"A1","refreshToken":"R1","expiresAt":%d}}`, time.Now().Add(6*time.Hour).UnixMilli())
	_, err := captureFromAs([]byte(login), func(key string, exists bool) error {
		asked = append(asked, key)
		if key == "srv@x.io" {
			return refuse
		}
		return nil
	})
	if !errors.Is(err, refuse) || !slices.Contains(asked, "srv@x.io") {
		t.Fatalf("asked %v, err %v", asked, err)
	}
	if v, _ := loadVault(); v["srv@x.io"] == nil || v["u-srv"] != nil {
		t.Fatalf("a refused merge wrote %v", v)
	}
}

// Review round 2, F: the turn lock lives as long as the child that inherited it, also when the
// wrapper's copy is closed first.
func TestTurnLockLivesWithTheChild(t *testing.T) {
	sandbox(t)
	lock, release, err := markTurn("codex:d@x.io")
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command("sleep", "5")
	child.ExtraFiles = []*os.File{lock}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	release() // the wrapper is gone, the child runs on
	if _, err := noTurnRuns("codex:d@x.io"); !errors.Is(err, errTurnRuns) {
		t.Fatalf("a running child is not seen: %v", err)
	}
	_ = child.Process.Kill()
	_ = child.Wait()
	if hold, err := noTurnRuns("codex:d@x.io"); err != nil {
		t.Fatalf("after the child: %v", err)
	} else {
		hold()
	}
}

// Review round 2, G: the server's removal fails closed when vault.lock cannot be taken.
func TestRemoveFailsClosedWithoutTheLock(t *testing.T) {
	s := importer(t)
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

// Review round 3, finding 4: a turn takes its lock before it reads the account, so a turn that waited
// for a handover finds the account gone instead of starting on a forgotten login.
func TestATurnAfterAHandoverFindsTheAccountGone(t *testing.T) {
	sandbox(t)
	picked := &Account{UUID: "codex:d@x.io", Kind: kindCodex, Email: "d@x.io"}
	vaultLoader = func() (Vault, error) { return Vault{}, nil } // the handover forgot it meanwhile
	t.Cleanup(func() { vaultLoader = loadVault })
	if _, _, _, err := takeTurn(picked); err == nil || !strings.Contains(err.Error(), "no longer in the vault") {
		t.Fatalf("a turn on a forgotten account: %v", err)
	}
	if hold, err := noTurnRuns("codex:d@x.io"); err != nil {
		t.Fatalf("the refused turn kept its lock: %v", err)
	} else {
		hold()
	}
	vaultLoader = func() (Vault, error) { return Vault{picked.UUID: picked}, nil }
	_, release, account, err := takeTurn(picked)
	if err != nil || account != picked {
		t.Fatalf("a turn on a held account: %v", err)
	}
	release()
}
