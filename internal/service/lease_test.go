package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

type noMeter struct{}

func (noMeter) TakeLeaseBatch() (model.LeaseBatch, error) { return model.LeaseBatch{}, nil }
func (noMeter) AckLeaseBatch(string)                      {}
func (noMeter) HeldLeaseUsage([]string) (map[string]model.LeaseUsage, []model.LeaseBatch) {
	return nil, nil
}

// Review round 1, major 1: mints of one user at once, each in a transaction of its own as livewire
// runs a mutation, never pass the bound: at 255 live tokens, 32 mints leave exactly 256.
func TestLeaseMintBoundUnderConcurrentTransactions(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		f := newFixture(t, db)
		ctx, identity := f.login(t, "bob-sub", "bob@example.com", true)
		tokens, _ := repository.NewLeaseRepository(&repository.Options{Database: db})
		leases, err := NewLeaseService(&LeaseServiceOptions{LeaseRepository: tokens, UserRepository: f.userRepo, Meter: noMeter{}})
		if err != nil {
			t.Fatal(err)
		}
		for i := range 255 {
			if err := tokens.Create(context.Background(), &model.LeaseToken{ID: fmt.Sprintf("%032x", i+1), UserID: identity.UserID.String(),
				Label: "w", SecretHash: "hash", CreatedAt: time.Now(), LeaseUntil: time.Now().Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		created, conflicts := 0, 0
		// On PostgreSQL every transaction holds its connection before any of them mints, so the mints
		// really overlap; SQLite's transactions take the write lock at BEGIN and run one at a time.
		var open sync.WaitGroup
		if db.Dialect() == database.Postgres {
			open.Add(32)
		}
		for range 32 {
			wg.Go(func() {
				err := db.InTransaction(ctx, func(ctx context.Context) error {
					if db.Dialect() == database.Postgres {
						if _, err := db.Executor(ctx).ExecContext(ctx, "SELECT 1"); err != nil {
							return err
						}
						open.Done()
						open.Wait()
					}
					_, err := leases.Mint(ctx, "race", nil)
					return err
				})
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					created++
				case errors.Is(err, model.ErrConflict):
					conflicts++
				default:
					t.Errorf("a mint: %v", err)
				}
			})
		}
		wg.Wait()
		if created != 1 || conflicts != 31 {
			t.Fatalf("32 mints at 255 live: %d created, %d conflicts", created, conflicts)
		}
	})
}
