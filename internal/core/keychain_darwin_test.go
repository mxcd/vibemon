package core

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// recordSecurity puts a program in the place of security(1) that only records that it ran, so that a broken guard
// fails the test and reaches no keychain.
func recordSecurity(t *testing.T) (ran func() bool) {
	t.Helper()
	dir := t.TempDir()
	tool, record := filepath.Join(dir, "security"), filepath.Join(dir, "ran")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\necho \"$1\" >> '"+record+"'\n"), 0o700); err != nil {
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
	if !errors.Is(err, errKeychainClosed) || errors.Is(err, fs.ErrNotExist) ||
		strings.Contains(err.Error(), "could not be found") {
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
