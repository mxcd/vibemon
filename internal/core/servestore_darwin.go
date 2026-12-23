package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// serveStore is the secret store of a server on a Mac: the vault is a file in its state directory, as on Linux, and
// there is no login of Claude Code. So it shares nothing with the desktop app, and no login gets two refreshers.
type serveStore struct{ fileSecrets }

func (s serveStore) read(service string) (string, error) {
	if service == ccService {
		return "", fmt.Errorf("a server on a Mac has no login of Claude Code: %w", fs.ErrNotExist)
	}
	return s.fileSecrets.read(service)
}

func (s serveStore) write(service, secret string) error {
	if service == ccService {
		return errors.New("a server on a Mac does not write Claude Code's login")
	}
	return s.fileSecrets.write(service, secret)
}

func (s serveStore) remove(service string) error {
	if service == ccService {
		return errors.New("a server on a Mac does not remove Claude Code's login")
	}
	return s.fileSecrets.remove(service)
}

// openServeStore closes the keychain to this process and puts serve's own store in its place. A store that is
// neither (a test's) stays.
func openServeStore() error {
	claimServer()
	switch secrets.(type) {
	case keychain, serveStore:
	default:
		return nil
	}
	homes := userHomes()
	for name, desktop := range map[string]string{
		"VIBEMON_STATE":       filepath.Join("Library", "Application Support", "vibemon"),
		"VIBEMON_CODEX_HOMES": filepath.Join(".vibemon", "codex"),
	} {
		dir := os.Getenv(name)
		if dir == "" {
			return fmt.Errorf("vibemon serve on macOS needs %s: it shares no directory and no keychain with the desktop app", name)
		}
		for _, home := range homes {
			if sameDir(dir, filepath.Join(home, desktop)) {
				return fmt.Errorf("vibemon serve on macOS: %s is the desktop app's own directory, give it one of its own", name)
			}
		}
	}
	// Fixed here: what changes the environment later moves no vault.
	vault := filepath.Join(os.Getenv("VIBEMON_STATE"), "vault.json")
	secrets = serveStore{fileSecrets{path: func(string) string { return vault }}}
	return nil
}
