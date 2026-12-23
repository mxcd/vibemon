package core

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/state"
)

func codexAuthFile(token string) []byte {
	return []byte(`{"tokens":{"access_token":"` + token + `","refresh_token":"rt-` + token + `","account_id":"acct"}}`)
}

// A login is identified once: a filing that got that answer does not fail for want of a second one.
func TestACodexLoginIsIdentifiedOnce(t *testing.T) {
	sharedStore(t)
	lookups := 0
	usageAt(t, func(w http.ResponseWriter, _ *http.Request) {
		if lookups++; lookups > 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, strings.Replace(codexFixtureProBothWindows, "pro@example.com", "a@x.io", 1))
	})
	if _, err := adoptCodexAuth(codexAuthFile(fakeJWT("a", time.Now().Add(time.Hour))), ""); err != nil || lookups != 1 {
		t.Errorf("%v, %d lookups", err, lookups)
	}
	if v, err := loadVault(); err != nil || v["codex:a@x.io"] == nil {
		t.Errorf("not filed: %v %v", err, v)
	}
}

// A filing that fails after its write leaves the newer login in a shared store.
func TestAFailedFilingPutsNoOlderLoginBackIntoASharedStore(t *testing.T) {
	m := sharedStore(t)
	usageByToken(t, map[string]string{"tok-0": "a@x.io", "tok-1": "a@x.io"})
	if _, err := adoptCodexAuth(codexAuthFile("tok-0"), ""); err != nil {
		t.Fatal(err)
	}
	store = splitLogins{deafStore{m}} // the vault document takes no write
	if _, err := adoptCodexAuth(codexAuthFile("tok-1"), ""); !errors.Is(err, state.ErrNotActive) {
		t.Fatal(err)
	}
	if held := string(m.logins["codex:a@x.io"].Body); held != string(codexAuthFile("tok-1")) {
		t.Errorf("held: %s", held)
	}
}
