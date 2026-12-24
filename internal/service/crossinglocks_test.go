package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

// lockedVault admits under its own vault.lock, as the engine does.
type lockedVault struct {
	removingVault
	lock sync.Mutex
}

func (v *lockedVault) AddAPIKey(kind, name, key string, budget float64, admit Admit) (*model.Filing, error) {
	v.lock.Lock()
	defer v.lock.Unlock()
	return v.removingVault.AddAPIKey(kind, name, key, budget, admit)
}

// A removal waits for vault.lock with the rows of its account locked, and an add of that key may hold
// vault.lock while it waits for those rows. The add gives up as busy and lets vault.lock go.
func TestAnAddThatMeetsTheRowsOfARemovalIsBusy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testdatabase.Postgres(t)
	f := newFixture(t, db)
	vault := &lockedVault{}
	pool, accounts := f.pool(t, vault)
	ada, _ := f.login(t, "ada", "ada@example.com", true)
	_, bob := f.login(t, "bob", "bob@example.com", true)
	if _, err := accounts.Claim(ctx, "key:x", bob.UserID.String(), *f.clock); err != nil {
		t.Fatal(err)
	}
	removal, err := db.PostgresPool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = removal.Rollback(ctx) }()
	if _, err := removal.Exec(ctx, `DELETE FROM account_owners WHERE account_key = 'key:x'`); err != nil {
		t.Fatal(err)
	}
	add := func() error {
		return db.InTransaction(ada, func(ctx context.Context) error {
			_, err := pool.AddAccount(ctx, AddAccountInput{Kind: model.KindClaude, Method: MethodKey, Name: "x", Credential: "made-up"})
			return err
		})
	}
	began := time.Now()
	done := make(chan error, 1)
	go func() { done <- add() }()
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the add did not end within 10 s")
	}
	if waited := time.Since(began); !errors.Is(err, model.ErrBusy) || waited < 4*time.Second {
		t.Fatalf("the add, after %v: %v", waited, err)
	}
	if !vault.lock.TryLock() {
		t.Fatal("vault.lock is still held")
	}
	vault.lock.Unlock()
	if err := removal.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := add(); err != nil {
		t.Fatalf("the same add once the removal ended: %v", err)
	}
}
