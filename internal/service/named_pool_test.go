package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/govengers/auth"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

// The loader of GET /pools reads the key anew: a socket's identity may be older than the key, and the
// pool rows of a revoked or expired key stay.
func TestOpenRefusesARevokedOrExpiredKey(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		f := newFixture(t, db)
		ada, identity := f.login(t, "ada-sub", "ada@example.com", true)
		fast, err := f.named.Create(ada, "fast", "Fast")
		if err != nil {
			t.Fatal(err)
		}
		expires := f.clock.Add(time.Hour)
		for what, end := range map[string]struct {
			expires *time.Time
			now     func(id string)
		}{
			"revoked": {nil, func(id string) {
				if err := f.keys.Revoke(ada, id); err != nil {
					t.Fatal(err)
				}
			}},
			"expired": {&expires, func(string) { *f.clock = expires.Add(time.Second) }},
		} {
			key, err := f.keys.Create(ada, CreateAPIKeyInput{Name: what, Scopes: []model.Scope{model.ScopeInference}, ExpiresAt: end.expires, Pools: []string{fast.Pool.ID}})
			if err != nil {
				t.Fatal(err)
			}
			acting, err := f.keys.Resolve(context.Background(), key.Text)
			if err != nil {
				t.Fatal(err)
			}
			held := auth.WithIdentity(context.Background(), acting)
			if open, err := f.named.Open(held); err != nil || len(open.Pools) != 1 {
				t.Fatalf("%s, before: %+v, %v", what, open, err)
			}
			end.now(key.Key.ID)
			if open, err := f.named.Open(held); !errors.Is(err, auth.ErrUnauthenticated) {
				t.Errorf("a %s key of %s: %+v, %v", what, identity.UserID, open, err)
			}
			if of, err := f.named.pools.OfKey(ada, key.Key.ID); err != nil || len(of) != 1 {
				t.Fatalf("the pool rows of the %s key: %v, %v", what, of, err)
			}
		}
	})
}

// An identity can be older than a demotion or a deactivation: the settings and every change ask the
// user's row.
func TestPoolManagementReadsTheUsersRoleNow(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		f := newFixture(t, db)
		ada, identity := f.login(t, "ada-sub", "ada@example.com", true)
		pool, err := f.named.Create(ada, "fast", "Fast")
		if err != nil {
			t.Fatal(err)
		}
		id := pool.Pool.ID
		refused := func(when string) {
			t.Helper()
			for what, change := range map[string]func() error{
				"settings": func() error { _, err := f.named.Settings(ada); return err },
				"create":   func() error { _, err := f.named.Create(ada, "large", "Large"); return err },
				"rename":   func() error { _, err := f.named.Rename(ada, id, "Other"); return err },
				"delete":   func() error { return f.named.Delete(ada, id) },
				"account":  func() error { return f.named.AddAccount(ada, id, "x") },
				"without":  func() error { return f.named.RemoveAccount(ada, id, "x") },
				"key":      func() error { return f.named.AddKey(ada, id, "x") },
				"no key":   func() error { return f.named.RemoveKey(ada, id, "x") },
			} {
				if err := change(); !errors.Is(err, model.ErrForbidden) {
					t.Errorf("%s, %s: %v", when, what, err)
				}
			}
		}
		user := identity.UserID.String()
		if err := f.userRepo.SetRole(context.Background(), user, model.RoleUser, *f.clock); err != nil {
			t.Fatal(err)
		}
		refused("demoted")
		if err := errors.Join(f.userRepo.SetRole(context.Background(), user, model.RoleAdmin, *f.clock),
			f.userRepo.SetActive(context.Background(), user, false, *f.clock)); err != nil {
			t.Fatal(err)
		}
		refused("deactivated")
	})
}
