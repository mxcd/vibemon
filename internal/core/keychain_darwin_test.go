package core

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// recordSecurity puts a program in the place of security(1) that records that it ran and then does then, so that a
// broken guard fails the test and reaches no keychain.
func recordSecurity(t *testing.T, then ...string) (ran func() bool) {
	t.Helper()
	dir := t.TempDir()
	tool, record := filepath.Join(dir, "security"), filepath.Join(dir, "ran")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\necho \"$1\" >> '"+record+"'\n"+strings.Join(then, "\n")+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	before := securityTool
	securityTool = tool
	t.Cleanup(func() { securityTool = before })
	return func() bool {
		_, err := os.Stat(record)
		return err == nil
	}
}

func assertClosed(t *testing.T, call string, err error) {
	t.Helper()
	if !errors.Is(err, errKeychainClosed) || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s: %v; want a refusal that loadVault does not take for an empty vault", call, err)
	}
}

// withFreshStore is the store a process starts with, for this test.
func withFreshStore(t *testing.T) {
	t.Helper()
	before, served := secrets, servesHere.Load()
	secrets = keychain{}
	t.Cleanup(func() {
		secrets = before
		servesHere.Store(served)
	})
}

func TestKeychainIsClosedInTests(t *testing.T) {
	ran := recordSecurity(t)
	withFreshStore(t)
	const service = "vibemon-test-no-such-item"
	_, err := secrets.read(service)
	assertClosed(t, "read", err)
	assertClosed(t, "write", secrets.write(service, "x"))
	assertClosed(t, "remove", secrets.remove(service))
	_, err = loadVault()
	assertClosed(t, "loadVault", err)
	if ran() {
		t.Fatal("security was run")
	}
}

// Outside a test binary: a process that serves, and a verb aimed at a server's directory.
func TestKeychainIsClosedToAServer(t *testing.T) {
	withFreshStore(t)
	sandbox(t)
	servesHere.Store(false)
	if err := keychainRefusal(false); err != nil && !replicaTest {
		t.Fatalf("a desktop: %v", err)
	}
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir(), "serve.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	assertClosed(t, "a server's directory", keychainRefusal(false))
	sandbox(t)
	servesHere.Store(true)
	assertClosed(t, "a process that serves", keychainRefusal(false))
}

func TestServeOnAMacNeedsItsOwnDirectories(t *testing.T) {
	ran := recordSecurity(t)
	withFreshStore(t)
	home := sandbox(t)
	own := t.TempDir()
	for name, dirs := range map[string][2]string{
		"no state":            {"", own},
		"no codex homes":      {own, ""},
		"the app's state":     {filepath.Join(home, "Library", "Application Support", "vibemon"), own},
		"the app's homes":     {own, filepath.Join(home, ".vibemon", "codex")},
		"the app's, any case": {own, filepath.Join(home, ".Vibemon", "Codex")},
	} {
		t.Setenv("VIBEMON_STATE", dirs[0])
		t.Setenv("VIBEMON_CODEX_HOMES", dirs[1])
		engine, err := OpenServe(&ServeOptions{Listen: "127.0.0.1:0", Ops: "127.0.0.1:0"})
		if err == nil {
			engine.Close()
			t.Errorf("%s: serve started", name)
		}
	}
	if ran() {
		t.Fatal("security was run")
	}
}

func TestServeKeepsItsVaultInTheStateDirectory(t *testing.T) {
	ran := recordSecurity(t)
	withFreshStore(t)
	sandbox(t)
	state := t.TempDir()
	t.Setenv("VIBEMON_STATE", state)
	t.Setenv("VIBEMON_CODEX_HOMES", t.TempDir())
	engine, err := OpenServe(&ServeOptions{Listen: "127.0.0.1:0", Ops: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()

	if err := saveVault(Vault{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(state, "vault.json")); err != nil {
		t.Errorf("the vault: %v", err)
	}
	if _, err := secrets.read(ccService); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Claude Code's login: %v, want it missing", err)
	}
	if secrets.write(ccService, "x") == nil || secrets.remove(ccService) == nil {
		t.Error("Claude Code's login can be changed")
	}
	if ran() {
		t.Fatal("security was run")
	}
}

// openOntoStandIn lets the keychain's functions past a guard of the test's choice, with security(1) replaced first.
func openOntoStandIn(t *testing.T, guard func() error, then ...string) (ran func() bool) {
	t.Helper()
	ran = recordSecurity(t, then...)
	withFreshStore(t)
	before := keychainOpen
	keychainOpen = guard
	t.Cleanup(func() { keychainOpen = before })
	return ran
}

// outsideATest is the guard as the program itself has it.
func outsideATest() error { return keychainRefusal(false) }

func TestOnlySecuritysOwnWordMakesAnItemMissing(t *testing.T) {
	for _, status := range []struct {
		exit    string
		missing bool
	}{{"exit 44", true}, {"echo 'the item could not be found' >&2; exit 1", false}, {"exit 51", false}} {
		t.Run(status.exit, func(t *testing.T) {
			ran := openOntoStandIn(t, func() error { return nil }, status.exit)
			vault, err := loadVault()
			if status.missing && (err != nil || len(vault) != 0) {
				t.Errorf("a missing item: %v, %v; want an empty vault", vault, err)
			}
			if !status.missing && (err == nil || errors.Is(err, fs.ErrNotExist)) {
				t.Errorf("another failure read as a missing item: %v, %v", vault, err)
			}
			if !ran() {
				t.Error("the stand-in was not run")
			}
		})
	}
}

// A directory's name says nothing about a vault, whatever it holds.
func TestARefusalIsNoEmptyVault(t *testing.T) {
	sandbox(t)
	state := filepath.Join(t.TempDir(), "could not be found")
	t.Setenv("VIBEMON_STATE", state)
	ran := openOntoStandIn(t, outsideATest, "exit 44")
	servesHere.Store(false)
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "serve.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := loadVault()
	assertClosed(t, "loadVault", err)
	if err == nil || !strings.Contains(err.Error(), state) {
		t.Errorf("the refusal does not name the directory: %v", err)
	}
	assertClosed(t, "add-key", addKeyFromStdin(t))
	if ran() {
		t.Fatal("security was run")
	}
}

func TestKeychainStaysClosedWhenTheLockCannotBeLookedFor(t *testing.T) {
	for name, make := range map[string]func(state string) error{
		"a directory that cannot be entered": func(state string) error { return os.Mkdir(state, 0) },
		"a file in the directory's place":    func(state string) error { return os.WriteFile(state, nil, 0o600) },
		"a lock that is a link to nothing": func(state string) error {
			if err := os.Mkdir(state, 0o700); err != nil {
				return err
			}
			return os.Symlink(filepath.Join(state, "gone"), filepath.Join(state, "serve.lock"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			sandbox(t)
			state := filepath.Join(t.TempDir(), "state")
			t.Setenv("VIBEMON_STATE", state)
			ran := openOntoStandIn(t, outsideATest)
			servesHere.Store(false)
			if err := make(state); err != nil {
				t.Fatal(err)
			}
			_, err := secrets.read(vaultService)
			assertClosed(t, "read", err)
			assertClosed(t, "write", secrets.write(vaultService, "x"))
			assertClosed(t, "remove", secrets.remove(vaultService))
			if ran() {
				t.Fatal("security was run")
			}
		})
	}
}

func TestServeOnAMacLeavesAnUnreadableVaultAlone(t *testing.T) {
	ran := recordSecurity(t)
	withFreshStore(t)
	assertUnreadableVaultStaysShut(t)
	if ran() {
		t.Fatal("security was run")
	}
}
