package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"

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

// Read returns the vault with the Claude logins in it. A rejected login flags its entry, and a flag
// found on an earlier login is gone.
func (s splitLogins) Read(name string) ([]byte, error) {
	raw, err := s.Store.Read(name)
	if err != nil || name != state.DocumentVault {
		return raw, err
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
	}
	return json.Marshal(v)
}

// Write stores the vault without its logins.
func (s splitLogins) Write(name string, body []byte) error {
	if name != state.DocumentVault {
		return s.Store.Write(name, body)
	}
	var v Vault
	if err := json.Unmarshal(body, &v); err != nil {
		return err
	}
	for key, a := range v {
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
	return s.Store.Write(name, raw)
}
