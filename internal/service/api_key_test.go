package service

import (
	"context"
	"errors"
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
		if _, err := f.named.Create(ada, "fast", "Fast"); err != nil {
			t.Fatal(err)
		}
		pooled := CreateAPIKeyInput{Name: "runner", Scopes: []model.Scope{model.ScopeInference}, Pools: []string{"fast"}}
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
