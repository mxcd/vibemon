package core

import (
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/state"
)

// memStore is a store that is not files: documents and logins in memory.
type memStore struct {
	mu        sync.Mutex
	documents map[string][]byte
	logins    map[string]state.Login
	runs      map[string][]byte
	meter     []byte
	earlier   []state.Request
	finished  map[string][]byte // by request id
	unread    error             // what Login answers, when set
}

func (m *memStore) Read(name string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	body, ok := m.documents[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return slices.Clone(body), nil
}

func (m *memStore) Write(name string, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.documents[name] = slices.Clone(body)
	return nil
}

func (m *memStore) Login(key string) (state.Login, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unread != nil {
		return state.Login{}, m.unread
	}
	login, ok := m.logins[key]
	if !ok {
		return state.Login{}, fs.ErrNotExist
	}
	return login, nil
}

func (m *memStore) FileLogin(key string, body []byte, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logins[key] = state.Login{Body: slices.Clone(body), Generation: m.logins[key].Generation + 1}
	return nil
}

func (m *memStore) RemoveLogin(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.logins, key)
	return nil
}

func (m *memStore) Refresh(key string, send func([]byte) ([]byte, string, error)) error {
	login, err := m.Login(key)
	if err != nil {
		return err
	}
	next, refreshToken, err := send(login.Body)
	if err != nil {
		return err
	}
	return m.FileLogin(key, next, refreshToken)
}

func (m *memStore) Runs() (map[string][]byte, []byte, []state.Request, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.runs), m.meter, slices.Clone(m.earlier), nil
}

func (m *memStore) SaveRuns(changed map[string][]byte, gone []string, meter []byte, ended []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	maps.Copy(m.runs, changed)
	for _, id := range gone {
		delete(m.runs, id)
	}
	m.meter = meter
	m.earlier = slices.DeleteFunc(m.earlier, func(r state.Request) bool { return slices.Contains(ended, r.ID) })
	return nil
}

func (m *memStore) Dispatch(request state.Request, run []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runs[request.RunID] = slices.Clone(run)
	return nil
}

func (m *memStore) Finish(id string, result []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finished[id] = slices.Clone(result)
	return nil
}

// sharedStore puts a memStore in place of the files, as serve does with the database, and takes every
// directory away: a shared serve writes none.
func sharedStore(t *testing.T) *memStore {
	t.Helper()
	sandbox(t)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o400); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"HOME", "VIBEMON_STATE", "VIBEMON_CODEX_HOMES", "XDG_CONFIG_HOME"} {
		t.Setenv(name, filepath.Join(file, name))
	}
	m := &memStore{documents: map[string][]byte{}, logins: map[string]state.Login{}, runs: map[string][]byte{}, finished: map[string][]byte{}}
	before := store
	store = splitLogins{m}
	t.Cleanup(func() { store = before })
	return m
}

func TestASharedStoreNeedsNoDirectory(t *testing.T) {
	m := sharedStore(t)
	email := "a@x.io"
	usage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Replace(codexFixtureProBothWindows, "pro@example.com", email, 1)))
	}))
	t.Cleanup(usage.Close)
	before := codexUsageURL
	codexUsageURL = usage.URL
	t.Cleanup(func() { codexUsageURL = before })

	old := fakeJWT("old", time.Now().Add(time.Minute))
	raw := []byte(`{"tokens":{"access_token":"` + old + `","refresh_token":"rt-1","account_id":"acct"}}`)
	home, err := adoptCodexAuth(raw, email)
	if err != nil {
		t.Fatalf("filing: %v", err)
	}
	if v, err := loadVault(); err != nil || v[codexKey(email)] == nil || len(m.logins) != 1 {
		t.Fatalf("filed: %v %v, %d logins", err, v, len(m.logins))
	}
	fresh := fakeJWT("new", time.Now().Add(240*time.Hour))
	tokenServer(t, http.StatusOK, `{"access_token":"`+fresh+`","refresh_token":"rt-2"}`)
	if a, err := refreshCodexAuth(home, old, time.Now()); err != nil || a.Tokens.AccessToken != fresh {
		t.Fatalf("refresh: %v", err)
	}
	if err := updatePrefs(func(p *prefs) error { p.AutoSwitch = true; return nil }); err != nil {
		t.Fatalf("preferences: %v", err)
	}
	if _, err := updateFleet(func(st *fleetState) {}); err != nil {
		t.Fatalf("ledger: %v", err)
	}
	unlock, err := vaultLock(true)
	if err != nil {
		t.Fatalf("the vault's lock: %v", err)
	}
	if _, err := vaultLock(false); !errors.Is(err, errVaultBusy) {
		t.Errorf("a held lock: %v", err)
	}
	unlock()
	unlock() // twice does no harm, as with a file

	// A database that does not answer says nothing about the login it holds: nothing is written over it.
	m.unread = errors.New("no answer")
	if _, err := adoptCodexAuth(raw, email); !errors.Is(err, m.unread) {
		t.Errorf("filing over an unread login: %v", err)
	}
}
