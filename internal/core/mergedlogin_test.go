package core

import (
	"errors"
	"testing"
)

// The login of an entry that a capture merges away goes with it.
func TestAMergedEntryLeavesNoLogin(t *testing.T) {
	m := sharedStore(t)
	if err := saveVault(Vault{"old": {UUID: "old", Email: "srv@x.io"}}); err != nil {
		t.Fatal(err)
	}
	if err := m.FileLogin("old", []byte(`{"accessToken":"o"}`), "rt-old"); err != nil {
		t.Fatal(err)
	}
	p := Profile{}
	p.Account.UUID, p.Account.Email = "new", "srv@x.io"
	if _, err := fileLogin(p, OAuth{AccessToken: "n", RefreshToken: "r"}, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Login("old"); err == nil {
		t.Error("the merged entry's login stayed")
	}
}

// A login that could not be read is not taken for none: its removal says so.
func TestARemovalWithAnUnreadLoginFails(t *testing.T) {
	m := sharedStore(t)
	usageByToken(t, map[string]string{"tok-0": "a@x.io"})
	if _, err := adoptCodexAuth(codexAuthFile("tok-0"), ""); err != nil {
		t.Fatal(err)
	}
	m.unread = errors.New("no answer")
	if err := dropCodexLogin("a@x.io"); !errors.Is(err, m.unread) {
		t.Errorf("removal: %v", err)
	}
	m.unread = nil
	if err := dropCodexLogin("a@x.io"); err != nil || len(m.logins) != 0 {
		t.Errorf("%v, %d logins", err, len(m.logins))
	}
}
