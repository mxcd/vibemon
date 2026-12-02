package database_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/govengers/livewire"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

func TestMain(m *testing.M) { os.Exit(testdatabase.Main(m).Run()) }

// postgresWithPool opens a PostgreSQL database of the test's own whose main pool has size
// connections.
func postgresWithPool(t *testing.T, size string, sideWait time.Duration) *database.Database {
	t.Helper()
	url := testdatabase.PostgresURL(t)
	separator := "?"
	if strings.Contains(url, "?") {
		separator = "&"
	}
	db, err := database.Open(context.Background(), &database.Options{URL: url + separator + "pool_max_conns=" + size, SideWait: sideWait})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// Review round 4, finding 1: with every connection of the main pool held by a mutation's
// transaction, a claim of one of them still gets a connection, and it waits for a row lock at most
// the lock timeout.
func TestExclusiveNeverWaitsForAMutationsConnection(t *testing.T) {
	db := postgresWithPool(t, "2", 0)
	ctx := context.Background()
	var held []livewire.Transaction
	for range 2 {
		transaction, err := db.Begin(ctx, livewire.TransactionDetails{})
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, transaction)
	}
	defer func() {
		for _, transaction := range held {
			_ = transaction.Rollback(ctx)
		}
	}()
	mutation := livewire.WithTransaction(ctx, held[0])
	done := make(chan error, 1)
	go func() {
		done <- db.Exclusive(mutation, func(ctx context.Context) error {
			var timeout string
			if err := db.Executor(ctx).QueryRowContext(ctx, `SHOW lock_timeout`).Scan(&timeout); err != nil {
				return err
			}
			if timeout != "5s" {
				return errors.New("lock_timeout is " + timeout)
			}
			return nil
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the claim waits for a connection the mutations hold")
	}
}

// Review round 5, finding 1: with every connection of the main pool held by a read's transaction, a
// history read beside one of them still gets a connection, on a pool that only reads.
func TestAsideNeverWaitsForAReadsConnection(t *testing.T) {
	db := postgresWithPool(t, "2", 0)
	ctx := context.Background()
	var held []livewire.Transaction
	for range 2 {
		transaction, err := db.Begin(ctx, livewire.TransactionDetails{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, transaction)
	}
	defer func() {
		for _, transaction := range held {
			_ = transaction.Rollback(ctx)
		}
	}()
	read := livewire.WithTransaction(ctx, held[0])
	done := make(chan error, 1)
	go func() {
		done <- db.Aside(read, func(ctx context.Context) error {
			var readOnly, timeout string
			if err := db.Executor(ctx).QueryRowContext(ctx, `SELECT current_setting('default_transaction_read_only'), current_setting('statement_timeout')`).Scan(&readOnly, &timeout); err != nil {
				return err
			}
			if readOnly != "on" || timeout != "30s" {
				return errors.New("the aside connection reads " + readOnly + ", statement_timeout " + timeout)
			}
			return nil
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the history read waits for a connection the reads hold")
	}
}

// Review rounds 4 and 5, finding 1: once the connections of Exclusive's or Aside's pool are taken,
// the next call waits a bounded time and answers busy without running; it runs again as soon as one
// is free.
func TestSidePoolsAnswerBusyAfterABoundedWait(t *testing.T) {
	db := postgresWithPool(t, "4", 200*time.Millisecond)
	for name, side := range map[string]func(context.Context, func(context.Context) error) error{"exclusive": db.Exclusive, "aside": db.Aside} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			release := make(chan struct{})
			started := make(chan struct{}, 2)
			finished := make(chan error, 2)
			for range 2 {
				go func() {
					finished <- side(ctx, func(context.Context) error {
						started <- struct{}{}
						<-release
						return nil
					})
				}()
			}
			<-started
			<-started
			ran := false
			begun := time.Now()
			err := side(ctx, func(context.Context) error { ran = true; return nil })
			if !errors.Is(err, model.ErrBusy) || ran || time.Since(begun) > 5*time.Second {
				t.Fatalf("a third call: %v, ran %v, after %s", err, ran, time.Since(begun))
			}
			close(release)
			for range 2 {
				if err := <-finished; err != nil {
					t.Fatal(err)
				}
			}
			if err := side(ctx, func(context.Context) error { ran = true; return nil }); err != nil || !ran {
				t.Fatalf("a call once a connection is free: %v, ran %v", err, ran)
			}
		})
	}
	if err := db.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
}
