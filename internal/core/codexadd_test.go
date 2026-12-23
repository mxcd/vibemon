package core

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// standInCodex puts a `codex` on PATH whose `codex login` signs in with the auth.json it is given,
// and records that it ran.
func standInCodex(t *testing.T) (signsIn func(auth []byte), ran func() bool) {
	t.Helper()
	dir := t.TempDir()
	auth, record := filepath.Join(dir, "auth.json"), filepath.Join(dir, "ran")
	script := "#!/bin/sh\necho \"$1\" >> '" + record + "'\n/bin/cp '" + auth + "' \"$CODEX_HOME/auth.json\"\n"
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return func(raw []byte) {
			if err := os.WriteFile(auth, raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}, func() bool {
			_, err := os.Stat(record)
			return err == nil
		}
}

func authJSON(access, refreshed string) []byte {
	return []byte(`{"auth_mode":"chatgpt","tokens":{"access_token":"` + access + `","refresh_token":"rt","account_id":"acct"},"last_refresh":"` + refreshed + `"}`)
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// `codex add <A>` over a dead login: the browser may be signed in as somebody else, and that login must
// reach neither A's home nor its filing.
func TestCodexAddSignsInBesideTheNamedHome(t *testing.T) {
	sandbox(t)
	homes := codexHomes(t)
	usageByToken(t, map[string]string{"tok-a": "a@x.io", "tok-a-new": "a@x.io", "tok-b": "b@x.io", "tok-c": "c@x.io"})
	signsIn, _ := standInCodex(t)
	later := time.Now().UTC().Format(time.RFC3339)
	if _, err := adoptCodexAuth(authJSON("tok-a", "2026-12-01T00:00:00Z"), ""); err != nil {
		t.Fatal(err)
	}
	filing := filingID(t, "codex:a@x.io")
	path := filepath.Join(homes, "a@x.io", "auth.json")
	if err := os.WriteFile(path, authJSON("tok-dead", "2026-12-01T00:00:00Z"), 0o600); err != nil {
		t.Fatal(err)
	}
	noTemporaryHome := func() {
		t.Helper()
		for _, pattern := range []string{".login-*", ".adopt-*"} {
			if left, _ := filepath.Glob(filepath.Join(homes, pattern)); len(left) != 0 {
				t.Errorf("left behind: %v", left)
			}
		}
	}
	vaultNow := func() string {
		t.Helper()
		raw, err := secrets.read(vaultService)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	home, vault := readFile(t, path), vaultNow()
	signsIn(authJSON("tok-b", later))
	if err := cmdCodexAdd([]string{"a@x.io"}); err == nil || !strings.Contains(err.Error(), "b@x.io") {
		t.Fatalf("signed in as somebody else: %v", err)
	}
	if !bytes.Equal(readFile(t, path), home) || vaultNow() != vault {
		t.Error("another login reached the named home or the vault")
	}
	if _, err := os.Stat(filepath.Join(homes, "b@x.io")); !os.IsNotExist(err) {
		t.Errorf("a home for the other account: %v", err)
	}
	noTemporaryHome()

	signsIn(authJSON("tok-a-new", later))
	if err := cmdCodexAdd([]string{"a@x.io"}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); !bytes.Contains(got, []byte("tok-a-new")) || filingID(t, "codex:a@x.io") != filing {
		t.Errorf("signed in as the named one: %s, filing %s, was %s", got, filingID(t, "codex:a@x.io"), filing)
	}
	noTemporaryHome()

	// A new account, named or not, gets a home of its own.
	signsIn(authJSON("tok-c", later))
	if err := cmdCodexAdd(nil); err != nil {
		t.Fatal(err)
	}
	signsIn(authJSON("tok-b", later))
	if err := cmdCodexAdd([]string{"b@x.io"}); err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{"b@x.io", "c@x.io"} {
		filingID(t, "codex:"+email)
		readFile(t, filepath.Join(homes, email, "auth.json"))
	}
	noTemporaryHome()
}

// vibemon never writes ~/.codex: with a dead login there, it says so before a browser opens.
func TestCodexAddLeavesTheOwnHomeToItsOwner(t *testing.T) {
	sandbox(t)
	t.Setenv("VIBEMON_CODEX_HOMES", t.TempDir())
	own := filepath.Join(os.Getenv("HOME"), ".codex")
	if err := os.MkdirAll(own, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(own, codexHome("a@x.io")); err != nil {
		t.Fatal(err)
	}
	usageByToken(t, map[string]string{})
	_, ran := standInCodex(t)
	if err := cmdCodexAdd([]string{"a@x.io"}); err == nil || !strings.Contains(err.Error(), "codex login") {
		t.Errorf("a dead login of one's own: %v", err)
	}
	if ran() {
		t.Error("codex was run")
	}
}

// A vault that does not read says nothing about what the home holds: nothing is written over it.
func TestAdoptLeavesTheHomeWhenTheVaultDoesNotRead(t *testing.T) {
	sandbox(t)
	homes := codexHomes(t)
	usageByToken(t, map[string]string{"tok-old": "a@x.io", "tok-newer": "a@x.io"})
	if _, err := adoptCodexAuth(authJSON("tok-newer", "2026-12-20T00:00:00Z"), ""); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(homes, "a@x.io", "auth.json")
	held := readFile(t, path)
	if err := secrets.write(vaultService, "{torn"); err != nil {
		t.Fatal(err)
	}
	// The hook runs right before a write over the home: a write that a later failure undoes is one too.
	wrote := false
	if _, err := adoptCodexAuthAs(authJSON("tok-old", "2026-12-01T00:00:00Z"), "", nil, func(string, []byte) { wrote = true }); err == nil {
		t.Error("adopted with a vault that does not read")
	}
	if wrote || !bytes.Equal(readFile(t, path), held) {
		t.Error("an older login was written over the newer one")
	}
}

// A named home that answers with a working login of somebody else is refused as it is: nothing is
// filed, moved or signed in.
func TestCodexAddRefusesAForeignLoginInTheNamedHome(t *testing.T) {
	sandbox(t)
	homes := codexHomes(t)
	usageByToken(t, map[string]string{"tok-b": "b@x.io"})
	_, ran := standInCodex(t)
	path := filepath.Join(homes, "a@x.io", "auth.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	held := authJSON("tok-b", "2026-12-01T00:00:00Z")
	if err := os.WriteFile(path, held, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmdCodexAdd([]string{"a@x.io"}); err == nil || !strings.Contains(err.Error(), "b@x.io") {
		t.Errorf("a foreign login: %v", err)
	}
	v, err := loadVault()
	if err != nil || len(v) != 0 || ran() || !bytes.Equal(readFile(t, path), held) {
		t.Errorf("filed %d, codex run %v, %v", len(v), ran(), err)
	}
}
