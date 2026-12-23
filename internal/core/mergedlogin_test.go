package core

import (
	"errors"
	"io/fs"
	"testing"

	"github.com/mxcd/vibemon/internal/model"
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

// A removal and a merge that could not remove a login keep its entry: doing it again finishes the job.
func TestARemovalThatFailedIsFinishedByASecondOne(t *testing.T) {
	m := sharedStore(t)
	s := quietServe(t)
	usageByToken(t, map[string]string{"tok-0": "a@x.io"})
	if _, err := adoptCodexAuth(codexAuthFile("tok-0"), ""); err != nil {
		t.Fatal(err)
	}
	m.noRemove = errors.New("no answer")
	if err := s.Remove("codex:a@x.io"); !errors.Is(err, model.ErrBusy) {
		t.Fatalf("the first: %v", err)
	}
	if err := s.Remove("codex:a@x.io"); err != nil {
		t.Fatalf("the second: %v", err)
	}
	if v, err := loadVault(); err != nil || v["codex:a@x.io"] != nil || len(m.logins) != 0 {
		t.Errorf("left: %v %v, %d logins", err, v, len(m.logins))
	}
}

func TestAMergeThatFailedIsFinishedByASecondOne(t *testing.T) {
	m := sharedStore(t)
	if err := saveVault(Vault{"old": {UUID: "old", Email: "srv@x.io"}}); err != nil {
		t.Fatal(err)
	}
	if err := m.FileLogin("old", []byte(`{"accessToken":"o"}`), "rt-old"); err != nil {
		t.Fatal(err)
	}
	p := Profile{}
	p.Account.UUID, p.Account.Email = "new", "srv@x.io"
	file := func() error {
		_, err := fileLogin(p, OAuth{AccessToken: "n", RefreshToken: "r"}, "", nil)
		return err
	}
	m.noRemove = errors.New("no answer")
	if err := file(); !errors.Is(err, model.ErrBusy) {
		t.Fatalf("the first: %v", err)
	}
	if err := file(); err != nil {
		t.Fatalf("the second: %v", err)
	}
	v, err := loadVault()
	if err != nil || v["old"] != nil || v["new"] == nil {
		t.Errorf("the entries: %v %v", err, v)
	}
	if _, err := m.Login("old"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the merged entry's login: %v", err)
	}
}
