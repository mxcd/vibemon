package core

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The import renames login files: the user's own directories are refused however they are named, and
// whatever HOME says.
func TestImportRefusesTheUsersOwnDirectories(t *testing.T) {
	root := t.TempDir()
	home, system := filepath.Join(root, "set"), filepath.Join(root, "system")
	t.Setenv("HOME", home)
	before := systemHome
	systemHome = func() (string, error) { return system, nil }
	t.Cleanup(func() { systemHome = before })

	state := filepath.Join(root, "state")
	for _, dir := range []string{state, filepath.Join(home, ".codex", "sub"), filepath.Join(system, ".codex")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(home, ".codex", "sub"), link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(home)
	refused := map[string]struct{ dir, want string }{
		"the interactive home":         {filepath.Join(home, ".codex"), "interactive"},
		"a relative path":              {".codex", "interactive"},
		"the home HOME does not say":   {filepath.Join(system, ".codex"), "interactive"},
		"a directory in it, not there": {filepath.Join(system, ".codex", "new", "homes"), "interactive"},
		"a link into it":               {link, "interactive"},
	}
	if runtime.GOOS == "darwin" {
		refused["other letter case"] = struct{ dir, want string }{filepath.Join(home, ".CODEX"), "interactive"}
		refused["the desktop app's homes"] = struct{ dir, want string }{filepath.Join(".vibemon", "codex"), "desktop app"}
		refused["the desktop app's state of the other home"] = struct{ dir, want string }{
			filepath.Join(system, "Library", "Application Support", "vibemon"), "desktop app"}
	}
	for name, c := range refused {
		source, err := OpenImportSource(state, c.dir)
		if err == nil {
			source.Close()
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s (%s): %v", name, c.dir, err)
		}
	}
	source, err := OpenImportSource(state, filepath.Join(root, "codex"))
	if err != nil {
		t.Fatalf("a directory of its own: %v", err)
	}
	source.Close()
}

// A process without a home must not take the directory it runs in for one.
func TestAnEmptyHomeIsNoHome(t *testing.T) {
	t.Setenv("HOME", "")
	before := systemHome
	systemHome = func() (string, error) { return "", nil }
	t.Cleanup(func() { systemHome = before })
	if homes := userHomes(); len(homes) != 0 {
		t.Errorf("homes: %q", homes)
	}
}
