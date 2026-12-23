package core

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// On macOS both secrets are generic passwords in the login keychain, written through security(1).
var secrets secretStore = keychain{}

type keychain struct{}

// securityTool is the only way to the keychain. A variable, so that the guard's test can put a program there that
// records being run: a broken guard then shows, and reaches nothing.
var securityTool = "/usr/bin/security"

// securityNoSuchItem is security's exit status for an item that is not there: errSecItemNotFound (-25300), cut to a byte.
const securityNoSuchItem = 44

var errKeychainClosed = errors.New("the login keychain is closed to this process")

// servesHere is set by OpenServe and never cleared: a server keeps its logins in its state directory.
var servesHere atomic.Bool

// claimServer closes the keychain to this process: it serves.
func claimServer() { servesHere.Store(true) }

// keychainOpen is the first thing every function that runs securityTool asks. The login keychain holds the real
// logins of the person at this Mac, and neither HOME nor VIBEMON_STATE leads away from it. A variable only so that a
// test can open the guard onto its stand-in for securityTool.
var keychainOpen = func() error { return keychainRefusal(testing.Testing()) }

// keychainRefusal says why not. It matches no fs.ErrNotExist: loadVault reads that as an empty vault, and the next save
// would replace every stored account.
func keychainRefusal(testBinary bool) error {
	reason := ""
	switch {
	case testBinary:
		reason = "this is a test binary"
	case servesHere.Load():
		reason = "this process runs vibemon serve"
	case replicaTest:
		reason = "this build is for tests of several replicas"
	case os.Getenv("VIBEMON_STATE") != "":
		// Only a lock that is surely not there opens the keychain: a link whose target is gone is there.
		switch _, err := os.Lstat(filepath.Join(stateDir(), "serve.lock")); {
		case err == nil:
			reason = "VIBEMON_STATE is a server's directory (" + stateDir() + ")"
		case !errors.Is(err, fs.ErrNotExist):
			reason = "cannot tell whether VIBEMON_STATE is a server's directory: " + err.Error()
		}
	}
	if reason == "" {
		return nil
	}
	return fmt.Errorf("%w: %s", errKeychainClosed, reason)
}

func (keychain) read(service string) (string, error) { return keychainRead(service) }

func (keychain) write(service, secret string) error { return keychainWrite(service, secret) }

// remove treats an item that is already gone as removed, like fileSecrets does a missing file.
func (keychain) remove(service string) error {
	if err := keychainOpen(); err != nil {
		return fmt.Errorf("keychain delete %q: %w", service, err)
	}
	cmd := exec.Command(securityTool, "delete-generic-password", "-s", service)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil && !strings.Contains(errb.String(), "could not be found") {
		return fmt.Errorf("keychain delete %q: %w: %s", service, err, strings.TrimSpace(errb.String()))
	}
	return nil
}

func vaultDiscardHint() string {
	if store, ok := secrets.(serveStore); ok {
		return "`rm " + store.path(vaultService) + "`"
	}
	return "`security delete-generic-password -s " + vaultService + "`"
}

func claudeJSONPath() string {
	return filepath.Join(os.Getenv("HOME"), ".claude.json")
}

// ponytail: shells out to /usr/bin/security rather than binding the Security framework via cgo.
// Claude Code creates its keychain item through that same binary, so its ACL already trusts it —
// reads and writes never raise a prompt, and no code-signing identity is needed. A native
// SecItem* call from our own binary would be a different app and could prompt. Upgrade path:
// github.com/keybase/go-keychain, only if the shell-out ever becomes the bottleneck.

func keychainAccount() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("resolve current user: %w", err)
	}
	return u.Username, nil
}

func keychainRead(service string) (string, error) {
	if err := keychainOpen(); err != nil {
		return "", fmt.Errorf("keychain read %q: %w", service, err)
	}
	acct, err := keychainAccount()
	if err != nil {
		return "", err
	}
	cmd := exec.Command(securityTool, "find-generic-password", "-s", service, "-a", acct, "-w")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == securityNoSuchItem {
			// Only here is a failed read an empty one, and only on security's own word.
			return "", fmt.Errorf("keychain read %q: no such item: %w", service, fs.ErrNotExist)
		}
		return "", fmt.Errorf("keychain read %q: %w: %s", service, err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimRight(out.String(), "\r\n"), nil
}

// keychainWrite stores secret under service, then reads it back to confirm.
//
// The read-back is not paranoia: `security` exits 0 even when the two prompt reads disagree and it
// ends up storing an *empty* password. Trusting the exit code here would silently wipe the user's
// Claude Code credentials. Verified writes are the only safe kind.
func keychainWrite(service, secret string) error {
	if err := keychainOpen(); err != nil {
		return fmt.Errorf("keychain write %q: %w", service, err)
	}
	if secret == "" {
		return fmt.Errorf("keychain write %q: refusing to store an empty secret", service)
	}
	if strings.ContainsAny(secret, "\n\r") {
		return fmt.Errorf("keychain write %q: secret must be single-line (got %d bytes with newlines)", service, len(secret))
	}
	acct, err := keychainAccount()
	if err != nil {
		return err
	}
	// ponytail: the secret goes on the argv. Passing it via security's stdin prompt instead would
	// keep it out of `ps`, but that path silently truncates at 128 bytes (measured) and our blobs
	// run to several KB — it stored a 1562-byte vault as 128 bytes and still exited 0. macOS only
	// exposes argv to the owning user, and Claude Code writes this same item the same way.
	// Upgrade path if that ever stops being acceptable: SecItemAdd via cgo, but check first that a
	// native call does not trip the item's keychain ACL.
	cmd := exec.Command(securityTool,
		"add-generic-password", "-U", "-a", acct, "-s", service, "-l", service, "-w", secret)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("keychain write %q: %w: %s", service, err, strings.TrimSpace(errb.String()))
	}
	got, err := keychainRead(service)
	if err != nil {
		return fmt.Errorf("keychain write %q: could not verify: %w", service, err)
	}
	if got != secret {
		return fmt.Errorf("keychain write %q: verification failed (wrote %d bytes, read back %d)", service, len(secret), len(got))
	}
	return nil
}
