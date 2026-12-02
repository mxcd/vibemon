// Package testdatabase gives tests a migrated database of each dialect: SQLite in a temporary file
// and PostgreSQL 18 from govengers/postgrestest, a database of its own per test (TST-016).
package testdatabase

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/govengers/postgrestest"

	"github.com/mxcd/vibemon/internal/database"
)

var postgres = postgrestest.New(&postgrestest.Options{})

// Main runs the package's tests and stops the PostgreSQL server afterwards; call it from TestMain:
// os.Exit(testdatabase.Main(m).Run()).
func Main(m postgrestest.TestingM) postgrestest.TestingM { return postgres.Main(m) }

// SQLite opens a migrated SQLite database in the test's temporary directory.
func SQLite(t testing.TB) *database.Database {
	t.Helper()
	return open(t, &database.Options{SQLitePath: filepath.Join(t.TempDir(), "vibemon.db")})
}

// Postgres opens a migrated PostgreSQL database of the test's own.
func Postgres(t testing.TB) *database.Database {
	t.Helper()
	return open(t, &database.Options{URL: postgres.Database(t)})
}

// ForEachDialect runs test once per dialect, as a subtest named after it, each on a fresh database.
func ForEachDialect(t *testing.T, test func(t *testing.T, db *database.Database)) {
	t.Helper()
	for _, dialect := range []struct {
		name string
		open func(testing.TB) *database.Database
	}{{string(database.SQLite), SQLite}, {string(database.Postgres), Postgres}} {
		t.Run(dialect.name, func(t *testing.T) { test(t, dialect.open(t)) })
	}
}

func open(t testing.TB, options *database.Options) *database.Database {
	t.Helper()
	ctx := context.Background()
	db, err := database.Open(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return db
}

// PostgresURL is the URL of a PostgreSQL database of the test's own, not migrated: for code that
// opens and migrates the database itself.
func PostgresURL(t testing.TB) string {
	t.Helper()
	return postgres.Database(t)
}
