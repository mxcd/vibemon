package database_test

import (
	"context"
	"errors"
	"testing"

	"github.com/mxcd/vibemon/internal/testdatabase"
)

// Review round 4, finding 2: rollback work runs once when the transaction does not commit, never
// when it commits, and never without a transaction.
func TestOnRollbackRunsOnlyWhenNothingCommits(t *testing.T) {
	db := testdatabase.SQLite(t)
	ctx := context.Background()
	runs := 0
	failed := errors.New("the call failed")
	if err := db.InTransaction(ctx, func(ctx context.Context) error {
		db.OnRollback(ctx, func() { runs++ })
		return failed
	}); !errors.Is(err, failed) || runs != 1 {
		t.Fatalf("a rolled back transaction: %v, ran %d times", err, runs)
	}
	if err := db.InTransaction(ctx, func(ctx context.Context) error {
		db.OnRollback(ctx, func() { runs++ })
		return nil
	}); err != nil || runs != 1 {
		t.Fatalf("a committed transaction: %v, ran %d times", err, runs)
	}
	db.OnRollback(ctx, func() { runs++ })
	if runs != 1 {
		t.Fatal("rollback work ran without a transaction")
	}
}
