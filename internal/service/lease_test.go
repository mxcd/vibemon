package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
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
func (noMeter) Active() bool { return true }

// Review round 1, major 1: mints of one user at once, each in a transaction of its own as livewire
// runs a mutation, never pass the bound: at 255 live tokens, 32 mints leave exactly 256.
func TestLeaseMintBoundUnderConcurrentTransactions(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { mintBoundUnderConcurrency(t, testdatabase.SQLite(t)) })
	// The 32 transactions each hold a connection at once: the pool has room for them (pgx's default
	// is max(4, NumCPU), and a smaller pool would wait for itself at the barrier).
	t.Run("postgres", func(t *testing.T) {
		ctx := context.Background()
		url, separator := testdatabase.PostgresURL(t), "?"
		if strings.Contains(url, "?") {
			separator = "&"
		}
		db, err := database.Open(ctx, &database.Options{URL: url + separator + "pool_max_conns=40"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if err := db.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		mintBoundUnderConcurrency(t, db)
	})
}

func mintBoundUnderConcurrency(t *testing.T, db *database.Database) {
	f := newFixture(t, db)
	ctx, identity := f.login(t, "bob-sub", "bob@example.com", true)
	tokens, _ := repository.NewLeaseRepository(&repository.Options{Database: db})
	leases, err := NewLeaseService(&LeaseServiceOptions{LeaseRepository: tokens, UserRepository: f.userRepo, NamedPools: f.named, Meter: noMeter{}})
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
				_, err := leases.Mint(ctx, "race", "", nil)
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
}

// steppingMeter holds nothing and moves the clock on while what is in flight is read, as time passes
// during a read.
type steppingMeter struct {
	noMeter
	clock *time.Time
	step  time.Duration
}

func (m steppingMeter) HeldLeaseUsage([]string) (map[string]model.LeaseUsage, []model.LeaseBatch) {
	*m.clock = m.clock.Add(m.step)
	return nil, nil
}

// Review round 2: the lapse is judged as of a time before what is in flight is read. A lease that
// runs out while the read takes its snapshot of the requests in flight is still live for that read
// (a request entering meanwhile checks its token before the lease ran out and may run), so the
// label is not final.
func TestLeaseUsageJudgesTheLapseBeforeTheInFlight(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		f := newFixture(t, db)
		ctx, _ := f.login(t, "bob-sub", "bob@example.com", true)
		tokens, _ := repository.NewLeaseRepository(&repository.Options{Database: db})
		minted := time.Now().UTC().Truncate(time.Microsecond)
		clock := minted
		leases, err := NewLeaseService(&LeaseServiceOptions{LeaseRepository: tokens, UserRepository: f.userRepo, NamedPools: f.named,
			Meter: steppingMeter{clock: &clock, step: 2 * time.Minute}, Clock: func() time.Time { return clock }})
		if err != nil {
			t.Fatal(err)
		}
		sixty := 60
		if _, err := leases.Mint(ctx, "w-1", "", &sixty); err != nil {
			t.Fatal(err)
		}
		clock = minted.Add(59 * time.Second)
		if u, err := leases.Usage(ctx, "w-1"); err != nil || u.Final {
			t.Fatalf("a lease that lapses during the read: %+v %v", u, err)
		}
		if u, _ := leases.Usage(ctx, "w-1"); !u.Final { // the clock is past the lease now
			t.Fatalf("a lapsed lease: %+v", u)
		}
	})
}

// A usage read waits for a flush usageReadWait at most, then answers model.ErrBusy.
func TestLeaseUsageReadWaitIsBounded(t *testing.T) {
	db := testdatabase.SQLite(t)
	f := newFixture(t, db)
	ctx, _ := f.login(t, "bob-sub", "bob@example.com", true)
	tokens, _ := repository.NewLeaseRepository(&repository.Options{Database: db})
	leases, _ := NewLeaseService(&LeaseServiceOptions{LeaseRepository: tokens, UserRepository: f.userRepo, NamedPools: f.named, Meter: noMeter{}})
	defer func(wait time.Duration) { usageReadWait = wait }(usageReadWait)
	usageReadWait = 50 * time.Millisecond
	leases.flushing.Lock()
	_, err := leases.Usage(ctx, "w-1")
	leases.flushing.Unlock()
	if !errors.Is(err, model.ErrBusy) {
		t.Fatalf("a read behind a flush: %v", err)
	}
}

// handingOver stops being the active one while a read is under way.
type handingOver struct {
	noMeter
	over *bool
}

func (m handingOver) HeldLeaseUsage([]string) (map[string]model.LeaseUsage, []model.LeaseBatch) {
	*m.over = true
	return nil, nil
}

func (m handingOver) Active() bool { return !*m.over }

// What a process holds of a label says nothing once another is active: a request may run there under
// a lease this read saw revoked, so a read that outlasted the handover answers busy, never final.
func TestLeaseUsageOfAProcessThatHandedOverIsNotFinal(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		f := newFixture(t, db)
		ctx, _ := f.login(t, "bob-sub", "bob@example.com", true)
		tokens, _ := repository.NewLeaseRepository(&repository.Options{Database: db})
		over := false
		leases, err := NewLeaseService(&LeaseServiceOptions{LeaseRepository: tokens, UserRepository: f.userRepo, NamedPools: f.named,
			Meter: handingOver{over: &over}})
		if err != nil {
			t.Fatal(err)
		}
		if usage, err := leases.Usage(ctx, "w-1"); !errors.Is(err, model.ErrBusy) {
			t.Fatalf("a read that outlasted the handover: %+v %v", usage, err)
		}
	})
}
