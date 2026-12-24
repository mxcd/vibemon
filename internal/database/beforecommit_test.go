package database_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/mxcd/vibemon/internal/testdatabase"
)

// Work before the commit runs in its order; the first that fails ends the commit: the rest does not run,
// the rollback work runs once, and the failure is the answer. A rollback runs none of it.
func TestBeforeCommitWorkDecidesTheCommit(t *testing.T) {
	db := testdatabase.SQLite(t)
	ctx := context.Background()
	failed := errors.New("failed")
	var order []string
	note := func(name string, err error) func() error {
		return func() error { order = append(order, name); return err }
	}
	run := func(end error, work ...func() error) error {
		order = nil
		return db.InTransaction(ctx, func(ctx context.Context) error {
			db.OnRollback(ctx, func() { order = append(order, "rollback") })
			for _, w := range work {
				if err := db.BeforeCommit(ctx, w); err != nil {
					t.Errorf("registering answered %v", err)
				}
			}
			order = append(order, "operation")
			return end
		})
	}
	if err := run(nil, note("first", nil), note("second", nil)); err != nil || !slices.Equal(order, []string{"operation", "first", "second"}) {
		t.Errorf("a commit: %v, %v", err, order)
	}
	if err := run(nil, note("first", failed), note("second", nil)); !errors.Is(err, failed) || !slices.Equal(order, []string{"operation", "first", "rollback"}) {
		t.Errorf("work that fails: %v, %v", err, order)
	}
	if err := run(failed, note("first", nil)); !errors.Is(err, failed) || !slices.Equal(order, []string{"operation", "rollback"}) {
		t.Errorf("a rollback: %v, %v", err, order)
	}
	order = nil
	if err := db.BeforeCommit(ctx, note("at once", failed)); !errors.Is(err, failed) || !slices.Equal(order, []string{"at once"}) {
		t.Errorf("without a transaction: %v, %v", err, order)
	}
}
