package database_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/govengers/livewire"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

// leads writes the leadership row: the epoch, active for another minute.
func leads(t *testing.T, db *database.Database, epoch int) {
	t.Helper()
	if _, err := db.PostgresPool().Exec(context.Background(),
		`UPDATE leadership SET epoch = $1, until = clock_timestamp() + interval '1 minute'`, epoch); err != nil {
		t.Fatal(err)
	}
}

func begin(t *testing.T, db *database.Database) (context.Context, *database.Transaction) {
	t.Helper()
	ctx := context.Background()
	transaction, err := db.Begin(ctx, livewire.TransactionDetails{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = transaction.Rollback(ctx) })
	writing := livewire.WithTransaction(ctx, transaction)
	if _, err := db.Executor(writing).ExecContext(ctx, `CREATE TABLE written (id int)`); err != nil {
		t.Fatal(err)
	}
	return ctx, transaction.(*database.Transaction)
}

func TestAWriteIsRefusedOnceTheEpochIsOver(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]string{
		"another has taken over": `UPDATE leadership SET epoch = 2, until = clock_timestamp() + interval '1 minute'`,
		"the time has run out":   `UPDATE leadership SET epoch = 1, until = clock_timestamp()`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := testdatabase.Postgres(t)
			db.Fence(func() int64 { return 1 })
			if _, err := db.PostgresPool().Exec(context.Background(), row); err != nil {
				t.Fatal(err)
			}
			undone := 0
			err := db.InTransaction(context.Background(), func(ctx context.Context) error {
				db.OnRollback(ctx, func() { undone++ })
				_, err := db.Executor(ctx).ExecContext(ctx, `CREATE TABLE written (id int)`)
				return err
			})
			var there bool
			if scan := db.PostgresPool().QueryRow(context.Background(), `SELECT to_regclass('written') IS NOT NULL`).Scan(&there); scan != nil {
				t.Fatal(scan)
			}
			if !errors.Is(err, model.ErrBusy) || there || undone != 1 {
				t.Errorf("the write: %v, written: %v, rollback work ran %d times", err, there, undone)
			}
		})
	}
}

// The migrations and the start write before the process is active.
func TestAProcessThatWasNeverActiveWrites(t *testing.T) {
	t.Parallel()
	db := testdatabase.Postgres(t)
	db.Fence(func() int64 { return 0 })
	ctx, transaction := begin(t, db)
	if err := transaction.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestAnOpenTransactionDoesNotKeepTheActiveOneFromRenewing(t *testing.T) {
	t.Parallel()
	db := testdatabase.Postgres(t)
	leads(t, db, 1)
	db.Fence(func() int64 { return 1 })
	ctx, transaction := begin(t, db)
	renewal, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := db.PostgresPool().Exec(renewal, `UPDATE leadership SET until = clock_timestamp() + interval '10 seconds'`); err != nil {
		t.Fatalf("the renewal beside an open transaction: %v", err)
	}
	if err := transaction.Commit(ctx); err != nil {
		t.Fatalf("the commit after it: %v", err)
	}
}

func TestAProcessStoppedAfterTheFenceHoldsTheRowForSecondsOnly(t *testing.T) {
	t.Parallel()
	db := testdatabase.Postgres(t)
	leads(t, db, 1)
	db.Fence(func() int64 { return 1 })
	ctx, transaction := begin(t, db)
	if err := transaction.FenceNow(ctx); err != nil {
		t.Fatal(err)
	}
	takeover, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	began := time.Now()
	if _, err := db.PostgresPool().Exec(takeover, `UPDATE leadership SET epoch = 2`); err != nil {
		t.Fatalf("another takes over: %v", err)
	}
	if held := time.Since(began); held < 2*time.Second || held > 8*time.Second {
		t.Errorf("the row was held for %s, about 3 s expected", held)
	}
	if err := transaction.Commit(ctx); err == nil {
		t.Error("the stopped transaction committed")
	}
}
