package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/mxcd/vibemon/internal/state"
)

// The locks a writer of a document holds around its read-modify-write. Files are shared between
// processes (the menu bar app, a command, a serve), so the fileStore takes a flock in the state
// directory. Any other store has one writing process, the active one: a mutex does, and no directory
// has to be writable.

// inFiles reports whether the documents are files.
func inFiles() bool {
	_, files := store.(*fileStore)
	return files
}

// readDocument reads the document into what a writer changes and writes back, or what a decision is
// taken on. Only "not there" is empty: any other failure to read, taken for empty, would let the next
// write replace what is stored. A body that does not parse is passed over with files, as ever (parsed
// is false); any other store holds only what a serve wrote, so there it is an error.
func readDocument(name string, into any) (parsed bool, err error) {
	raw, err := store.Read(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(raw, into); err != nil {
		if inFiles() {
			return false, nil
		}
		return false, fmt.Errorf("the %s document does not parse: %w", name, err)
	}
	return true, nil
}

// errVaultBusy: vaultLock(false) found the vault's lock held.
var errVaultBusy = errors.New("vault.lock is held")

// lockVault serialises vault read-modify-write cycles: the menu bar app polls and saves while a CLI
// command may be adding a token. Callers hold it around load and save.
func lockVault() func() {
	release, err := vaultLock(true)
	if err != nil {
		return func() {}
	}
	return release
}

// vaultLock is lockVault that fails closed, for the server, whose invariant is one refresh per
// refresh token: an error when the file cannot be opened or locked, errVaultBusy when wait is false
// and another holder has it. Its caller refreshes nothing without the lock.
func vaultLock(wait bool) (unlock func(), err error) {
	return documentLock("vault.lock", wait)
}

// processLocks are the mutexes of a store that is not files, by store and name.
var processLocks sync.Map

type processLock struct {
	store state.Store
	name  string
}

// documentLock takes the lock called name; wait false answers errVaultBusy for one that is held.
func documentLock(name string, wait bool) (unlock func(), err error) {
	if !inFiles() {
		held, _ := processLocks.LoadOrStore(processLock{store, name}, &sync.Mutex{})
		mutex := held.(*sync.Mutex)
		if wait {
			mutex.Lock()
		} else if !mutex.TryLock() {
			return nil, errVaultBusy
		}
		return sync.OnceFunc(mutex.Unlock), nil
	}
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(stateDir(), name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errVaultBusy
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}
