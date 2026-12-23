package core

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/state"
)

// accountChanges are the dashboard's ways to change an account, on a server that has one ChatGPT
// login, one API key and one Claude login already.
func accountChanges(t *testing.T) (*memStore, map[string]func() error) {
	t.Helper()
	m := sharedStore(t)
	s := quietServe(t)
	usageByToken(t, map[string]string{"tok-a": "a@x.io", "tok-b": "b@x.io"})
	profileServer(t, "u-srv", "srv@x.io")
	admit := func(string, bool) error { return nil }
	auth := func(token string) []byte {
		return []byte(`{"tokens":{"access_token":"` + token + `","refresh_token":"rt-` + token + `","account_id":"acct"}}`)
	}
	claude := func(token string) []byte {
		return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"%s","refreshToken":"r-%s","expiresAt":%d}}`,
			token, token, time.Now().Add(6*time.Hour).UnixMilli()))
	}
	if _, err := s.AddCodexLogin(auth("tok-a"), "", admit); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddAPIKey(kindClaude, "key", "sk-ant-api03-k", 0, admit); err != nil {
		t.Fatal(err)
	}
	filed := func(_ *model.Filing, err error) error { return err }
	return m, map[string]func() error{
		"a Claude login":  func() error { return filed(s.AddClaudeLogin(claude("A"), admit)) },
		"a setup-token":   func() error { return filed(s.AddClaudeToken("t@x.io", "sk-ant-oat01-t", admit)) },
		"an API key":      func() error { return filed(s.AddAPIKey(kindClaude, "other", "sk-ant-api03-o", 0, admit)) },
		"a ChatGPT login": func() error { return filed(s.AddCodexLogin(auth("tok-b"), "", admit)) },
		"a removal":       func() error { return s.Remove("codex:a@x.io") },
		"an order":        func() error { return s.SetOrder(kindCodex, []string{"codex:a@x.io"}) },
		"a reserve":       func() error { return s.SetReserve("codex:a@x.io", 10, nil) },
	}
}

// A store that does not answer says nothing about what was asked for: it is busy, not invalid.
func TestAStoreThatDoesNotAnswerIsBusy(t *testing.T) {
	for _, broken := range []string{"reads", "writes"} {
		m, changes := accountChanges(t)
		lost := errors.New("connection refused")
		if broken == "reads" {
			m.noReads = lost
		} else {
			m.noWrites = lost
		}
		for name, change := range changes {
			if err := change(); !errors.Is(err, model.ErrBusy) || errors.Is(err, model.ErrInvalid) {
				t.Errorf("%s, no %s: %v", name, broken, err)
			}
		}
	}
}

// The login alone does not answer: the vault document reads and writes.
func TestALoginThatDoesNotAnswerIsBusy(t *testing.T) {
	lost := errors.New("connection refused")
	for change, breaks := range map[string]func(*memStore){
		"a ChatGPT login": func(m *memStore) { m.unread = lost },
		"a removal":       func(m *memStore) { m.noRemove = lost },
	} {
		m, changes := accountChanges(t)
		breaks(m)
		if err := changes[change](); !errors.Is(err, model.ErrBusy) || errors.Is(err, model.ErrInvalid) {
			t.Errorf("%s: %v", change, err)
		}
	}
}

func TestARefusedLoginIsNotBusy(t *testing.T) {
	for _, refusal := range []error{state.ErrSpent, &state.HeldError{AccountKey: "codex:a@x.io"}, state.ErrRejected, state.ErrAttemptOpen} {
		m, changes := accountChanges(t)
		m.noWrites = refusal
		if err := changes["a ChatGPT login"](); !errors.Is(err, model.ErrInvalid) || errors.Is(err, model.ErrBusy) {
			t.Errorf("%v: %v", refusal, err)
		}
	}
}
