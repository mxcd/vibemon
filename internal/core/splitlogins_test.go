package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"github.com/mxcd/vibemon/internal/state"
)

// apartStore keeps the vault document and the logins apart, in memory.
type apartStore struct {
	fileStore
	document []byte
	logins   map[string]state.Login
}

func (s *apartStore) Read(string) ([]byte, error) {
	if s.document == nil {
		return nil, fs.ErrNotExist
	}
	return s.document, nil
}

func (s *apartStore) Write(_ string, body []byte) error { s.document = body; return nil }

func (s *apartStore) Login(key string) (state.Login, error) {
	l, ok := s.logins[key]
	if !ok {
		return l, fmt.Errorf("%s: %w", key, fs.ErrNotExist)
	}
	return l, nil
}

func (s *apartStore) FileLogin(key string, body []byte, _ string) error {
	s.logins[key] = state.Login{Body: body, Generation: s.logins[key].Generation + 1}
	return nil
}

func TestLoginsStoredApartStayOutOfTheDocument(t *testing.T) {
	sandbox(t)
	apart := &apartStore{logins: map[string]state.Login{}}
	before := store
	store = splitLogins{apart}
	t.Cleanup(func() { store = before })

	v := Vault{
		"u": {UUID: "u", Email: "a@x.io", OAuth: OAuth{AccessToken: "secret-1", RefreshToken: "secret-2"}},
		"k": {UUID: "k", Email: "k", APIKey: "sk"},
	}
	if err := saveVault(v); err == nil {
		t.Fatal("a login nobody filed was taken")
	}
	if err := fileClaudeLogin("u", v["u"].OAuth); err != nil {
		t.Fatal(err)
	}
	v["u"].NeedsReauth = true
	v["u"].LoginGeneration = 1
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(apart.document), "secret-") {
		t.Errorf("the document holds a login: %s", apart.document)
	}
	got, err := loadVault()
	if err != nil {
		t.Fatal(err)
	}
	if got["u"].OAuth.AccessToken != "secret-1" || !got["u"].NeedsReauth || got["k"].APIKey != "sk" {
		t.Errorf("read: %+v %+v", got["u"], got["k"])
	}

	// A login changed and not filed is refused.
	changed := Vault{"u": {UUID: "u", Email: "a@x.io", LoginGeneration: 1, OAuth: OAuth{AccessToken: "secret-9"}}}
	if err := saveVault(changed); !errors.Is(err, state.ErrChanged) {
		t.Errorf("a login nobody filed was dropped unsaid: %v", err)
	}

	// A new login: the flag was the old one's, and a write of what was read before leaves it in place.
	next, _ := json.Marshal(OAuth{AccessToken: "secret-3", RefreshToken: "secret-4"})
	if err := store.FileLogin("u", next, "secret-4"); err != nil {
		t.Fatal(err)
	}
	got["u"].Plan = "max"
	if err := saveVault(got); err != nil {
		t.Errorf("a vault read before the new login was not written: %v", err)
	}
	if strings.Contains(string(apart.document), "secret-") {
		t.Errorf("the document holds a login: %s", apart.document)
	}
	got, err = loadVault()
	if err != nil {
		t.Fatal(err)
	}
	if got["u"].NeedsReauth || got["u"].OAuth.AccessToken != "secret-3" || got["u"].Plan != "max" {
		t.Errorf("after a new login: %+v", got["u"])
	}
	l := apart.logins["u"]
	l.Rejected = true
	apart.logins["u"] = l
	if got, err = loadVault(); err != nil || !got["u"].NeedsReauth {
		t.Errorf("a rejected login does not flag its account: %v", err)
	}
}
