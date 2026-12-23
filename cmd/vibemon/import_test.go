package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"

	"github.com/mxcd/vibemon/internal/testdatabase"
)

// The command migrates a database, imports the installation it is pointed at and reports a second run.
func TestStateImportCommand(t *testing.T) {
	// The server first: started under a test's HOME it would end with that directory.
	url := testdatabase.PostgresURL(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DATABASE_URL", url)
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

// The dry run is made before the new version has ever run: the database is the old version's, without
// the tables of the shared state.
func TestStateImportCheckOnTheDatabaseOfTheVersionBefore(t *testing.T) {
	url := testdatabase.PostgresURL(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DATABASE_URL", url)
	t.Setenv("VIBEMON_SEAL_KEYS", "one:"+base64.StdEncoding.EncodeToString([]byte("a made-up key of thirty-two byte")))
	ctx := context.Background()
	db, err := sql.Open("pgx", url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	// the SQL files up to 7; the sessions' migration, number 4, is Go and plays no part here
	migrations, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS("../../internal/database/migrations/postgres"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrations.UpTo(ctx, 7); err != nil {
		t.Fatal(err)
	}
	state, homes := t.TempDir(), t.TempDir()
	vault := `{"key:a":{"uuid":"key:a","email":"a","apiKey":"made-up key"}}`
	if err := os.WriteFile(filepath.Join(state, "vault.json"), []byte(vault), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := runState([]string{"import", "--state", state, "--codex-homes", homes, "--check"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"the import will make them", "the installation can be imported; nothing was written"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("%q does not say %q", out.String(), want)
		}
	}
	if version, err := migrations.GetDBVersion(ctx); err != nil || version != 7 {
		t.Errorf("the schema after the dry run: version %d, %v", version, err)
	}
	if _, err := os.Stat(filepath.Join(state, "vault.json")); err != nil {
		t.Errorf("the dry run touched the vault: %v", err)
	}
}
