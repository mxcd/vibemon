package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/state"
)

// splitLogins is a store that keeps every login apart from the vault document, as the engine sees it:
// Read puts each login into its entry and Write takes it out again. A login reaches the store through
// FileLogin and Refresh only, and Write never writes one, so no older pair comes back. A Write with a
// login that differs from the stored one of the same generation is ErrChanged: the engine changed it
// without filing it. One of an earlier generation was renewed meanwhile (by the process that was
// active before, ending its refresh) and is left out, so that the rest of the vault is still written. A store that holds the Claude logins in the document (fileStore)
// does without it.
type splitLogins struct{ state.Store }

// hasLogin: an entry that may have a login in the store; an API key has none.
func hasLogin(a *Account) bool { return a != nil && a.APIKey == "" }

// loginRefusals are what a store says about a login; every other error of it says nothing about what was
// asked for.
var loginRefusals = []error{state.ErrSpent, state.ErrRejected, state.ErrAttemptOpen, state.ErrWaiting, state.ErrChanged}

// busy marks an error of the store that is no refusal as model.ErrBusy: the same request may pass a
// moment later, and the credential it came with is not to blame.
func busy(err error) error {
	if err == nil || errors.Is(err, fs.ErrNotExist) || errors.As(err, new(*state.HeldError)) ||
		slices.ContainsFunc(loginRefusals, func(refusal error) bool { return errors.Is(err, refusal) }) {
		return err
	}
	return fmt.Errorf("%w: %w", model.ErrBusy, err)
}

func (s splitLogins) Login(key string) (state.Login, error) {
	login, err := s.Store.Login(key)
	return login, busy(err)
}

func (s splitLogins) FileLogin(key string, body []byte, refreshToken string) error {
	return busy(s.Store.FileLogin(key, body, refreshToken))
}

func (s splitLogins) RemoveLogin(key string) error { return busy(s.Store.RemoveLogin(key)) }

// Read returns the vault with the Claude logins in it. A rejected login flags its entry, and a flag
// found on an earlier login is gone. So does, for as long as it lasts, a login whose refresh another
// process left open and whose access token has run out (Interrupted).
func (s splitLogins) Read(name string) ([]byte, error) {
	raw, err := s.Store.Read(name)
	if err != nil || name != state.DocumentVault {
		return raw, busy(err)
	}
	var v Vault
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("the vault does not parse: %w", err)
	}
	for key, a := range v {
		if !hasLogin(a) {
			continue
		}
		login, err := s.Login(key)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if a.kind() == kindClaude {
			if err := json.Unmarshal(login.Body, &a.OAuth); err != nil {
				return nil, fmt.Errorf("the login of %s does not parse: %w", a.Email, err)
			}
		}
		a.NeedsReauth = login.Rejected || a.NeedsReauth && a.LoginGeneration == login.Generation
		a.LoginGeneration = login.Generation
		a.Interrupted = login.Open && !login.Rejected && a.accessExpired(login.Body)
		a.NeedsReauth = a.NeedsReauth || a.Interrupted
	}
	return json.Marshal(v)
}

// Write stores the vault without its logins.
func (s splitLogins) Write(name string, body []byte) error {
	if name != state.DocumentVault {
		return busy(s.Store.Write(name, body))
	}
	var v Vault
	if err := json.Unmarshal(body, &v); err != nil {
		return err
	}
	for key, a := range v {
		if a.Interrupted { // Read's, not the document's: it ends with the attempt
			a.Interrupted, a.NeedsReauth = false, false
		}
		if !hasLogin(a) || a.kind() != kindClaude || a.OAuth.AccessToken == "" {
			continue
		}
		login, err := s.Login(key)
		if err != nil {
			return fmt.Errorf("the login of %s is not stored: %w", a.Email, err)
		}
		var held OAuth
		if err := json.Unmarshal(login.Body, &held); err != nil {
			return fmt.Errorf("the login of %s does not parse: %w", a.Email, err)
		}
		mine, _ := json.Marshal(a.OAuth)
		theirs, _ := json.Marshal(held)
		if a.LoginGeneration == login.Generation && !bytes.Equal(mine, theirs) {
			return fmt.Errorf("the login of %s: %w", a.Email, state.ErrChanged)
		}
		a.OAuth = OAuth{}
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return busy(s.Store.Write(name, raw))
}

// accessExpired reports whether the access token of the login has run out; body is what the store
// holds of it.
func (a *Account) accessExpired(body []byte) bool {
	if a.kind() == kindClaude {
		return a.OAuth.expired()
	}
	auth, err := parseCodexAuth(".", body)
	return err == nil && codexTokenStale(auth.Tokens.AccessToken, time.Now().Add(-codexRefreshWindow))
}
