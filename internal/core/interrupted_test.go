package core

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// A refresh left open by another process, once the access token has run out, is a login to sign in
// again: it says so until the generation changes or the attempt ends.
func TestAnInterruptedRefreshAsksForASignIn(t *testing.T) {
	m := sharedStore(t)
	usageAt(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Replace(codexFixtureProBothWindows, "pro@example.com", "a@x.io", 1))
	})
	past, ahead := time.Now().Add(-time.Minute), time.Now().Add(time.Hour)
	claude := func(expires time.Time) *Account {
		return &Account{UUID: "u", Email: "c@x.io", OAuth: OAuth{AccessToken: "c", RefreshToken: "rc", ExpiresAt: expires.UnixMilli()}}
	}
	for name, expires := range map[string]time.Time{"run out": past, "still good": ahead} {
		t.Run(name, func(t *testing.T) {
			if _, err := adoptCodexAuth(codexAuthFile(fakeJWT(name, expires)), ""); err != nil {
				t.Fatal(err)
			}
			a := claude(expires)
			if err := fileClaudeLogin("u", a.OAuth); err != nil {
				t.Fatal(err)
			}
			v, err := loadVault()
			if err != nil {
				t.Fatal(err)
			}
			v["u"] = a
			if err := saveVault(v); err != nil {
				t.Fatal(err)
			}
			interrupted := func(want bool) {
				t.Helper()
				v, err := loadVault()
				if err != nil {
					t.Fatal(err)
				}
				if err := saveVault(v); err != nil { // the document keeps nothing of it
					t.Fatal(err)
				}
				for _, key := range []string{"u", "codex:a@x.io"} {
					if v[key].NeedsReauth != want || v[key].Interrupted != want {
						t.Errorf("%s: needs a login %v, interrupted %v, want %v", key, v[key].NeedsReauth, v[key].Interrupted, want)
					}
				}
			}
			open := func(is bool) {
				for _, key := range []string{"u", "codex:a@x.io"} {
					login := m.logins[key]
					login.Open = is
					m.logins[key] = login
				}
			}
			interrupted(false)
			open(true)
			interrupted(name == "run out")
			if name == "run out" {
				s := &Serve{server: newServer(&serverConfig{})}
				s.server.mon = newServerMonitor()
				s.server.mon.poll(true)
				accounts := s.server.mon.shown().Accounts
				if len(accounts) != 2 || slices.ContainsFunc(accounts, func(a panelAccount) bool {
					return !a.NeedsReauth || a.Error != "a refresh was interrupted: sign in again"
				}) {
					t.Errorf("shown: %+v", accounts)
				}
			}
			open(false)
			interrupted(false)
		})
	}
}
