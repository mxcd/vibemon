package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mxcd/vibemon/internal/testdatabase"
)

// The command migrates a database, imports the installation it is pointed at and reports a second run.
func TestStateImportCommand(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DATABASE_URL", testdatabase.PostgresURL(t))
	t.Setenv("VIBEMON_SEAL_KEYS", "one:"+base64.StdEncoding.EncodeToString([]byte("a made-up key of thirty-two byte")))
	state, homes := t.TempDir(), t.TempDir()
	vault := `{"key:a":{"uuid":"key:a","email":"a","apiKey":"made-up key"}}`
	if err := os.WriteFile(filepath.Join(state, "vault.json"), []byte(vault), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"the import is complete", "nothing was changed"} {
		var out strings.Builder
		if err := runState([]string{"import", "--state", state, "--codex-homes", homes}, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), want) {
			t.Fatalf("%q does not say %q", out.String(), want)
		}
	}
	for _, args := range [][]string{nil, {"export"}, {"import"}, {"import", "--state", state}} {
		if err := runState(args, &strings.Builder{}); err == nil || err.Error() != stateUsage {
			t.Fatalf("%v: %v", args, err)
		}
	}
}
