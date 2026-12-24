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

// removingVault holds one API key, key:x. refuse is what Remove answers instead of removing it.
type removingVault struct {
	Pool
	held    bool
	filing  string
	refuse  error
	removed int
}

func (v *removingVault) Accounts() []model.PoolAccount {
	if !v.held {
		return nil
	}
	return []model.PoolAccount{{Key: "key:x"}}
}

func (v *removingVault) Runs() []model.PoolRun { return nil }
func (v *removingVault) Order(string) []string { return nil }

func (v *removingVault) Filings() ([]model.PoolFiling, error) {
	if !v.held {
		return nil, nil
	}
	return []model.PoolFiling{{ID: v.filing, Key: "key:x"}}, nil
}

func (v *removingVault) AddAPIKey(_, _, _ string, _ float64, admit Admit) (*model.Filing, error) {
	if err := admit("key:x", v.held); err != nil {
		return nil, err
	}
	v.held, v.filing = true, uuid.NewString()
	return &model.Filing{Key: "key:x"}, nil
}

func (v *removingVault) Remove(string) error {
	v.removed++
	if v.refuse != nil {
		return v.refuse
	}
	v.held = false
	return nil
}

// ownedAccount is an account bob owns, shares with ada and has in a named pool.
func ownedAccount(t *testing.T, db *database.Database) (f *fixture, pool *PoolService, vault *removingVault, accounts *repository.AccountRepository, bob context.Context, holds func() []string) {
	t.Helper()
	ctx := context.Background()
	f = newFixture(t, db)
	vault = &removingVault{held: true, filing: uuid.NewString()}
	pool, accounts = f.pool(t, vault)
	adaContext, ada := f.login(t, "ada", "ada@example.com", true)
	bobContext, bobActor := f.login(t, "bob", "bob@example.com", true)
	if _, err := accounts.Claim(ctx, "key:x", bobActor.UserID.String(), *f.clock); err != nil {
		t.Fatal(err)
	}
	if err := pool.Share(bobContext, "key:x", ada.UserID.String()); err != nil {
		t.Fatal(err)
	}
	named, err := f.named.Create(adaContext, "team", "Team")
	if err != nil {
		t.Fatal(err)
	}
	members, _ := repository.NewNamedPoolRepository(&repository.Options{Database: db})
	if _, err := members.AddAccount(ctx, &model.PoolMember{PoolID: named.Pool.ID, AccountID: vault.filing, CreatedBy: ada.UserID.String(), CreatedAt: *f.clock}); err != nil {
		t.Fatal(err)
	}
	holds = func() []string {
		var held []string
		owners, err := accounts.Owners(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, owner := range owners {
			held = append(held, "owns "+owner.AccountKey+" "+owner.UserID)
		}
		shares, err := accounts.Shares(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, share := range shares {
			held = append(held, "shares "+share.AccountKey+" "+share.UserID)
		}
		all, err := members.Members(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, member := range all {
			held = append(held, "in a pool "+member.AccountID)
		}
		return held
	}
	return f, pool, vault, accounts, bobContext, holds
}

// The store refuses the removal: the person is told, and nobody has lost the account.
func TestARemovalTheStoreRefusesChangesNothing(t *testing.T) {
	t.Parallel()
	for name, inMutation := range map[string]bool{"in the engine's transaction": true, "without one": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, pool, vault, _, bob, holds := ownedAccount(t, testdatabase.Postgres(t))
			vault.refuse = model.ErrBusy
			before := holds()
			var err error
			if inMutation {
				err = f.db.InTransaction(bob, func(ctx context.Context) error { return pool.RemoveAccount(ctx, "key:x") })
			} else {
				err = pool.RemoveAccount(bob, "key:x")
			}
			if !errors.Is(err, model.ErrBusy) || vault.removed != 1 {
				t.Errorf("the removal: %v, asked %d times", err, vault.removed)
			}
			if after := holds(); !slices.Equal(before, after) {
				t.Errorf("held before %v, after %v", before, after)
			}
		})
	}
}

// The commit fails after the credential is gone: that is what was asked for. The account is gone for
// everybody, the rows left are dropped when it is added anew, by whom ever.
func TestARemovalWhoseCommitFailsStillRemovesTheCredential(t *testing.T) {
	t.Parallel()
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx := context.Background()
		f, pool, vault, accounts, bob, holds := ownedAccount(t, db)
		before := holds()
		err := failingCommit(t, db, bob, func(ctx context.Context) error { return pool.RemoveAccount(ctx, "key:x") })
		if err == nil || vault.held {
			t.Fatalf("the removal: %v, the credential still held: %v", err, vault.held)
		}
		if left := holds(); !slices.Equal(before, left) {
			t.Fatalf("the rows of a commit that failed: %v", left)
		}
		if overview, err := pool.Overview(bob); err != nil || len(overview.Accounts) != 0 {
			t.Errorf("the overview: %+v, %v", overview, err)
		}
		if err := pool.RemoveAccount(bob, "key:x"); !errors.Is(err, model.ErrNotFound) {
			t.Errorf("removing it again: %v", err)
		}
		carolContext, carol := f.login(t, "carol", "carol@example.com", true)
		if err := db.InTransaction(carolContext, func(ctx context.Context) error {
			_, err := pool.AddAccount(ctx, AddAccountInput{Kind: model.KindClaude, Method: MethodKey, Name: "x", Credential: "made-up"})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		// the new filing is in no pool: the row left of the old one names a filing that is no more
		if owner, err := accounts.Owner(ctx, "key:x"); err != nil || owner.UserID != carol.UserID.String() {
			t.Errorf("the owner: %+v, %v", owner, err)
		}
		if shares, err := accounts.Shares(ctx); err != nil || len(shares) != 0 {
			t.Errorf("the shares: %v, %v", shares, err)
		}
		if overview, err := pool.Overview(carolContext); err != nil || len(overview.Accounts) != 1 || len(overview.Accounts[0].Pools) != 0 {
			t.Errorf("the overview of the new one: %+v, %v", overview, err)
		}
	})
}

// failingCommit runs operation in a transaction whose commit the database refuses: SQLite over a
// foreign key it checks at the commit, PostgreSQL over the fence of a process whose time is over.
func failingCommit(t *testing.T, db *database.Database, ctx context.Context, operation func(context.Context) error) error {
	t.Helper()
	if db.PostgresPool() == nil {
		return db.InTransaction(ctx, func(ctx context.Context) error {
			if err := operation(ctx); err != nil {
				return err
			}
			for _, statement := range []string{
				`PRAGMA defer_foreign_keys = ON`,
				`INSERT INTO account_shares (account_key, user_id, created_by, created_at) VALUES ('key:y', 'nobody', 'nobody', 0)`,
			} {
				if _, err := db.Executor(ctx).ExecContext(ctx, statement); err != nil {
					t.Fatal(err)
				}
			}
			return nil
		})
	}
	epoch := int64(1)
	db.Fence(func() int64 { return epoch })
	defer func() { epoch = 0 }()
	if _, err := db.PostgresPool().Exec(context.Background(), `UPDATE leadership SET epoch = 2, until = clock_timestamp() + interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	return db.InTransaction(ctx, operation)
}
