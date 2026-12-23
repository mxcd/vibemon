package service

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

// The identity of a request is read before its body: a demotion can lie between the two.
func TestAPooledKeyReadsTheUsersRoleNow(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		f := newFixture(t, db)
		ada, identity := f.login(t, "ada-sub", "ada@example.com", true)
		fast, err := f.named.Create(ada, "fast", "Fast")
		if err != nil {
			t.Fatal(err)
		}
		pooled := CreateAPIKeyInput{Name: "runner", Scopes: []model.Scope{model.ScopeInference}, Pools: []string{fast.Pool.ID}}
		refused := func(when string) {
			t.Helper()
			if _, err := f.keys.Create(ada, pooled); !errors.Is(err, model.ErrForbidden) {
				t.Errorf("%s: %v", when, err)
			}
		}
		user := identity.UserID.String()
		if err := f.userRepo.SetRole(context.Background(), user, model.RoleUser, *f.clock); err != nil {
			t.Fatal(err)
		}
		refused("demoted")
		if held, err := f.keys.List(ada); err != nil || len(held) != 0 {
			t.Fatalf("a refused key is filed: %v %v", held, err)
		}
		if _, err := f.keys.Create(ada, CreateAPIKeyInput{Name: "own", Scopes: []model.Scope{model.ScopeInference}}); err != nil {
			t.Fatalf("a demoted user still makes a key without pools: %v", err)
		}
		if err := errors.Join(f.userRepo.SetRole(context.Background(), user, model.RoleAdmin, *f.clock),
			f.userRepo.SetActive(context.Background(), user, false, *f.clock)); err != nil {
			t.Fatal(err)
		}
		refused("deactivated")
	})
}

// A chosen pool is chosen by id: one deleted and made again under its name is another pool.
func TestAKeyIsNotMadeForAPoolThatTookAnothersName(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		f := newFixture(t, db)
		ada, _ := f.login(t, "ada-sub", "ada@example.com", true)
		first, err := f.named.Create(ada, "fast", "Fast")
		if err != nil {
			t.Fatal(err)
		}
		if err := f.named.Delete(ada, first.Pool.ID); err != nil {
			t.Fatal(err)
		}
		second, err := f.named.Create(ada, "fast", "Fast")
		if err != nil {
			t.Fatal(err)
		}
		input := func(id string) CreateAPIKeyInput {
			return CreateAPIKeyInput{Name: "runner", Scopes: []model.Scope{model.ScopeInference}, Pools: []string{id}}
		}
		if _, err := f.keys.Create(ada, input(first.Pool.ID)); !errors.Is(err, model.ErrInvalid) {
			t.Errorf("the pool that is gone: %v", err)
		}
		if held, err := f.keys.List(ada); err != nil || len(held) != 0 {
			t.Fatalf("a refused key is filed: %v %v", held, err)
		}
		made, err := f.keys.Create(ada, input(second.Pool.ID))
		if err != nil || !slices.Equal(made.Key.Pools, []string{"fast"}) {
			t.Fatalf("the pool that is there, answered by name: %+v %v", made, err)
		}
	})
}
