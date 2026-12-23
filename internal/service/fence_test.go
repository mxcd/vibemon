package service

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

// staleVault is the engine of a process that was stopped: it holds the account key:x, and does not
// know of it when it is added.
type staleVault struct {
	Pool
	order error
}

func (staleVault) Accounts() []model.PoolAccount { return []model.PoolAccount{{Key: "key:x"}} }

func (staleVault) AddAPIKey(_, _, _ string, _ float64, admit Admit) (*model.Filing, error) {
	if err := admit("key:x", false); err != nil {
		return nil, err
	}
	return &model.Filing{Key: "key:x"}, nil
}

func (v staleVault) SetOrder(string, []string) error { return v.order }

func (f *fixture) pool(t *testing.T, vault Pool) (*PoolService, *repository.AccountRepository) {
	t.Helper()
	options := &repository.Options{Database: f.db}
	accounts, _ := repository.NewAccountRepository(options)
	named, _ := repository.NewNamedPoolRepository(options)
	pool, err := NewPoolService(&PoolServiceOptions{Pool: vault, AccountRepository: accounts, UserRepository: f.userRepo,
		UnitOfWork: f.db, NamedPoolRepository: named})
	if err != nil {
		t.Fatal(err)
	}
	return pool, accounts
}

// A process whose time as the active one is over must not change who has what: each change runs in a
// transaction, as the live engine runs a mutation.
func TestAProcessWhoseEpochIsOverChangesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, change := range map[string]struct {
		byAdmin bool
		do      func(ctx context.Context, f *fixture, pool *PoolService, adminID string) error
	}{
		// the admin adds it: the claim drops bob's ownership
		"an account of a key another has got": {true, func(ctx context.Context, _ *fixture, pool *PoolService, _ string) error {
			_, err := pool.AddAccount(ctx, AddAccountInput{Kind: model.KindClaude, Method: MethodKey, Name: "x", Credential: "made-up"})
			return err
		}},
		"a share": {false, func(ctx context.Context, _ *fixture, pool *PoolService, adminID string) error {
			return pool.Share(ctx, "key:x", adminID)
		}},
		"a named pool": {true, func(ctx context.Context, f *fixture, _ *PoolService, _ string) error {
			_, err := f.named.Create(ctx, "team", "Team")
			return err
		}},
		"a new API key": {true, func(ctx context.Context, f *fixture, _ *PoolService, _ string) error {
			_, err := f.keys.Create(ctx, CreateAPIKeyInput{Name: "late", Scopes: []model.Scope{model.ScopeInference}})
			return err
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db := testdatabase.Postgres(t)
			f := newFixture(t, db)
			pool, accounts := f.pool(t, staleVault{})
			adminContext, admin := f.login(t, "ada", "ada@example.com", true)
			bobContext, bob := f.login(t, "bob", "bob@example.com", true)
			if _, err := accounts.Claim(ctx, "key:x", bob.UserID.String(), *f.clock); err != nil {
				t.Fatal(err)
			}
			db.Fence(func() int64 { return 1 })
			if _, err := db.PostgresPool().Exec(ctx, `UPDATE leadership SET epoch = 2, until = clock_timestamp() + interval '1 minute'`); err != nil {
				t.Fatal(err)
			}
			acting := bobContext
			if change.byAdmin {
				acting = adminContext
			}
			before := holdings(t, ctx, db, accounts)
			err := db.InTransaction(acting, func(ctx context.Context) error { return change.do(ctx, f, pool, admin.UserID.String()) })
			if !errors.Is(err, model.ErrBusy) {
				t.Errorf("the change: %v", err)
			}
			if after := holdings(t, ctx, db, accounts); !slices.Equal(before, after) {
				t.Errorf("held before %v, after %v", before, after)
			}
		})
	}
}

// holdings is who owns and shares the accounts, and how many keys and named pools there are.
func holdings(t *testing.T, ctx context.Context, db *database.Database, accounts *repository.AccountRepository) []string {
	t.Helper()
	owners, err := accounts.Owners(ctx)
	if err != nil {
		t.Fatal(err)
	}
	shares, err := accounts.Shares(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var held []string
	for _, owner := range owners {
		held = append(held, "owns "+owner.AccountKey+" "+owner.UserID)
	}
	for _, share := range shares {
		held = append(held, "shares "+share.AccountKey+" "+share.UserID)
	}
	for _, table := range []string{"api_keys", "pools"} {
		var count string
		if err := db.PostgresPool().QueryRow(ctx, "SELECT count(*)::text FROM "+table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		held = append(held, table+" "+count)
	}
	return held
}

// The engine's failure to reach its store is no fault of the order given.
func TestAnOrderThatCannotBeStoredNowIsBusy(t *testing.T) {
	t.Parallel()
	f := newFixture(t, testdatabase.SQLite(t))
	pool, _ := f.pool(t, staleVault{order: model.ErrBusy})
	admin, _ := f.login(t, "ada", "ada@example.com", true)
	if err := pool.SetOrder(admin, model.KindClaude, []string{"key:x"}); !errors.Is(err, model.ErrBusy) || errors.Is(err, model.ErrInvalid) {
		t.Errorf("SetOrder: %v", err)
	}
}

// The claim drops what the key had and names the new owner, or does neither: a process whose time ends
// between the two would leave the account with nobody.
func TestAClaimThatFailsKeepsTheOwnerThereWas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testdatabase.Postgres(t)
	f := newFixture(t, db)
	_, accounts := f.pool(t, staleVault{})
	_, bob := f.login(t, "bob", "bob@example.com", true)
	if _, err := accounts.Claim(ctx, "key:x", bob.UserID.String(), *f.clock); err != nil {
		t.Fatal(err)
	}
	err := db.Exclusive(ctx, func(ctx context.Context) error {
		return claimFresh(ctx, db, accounts, "key:x", uuid.NewString(), *f.clock) // no such user
	})
	if owner, lookup := accounts.Owner(ctx, "key:x"); err == nil || lookup != nil || owner.UserID != bob.UserID.String() {
		t.Errorf("claim: %v, the owner after it: %+v, %v", err, owner, lookup)
	}
}
