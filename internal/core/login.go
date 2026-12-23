package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/mxcd/vibemon/internal/state"
)

// The engine's way to the logins: every one of an account goes through the store.

func codexAuthPath(home string) string { return filepath.Join(home, "auth.json") }

// codexEmailOfKey is the email of a Codex login's vault key; an API key has no login.
func codexEmailOfKey(key string) (string, bool) {
	email, ok := strings.CutPrefix(key, "codex:")
	return email, ok && !strings.HasPrefix(email, "key:")
}

// accountOfHome is the vault key of the account whose home this is. A scratch home, in which a login
// is made or identified, is nobody's: its auth.json is a plain file.
func accountOfHome(home string) (key string, ok bool) {
	email := codexEmailOfHome(home)
	if strings.HasPrefix(email, ".") || filepath.Clean(home) != filepath.Clean(codexHome(email)) {
		return "", false
	}
	return codexKey(email), true
}

// readCodexLogin returns the auth.json of a home; fs.ErrNotExist when it has none.
func readCodexLogin(home string) ([]byte, error) {
	key, ok := accountOfHome(home)
	if !ok {
		return os.ReadFile(codexAuthPath(home))
	}
	login, err := store.Login(key)
	return login.Body, err
}

// writeCodexLogin stores the auth.json of an account's home; the caller holds the home's lock.
func writeCodexLogin(home string, raw []byte) error {
	key, ok := accountOfHome(home)
	if !ok {
		return writeFileAtomic(codexAuthPath(home), raw, 0o600)
	}
	var a codexAuth
	if err := json.Unmarshal(raw, &a); err != nil {
		return fmt.Errorf("%s is not valid JSON: %w", codexAuthPath(home), err)
	}
	return store.FileLogin(key, raw, a.Tokens.RefreshToken)
}

// removeCodexLogin deletes the auth.json of a home; none is no error.
func removeCodexLogin(home string) error {
	if key, ok := accountOfHome(home); ok {
		return store.RemoveLogin(key)
	}
	if err := os.Remove(codexAuthPath(home)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// refreshStored renews the login of key through send. ErrChanged says the login was renewed while
// the store was about to send it: it is read again, once.
func refreshStored(key string, send func([]byte) ([]byte, string, error)) error {
	err := store.Refresh(key, send)
	if errors.Is(err, state.ErrChanged) {
		err = store.Refresh(key, send)
	}
	return err
}

// refreshCodexLogin renews the login of a home through send.
func refreshCodexLogin(home string, send func([]byte) ([]byte, string, error)) error {
	if key, ok := accountOfHome(home); ok {
		return refreshStored(key, send)
	}
	return refreshFile(codexAuthPath(home), send)
}

// fileClaudeLogin stores a Claude account's login as a person signed it in; an entry without one
// loses what was stored.
func fileClaudeLogin(key string, o OAuth) error {
	if o.AccessToken == "" {
		return store.RemoveLogin(key)
	}
	body, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return store.FileLogin(key, body, o.RefreshToken)
}

// refusedLogin is a failed refresh that says the login is dead, as the store understands it.
type refusedLogin struct{ error }

func (e refusedLogin) Unwrap() []error { return []error{e.error, state.ErrRefused} }

// judged says what a failed call at a token endpoint did to the login (state.Judge).
func judged(err error) error {
	var limited *rateLimitError
	var op *net.OpError
	switch {
	case errors.Is(err, errNeedsReauth):
		return refusedLogin{err}
	case errors.As(err, &limited):
		return &state.CallError{Err: err, Unused: true, Wait: limited.RetryAfter}
	case errors.Is(err, state.ErrNotActive), errors.As(err, &op) && op.Op == "dial": // nothing went out
		return &state.CallError{Err: err, Unused: true}
	}
	return err
}

// refreshFailure reads what the store answered a refresh: a login it holds as refused needs a new one.
func refreshFailure(err error) error {
	if errors.Is(err, state.ErrRejected) {
		return fmt.Errorf("%w: %w", errNeedsReauth, err)
	}
	return err
}
