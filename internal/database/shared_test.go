package database_test

import (
	"context"
	"testing"

	"github.com/mxcd/vibemon/internal/testdatabase"
)

func TestSharedImported(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if imported, err := testdatabase.SQLite(t).SharedImported(ctx); err != nil || imported {
		t.Errorf("SQLite: %v %v", imported, err)
	}
	db := testdatabase.Postgres(t)
	if imported, err := db.SharedImported(ctx); err != nil || imported {
		t.Errorf("a fresh database: %v %v", imported, err)
	}
	if _, err := db.PostgresPool().Exec(ctx, `UPDATE leadership SET imported_at = now()`); err != nil {
		t.Fatal(err)
	}
	if imported, err := db.SharedImported(ctx); err != nil || !imported {
		t.Errorf("after an import: %v %v", imported, err)
	}
}
