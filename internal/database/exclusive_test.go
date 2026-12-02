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
func postgresWithPool(t *testing.T, size string, exclusiveWait time.Duration) *database.Database {
	t.Helper()
	url := testdatabase.PostgresURL(t)
	separator := "?"
	if strings.Contains(url, "?") {
		separator = "&"
	}
	db, err := database.Open(context.Background(), &database.Options{URL: url + separator + "pool_max_conns=" + size, ExclusiveWait: exclusiveWait})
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

// Review round 4, finding 1: once Exclusive's connections are taken, the next claim waits a bounded
// time and answers busy without running; it runs again as soon as one is free.
func TestExclusiveAnswersBusyAfterABoundedWait(t *testing.T) {
	db := postgresWithPool(t, "4", 200*time.Millisecond)
	ctx := context.Background()
	release := make(chan struct{})
	started := make(chan struct{}, 2)
	finished := make(chan error, 2)
	for range 2 {
		go func() {
			finished <- db.Exclusive(ctx, func(context.Context) error {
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
	err := db.Exclusive(ctx, func(context.Context) error { ran = true; return nil })
	if !errors.Is(err, model.ErrBusy) || ran || time.Since(begun) > 5*time.Second {
		t.Fatalf("a third claim: %v, ran %v, after %s", err, ran, time.Since(begun))
	}
	close(release)
	for range 2 {
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exclusive(ctx, func(context.Context) error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("a claim once a connection is free: %v, ran %v", err, ran)
	}
	if err := db.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}
