package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"sync"

	"github.com/mxcd/vibemon/internal/state"
)

// store holds the documents the engine keeps: the vault, the fleet ledger and the preferences. The
// desktop app, the command line and a serve on its own keep them in files.
var store state.Store = &fileStore{}

// fileStore is state.Store for one process on its own: the documents lie where vibemon has always
// kept them. The callers hold the flocks (vault.lock, fleet.json.lock, prefs.lock) around their
// read-modify-write, as they always did; the store takes none.
type fileStore struct {
	mu   sync.Mutex
	runs map[string]json.RawMessage // what runs.json holds of the runs, once SaveRuns was called
}

var _ state.Store = (*fileStore)(nil)

// Active is always true: files have no other process to stand down for.
func (*fileStore) Active() bool { return true }

// Read returns the document. The vault is read through secrets: the keychain on a Mac.
func (f *fileStore) Read(name string) ([]byte, error) {
	switch name {
	case state.DocumentVault:
		raw, err := secrets.read(vaultService)
		return []byte(raw), err
	case state.DocumentFleet:
		return os.ReadFile(fleetPath())
	case state.DocumentPreferences:
		path, err := prefsPath()
		if err != nil {
			return nil, err
		}
		return os.ReadFile(path)
	}
	return nil, fmt.Errorf("no document %q: %w", name, fs.ErrNotExist)
}

// Write replaces the document atomically.
func (f *fileStore) Write(name string, body []byte) error {
	switch name {
	case state.DocumentVault:
		return secrets.write(vaultService, string(body))
	case state.DocumentFleet:
		return replaceFile(fleetPath(), body, 0o600)
	case state.DocumentPreferences:
		path, err := prefsPath()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		// exec reads this file while the settings page may be saving it; a half-written file would
		// load as "no policy" and run under any account.
		return replaceFile(path, body, 0o644)
	}
	return fmt.Errorf("no document %q", name)
}

// replaceFile writes body to a temporary file beside path and renames it into place.
func replaceFile(path string, body []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// dropVault removes the vault once it holds no account. A store that cannot remove a document keeps
// an empty one.
func dropVault() error {
	if f, ok := store.(*fileStore); ok {
		return f.removeVault()
	}
	return store.Write(state.DocumentVault, []byte("{}"))
}

func (f *fileStore) removeVault() error { return secrets.remove(vaultService) }

// runsDocument and meterDocument are runs.json: the runs, and beside them what the meter counts.
type runsDocument struct {
	Runs    map[string]json.RawMessage `json:"runs"`
	Spend   json.RawMessage            `json:"spend,omitempty"`
	Batches json.RawMessage            `json:"batches,omitempty"`
}

type meterDocument struct {
	Spend   json.RawMessage `json:"spend,omitempty"`
	Batches json.RawMessage `json:"batches,omitempty"`
}

// tornState: what is stored does not parse.
type tornState struct{ cause error }

func (e *tornState) Error() string { return e.cause.Error() }

// Runs reads runs.json. No earlier requests: a process on its own has none.
func (f *fileStore) Runs() (map[string][]byte, []byte, []state.Request, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// The next save names what differs from what is read here, so that is carried into it.
	f.runs = nil
	raw, err := os.ReadFile(runsPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil, nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	var doc runsDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, nil, nil, &tornState{err}
	}
	f.runs = doc.Runs
	runs := make(map[string][]byte, len(doc.Runs))
	for id, body := range doc.Runs {
		runs[id] = body
	}
	meter, err := json.Marshal(meterDocument{doc.Spend, doc.Batches})
	return runs, meter, nil, err
}

// SaveRuns writes runs.json. ended is of no use here: Dispatch wrote no request down.
func (f *fileStore) SaveRuns(changed map[string][]byte, gone []string, meter []byte, _ []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	runs := maps.Clone(f.runs)
	if runs == nil {
		runs = map[string]json.RawMessage{}
	}
	for id, body := range changed {
		runs[id] = body
	}
	for _, id := range gone {
		delete(runs, id)
	}
	var counted meterDocument
	if err := json.Unmarshal(meter, &counted); err != nil {
		return err
	}
	raw, err := json.Marshal(runsDocument{runs, counted.Spend, counted.Batches})
	if err == nil {
		err = os.MkdirAll(stateDir(), 0o700)
	}
	if err == nil {
		err = writeFileAtomic(runsPath(), raw, 0o600)
	}
	if err == nil {
		f.runs = runs
	}
	return err
}

// Dispatch writes nothing down: a process on its own counts its requests in memory.
func (f *fileStore) Dispatch(state.Request, []byte) error { return nil }

// Finish has nothing to take in, as Dispatch wrote nothing.
func (f *fileStore) Finish(string, []byte) error { return nil }

// Login returns the account's login. With files a Claude login lies in the vault document, a Codex one
// in the auth.json of the account's home.
func (f *fileStore) Login(key string) (state.Login, error) {
	if email, ok := codexEmailOfKey(key); ok {
		body, err := os.ReadFile(codexAuthPath(codexHome(email)))
		return state.Login{Body: body}, err
	}
	v, err := loadVault()
	if err != nil {
		return state.Login{}, err
	}
	a := v[key]
	if a == nil || a.OAuth.AccessToken == "" {
		return state.Login{}, fmt.Errorf("%s holds no login: %w", key, fs.ErrNotExist)
	}
	body, err := json.Marshal(a.OAuth)
	return state.Login{Body: body}, err
}

// FileLogin writes a Codex account's auth.json. A Claude login is stored with the vault document it is
// part of, by the caller's write of that.
func (f *fileStore) FileLogin(key string, body []byte, _ string) error {
	if email, ok := codexEmailOfKey(key); ok {
		return writeFileAtomic(codexAuthPath(codexHome(email)), body, 0o600)
	}
	return nil
}

// RemoveLogin deletes a Codex account's auth.json. A Claude login goes with its vault entry.
func (f *fileStore) RemoveLogin(key string) error {
	email, ok := codexEmailOfKey(key)
	if !ok {
		return nil
	}
	if err := os.Remove(codexAuthPath(codexHome(email))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Refresh sends the login and writes a Codex account's new one to its auth.json. A new Claude login is
// stored by the caller with the vault document. The caller holds vault.lock or the home's lock.
func (f *fileStore) Refresh(key string, send func([]byte) ([]byte, string, error)) error {
	if email, ok := codexEmailOfKey(key); ok {
		return refreshFile(codexAuthPath(codexHome(email)), send)
	}
	login, err := f.Login(key)
	if err != nil {
		return err
	}
	_, _, err = send(login.Body)
	return err
}

// refreshFile replaces the login at path by what send makes of it.
func refreshFile(path string, send func([]byte) ([]byte, string, error)) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	next, _, err := send(body)
	if err != nil || bytes.Equal(next, body) {
		return err
	}
	return writeFileAtomic(path, next, 0o600)
}

// lockLogin takes the lock a refresh of a Codex home takes, and a filing that writes the home's
// login: what is checked under it before a refresh still holds when the login is sent. With a store
// that is not files the home is no directory, and the lock a mutex under its name.
func lockLogin(home string) (release func(), err error) {
	if !inFiles() {
		return documentLock("login "+home, true)
	}
	return lockFile(filepath.Join(home, codexRefreshLock))
}
