package repository

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

func newNamedPools(t *testing.T, db *database.Database) *NamedPoolRepository {
	t.Helper()
	pools, err := NewNamedPoolRepository(&Options{Database: db})
	if err != nil {
		t.Fatal(err)
	}
	return pools
}

func newNamedPool(t *testing.T, pools *NamedPoolRepository, userID, name string) *model.NamedPool {
	t.Helper()
	pool := &model.NamedPool{ID: uuid.NewString(), Name: name, Title: "The " + name, CreatedBy: userID, CreatedAt: at}
	if err := pools.Create(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

func newKey(t *testing.T, r repositories, userID string, number int, pooled bool, scopes ...model.Scope) *model.APIKey {
	t.Helper()
	key := &model.APIKey{ID: fmt.Sprintf("%032d", number), UserID: userID, Name: "key", Scopes: scopes, SecretHash: "h", CreatedAt: at, Pooled: pooled}
	if err := r.keys.Create(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	return key
}

// newLease mints a lease token of the user in the pool whose lease lapsed before at.
func newLease(t *testing.T, db *database.Database, userID, poolID string) *model.LeaseToken {
	t.Helper()
	leases, err := NewLeaseRepository(&Options{Database: db})
	if err != nil {
		t.Fatal(err)
	}
	token := &model.LeaseToken{ID: strings.ReplaceAll(uuid.NewString(), "-", ""), UserID: userID, Label: "run", SecretHash: "h",
		CreatedAt: at.Add(-2 * time.Hour), LeaseUntil: at.Add(-time.Hour), PoolID: poolID}
	if err := leases.Create(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	return token
}

func names(pools []model.NamedPool) []string {
	var result []string
	for _, pool := range pools {
		result = append(result, pool.Name)
	}
	return result
}

func TestNamedPools(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx, r, pools := context.Background(), newRepositories(t, db), newNamedPools(t, db)
		ada := newUser(t, r, "ada", model.RoleAdmin)
		large, fast := newNamedPool(t, pools, ada.ID, "large"), newNamedPool(t, pools, ada.ID, "fast-2")

		again := *fast
		again.ID = uuid.NewString()
		if err := pools.Create(ctx, &again); !errors.Is(err, model.ErrConflict) {
			t.Fatalf("a taken name: %v", err)
		}
		for _, name := range []string{"", "Fast", "-a", "a-", "a_b", "a b", strings.Repeat("a", 64)} {
			bad := model.NamedPool{ID: uuid.NewString(), Name: name, Title: "t", CreatedBy: ada.ID, CreatedAt: at}
			if err := pools.Create(ctx, &bad); !errors.Is(err, model.ErrInvalid) {
				t.Errorf("name %q: %v", name, err)
			}
		}
		newNamedPool(t, pools, ada.ID, strings.Repeat("a", 63))
		for _, title := range []string{"", strings.Repeat("t", 101)} {
			if err := pools.SetTitle(ctx, fast.ID, title); !errors.Is(err, model.ErrInvalid) {
				t.Errorf("title of %d characters: %v", len(title), err)
			}
		}
		if err := pools.SetTitle(ctx, fast.ID, "Quick"); err != nil {
			t.Fatal(err)
		}
		got, err := pools.GetByName(ctx, "fast-2")
		if err != nil || got.ID != fast.ID || got.Title != "Quick" || got.CreatedBy != ada.ID || !got.CreatedAt.Equal(at) {
			t.Fatalf("GetByName = %+v, %v", got, err)
		}
		if got, err := pools.Get(ctx, large.ID); err != nil || got.Name != "large" {
			t.Fatalf("Get = %+v, %v", got, err)
		}
		list, err := pools.List(ctx)
		if err != nil || !slices.Equal(names(list), []string{strings.Repeat("a", 63), "fast-2", "large"}) {
			t.Fatalf("List = %v, %v", names(list), err)
		}
		missing := uuid.NewString()
		if _, err := pools.GetByName(ctx, "none"); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("no such pool: %v", err)
		}
		if err := pools.SetTitle(ctx, missing, "t"); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("title of no pool: %v", err)
		}
		if err := pools.Delete(ctx, missing); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("delete of no pool: %v", err)
		}
	})
}

func TestNamedPoolMembersAndKeys(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx, r, pools := context.Background(), newRepositories(t, db), newNamedPools(t, db)
		ada := newUser(t, r, "ada", model.RoleAdmin)
		large, fast := newNamedPool(t, pools, ada.ID, "large"), newNamedPool(t, pools, ada.ID, "fast")
		key := newKey(t, r, ada.ID, 1, true, model.ScopeLease)
		plain := newKey(t, r, ada.ID, 2, false, model.ScopeLease)
		one, two := uuid.NewString(), uuid.NewString()

		member := func(pool *model.NamedPool, account string) *model.PoolMember {
			return &model.PoolMember{PoolID: pool.ID, AccountID: account, CreatedBy: ada.ID, CreatedAt: at}
		}
		for _, m := range []*model.PoolMember{member(fast, one), member(fast, two), member(large, one)} {
			if added, err := pools.AddAccount(ctx, m); err != nil || !added {
				t.Fatalf("add: %v, %v", added, err)
			}
		}
		if added, err := pools.AddAccount(ctx, member(fast, one)); err != nil || added {
			t.Fatalf("a second add: %v, %v", added, err)
		}
		if _, err := pools.AddAccount(ctx, &model.PoolMember{PoolID: uuid.NewString(), AccountID: one, CreatedBy: ada.ID, CreatedAt: at}); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("an account into no pool: %v", err)
		}
		if members, err := pools.Members(ctx); err != nil || len(members) != 3 {
			t.Fatalf("Members = %+v, %v", members, err)
		}
		if err := pools.ForgetAccount(ctx, one); err != nil {
			t.Fatal(err)
		}
		if members, err := pools.Members(ctx); err != nil || len(members) != 1 || members[0].AccountID != two {
			t.Fatalf("Members after forgetting one = %+v, %v", members, err)
		}
		if removed, err := pools.RemoveAccount(ctx, fast.ID, two); err != nil || !removed {
			t.Fatalf("remove: %v, %v", removed, err)
		}
		if removed, err := pools.RemoveAccount(ctx, fast.ID, two); err != nil || removed {
			t.Fatalf("a second remove: %v, %v", removed, err)
		}

		authorization := func(pool *model.NamedPool) *model.PoolKey {
			return &model.PoolKey{PoolID: pool.ID, APIKeyID: key.ID, CreatedBy: ada.ID, CreatedAt: at}
		}
		for _, pool := range []*model.NamedPool{large, fast} {
			if added, err := pools.AddKey(ctx, authorization(pool)); err != nil || !added {
				t.Fatalf("add key: %v, %v", added, err)
			}
		}
		if added, err := pools.AddKey(ctx, authorization(fast)); err != nil || added {
			t.Fatalf("a second add: %v, %v", added, err)
		}
		if of, err := pools.OfKey(ctx, key.ID); err != nil || !slices.Equal(names(of), []string{"fast", "large"}) {
			t.Fatalf("OfKey = %v, %v", names(of), err)
		}
		if of, err := pools.OfKey(ctx, plain.ID); err != nil || len(of) != 0 {
			t.Fatalf("OfKey of a key without pools = %v, %v", names(of), err)
		}
		if keys, err := pools.Keys(ctx); err != nil || len(keys) != 2 || keys[0].APIKeyID != key.ID {
			t.Fatalf("Keys = %+v, %v", keys, err)
		}
		if removed, err := pools.RemoveKey(ctx, large.ID, key.ID); err != nil || !removed {
			t.Fatalf("remove key: %v, %v", removed, err)
		}
		if removed, err := pools.RemoveKey(ctx, large.ID, key.ID); err != nil || removed {
			t.Fatalf("a second remove: %v, %v", removed, err)
		}

		// a pool's accounts are answered only to who is authorized on it, in the same read
		if accounts, err := pools.AccountsForKey(ctx, fast.ID, key.ID, at); err != nil || accounts == nil || len(accounts) != 0 {
			t.Fatalf("an empty pool is an empty map: %v, %v", accounts, err)
		}
		for what, get := range map[string]func() (map[string]bool, error){
			"a withdrawn key":   func() (map[string]bool, error) { return pools.AccountsForKey(ctx, large.ID, key.ID, at) },
			"a key without it":  func() (map[string]bool, error) { return pools.AccountsForKey(ctx, fast.ID, plain.ID, at) },
			"a lease of nobody": func() (map[string]bool, error) { return pools.AccountsForLease(ctx, fast.ID, uuid.NewString()) },
		} {
			if accounts, err := get(); !errors.Is(err, model.ErrNotFound) {
				t.Fatalf("%s: %v, %v", what, accounts, err)
			}
		}

		// a deleted pool takes its members and authorizations, and leaves the key pooled
		if _, err := pools.AddAccount(ctx, member(fast, one)); err != nil {
			t.Fatal(err)
		}
		if accounts, err := pools.AccountsForKey(ctx, fast.ID, key.ID, at); err != nil || len(accounts) != 1 || !accounts[one] {
			t.Fatalf("AccountsForKey = %v, %v", accounts, err)
		}
		other := newKey(t, r, ada.ID, 4, true, model.ScopeInference)
		if _, err := pools.AddKey(ctx, &model.PoolKey{PoolID: fast.ID, APIKeyID: other.ID, CreatedBy: ada.ID, CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
		if err := r.keys.Revoke(ctx, ada.ID, other.ID, at); err != nil {
			t.Fatal(err)
		}
		if accounts, err := pools.AccountsForKey(ctx, fast.ID, other.ID, at); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("a revoked key: %v, %v", accounts, err)
		}
		if err := pools.Delete(ctx, fast.ID); err != nil {
			t.Fatal(err)
		}
		members, err1 := pools.Members(ctx)
		keys, err2 := pools.Keys(ctx)
		got, err3 := r.keys.Get(ctx, key.ID)
		if err := errors.Join(err1, err2, err3); err != nil || len(members) != 0 || len(keys) != 0 || !got.Pooled {
			t.Fatalf("after the delete: members %v, keys %v, key %+v, %v", members, keys, got, err)
		}
		if got, err := r.keys.Get(ctx, plain.ID); err != nil || got.Pooled {
			t.Fatalf("a key made without pools: %+v, %v", got, err)
		}
		revoked := newKey(t, r, ada.ID, 3, true, model.ScopeLease)
		if err := r.keys.Revoke(ctx, ada.ID, revoked.ID, at); err != nil {
			t.Fatal(err)
		}
		if pooled, err := r.keys.ListPooled(ctx); err != nil || len(pooled) != 1 || pooled[0].ID != key.ID {
			t.Fatalf("ListPooled = %+v, %v", pooled, err)
		}
	})
}

// A lease may use its pool while any key of its user that is not revoked and may lease is on it.
func TestPoolOpenToUser(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx, r, pools := context.Background(), newRepositories(t, db), newNamedPools(t, db)
		ada, bob := newUser(t, r, "ada", model.RoleAdmin), newUser(t, r, "bob", model.RoleAdmin)
		fast := newNamedPool(t, pools, ada.ID, "fast")
		on := func(key *model.APIKey) {
			t.Helper()
			if _, err := pools.AddKey(ctx, &model.PoolKey{PoolID: fast.ID, APIKeyID: key.ID, CreatedBy: ada.ID, CreatedAt: at}); err != nil {
				t.Fatal(err)
			}
		}
		lease := newLease(t, db, ada.ID, fast.ID)
		open := func(want bool, when string) {
			t.Helper()
			if got, err := pools.OpenToUser(ctx, fast.ID, ada.ID); err != nil || got != want {
				t.Fatalf("%s: open %v, %v; want %v", when, got, err, want)
			}
			// The read of the pool's accounts for a lease is authorized the same way.
			accounts, err := pools.AccountsForLease(ctx, fast.ID, lease.ID)
			if want != (err == nil && accounts != nil) || !want && !errors.Is(err, model.ErrNotFound) {
				t.Fatalf("%s: accounts %v, %v; want open %v", when, accounts, err, want)
			}
		}
		on(newKey(t, r, bob.ID, 1, true, model.ScopeLease))
		on(newKey(t, r, ada.ID, 2, true, model.ScopeInference))
		open(false, "with a key of another user and one that may not lease")
		expired := &model.APIKey{ID: fmt.Sprintf("%032d", 3), UserID: ada.ID, Name: "old", SecretHash: "h", CreatedAt: at, Pooled: true,
			Scopes: []model.Scope{model.ScopeInference, model.ScopeLease}, ExpiresAt: new(at.Add(time.Minute))}
		if err := r.keys.Create(ctx, expired); err != nil {
			t.Fatal(err)
		}
		on(expired)
		open(true, "with an expired key")
		if err := r.keys.Revoke(ctx, ada.ID, expired.ID, at); err != nil {
			t.Fatal(err)
		}
		open(false, "after the key is revoked")
	})
}

func TestLeaseTokenKeepsItsPool(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx, r := context.Background(), newRepositories(t, db)
		ada := newUser(t, r, "ada", model.RoleUser)
		leases, err := NewLeaseRepository(&Options{Database: db})
		if err != nil {
			t.Fatal(err)
		}
		// a pool that is not there: the token keeps the id, so that it is refused and never pool-less
		for id, pool := range map[string]string{"00000000000000000000000000000001": uuid.NewString(), "00000000000000000000000000000002": ""} {
			token := &model.LeaseToken{ID: id, UserID: ada.ID, Label: "l", SecretHash: "h", CreatedAt: at, LeaseUntil: at.Add(time.Hour), PoolID: pool}
			if err := leases.Create(ctx, token); err != nil {
				t.Fatal(err)
			}
			if got, err := leases.Get(ctx, id); err != nil || got.PoolID != pool {
				t.Fatalf("Get = %+v, %v; want pool %q", got, err, pool)
			}
		}
	})
}

// The read of a pool's accounts asks the credential itself: whatever ends between its check and this
// read opens nothing that is put into the pool meanwhile.
func TestPoolAccountsAskTheCredential(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx, r, pools := context.Background(), newRepositories(t, db), newNamedPools(t, db)
		ada := newUser(t, r, "ada", model.RoleAdmin)
		fast, large := newNamedPool(t, pools, ada.ID, "fast"), newNamedPool(t, pools, ada.ID, "large")
		account := uuid.NewString()
		if _, err := pools.AddAccount(ctx, &model.PoolMember{PoolID: fast.ID, AccountID: account, CreatedBy: ada.ID, CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
		expires := at.Add(time.Hour)
		key := &model.APIKey{ID: fmt.Sprintf("%032d", 1), UserID: ada.ID, Name: "key", Scopes: []model.Scope{model.ScopeLease},
			SecretHash: "h", CreatedAt: at, ExpiresAt: &expires, Pooled: true}
		if err := r.keys.Create(ctx, key); err != nil {
			t.Fatal(err)
		}
		if _, err := pools.AddKey(ctx, &model.PoolKey{PoolID: fast.ID, APIKeyID: key.ID, CreatedBy: ada.ID, CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
		lease := newLease(t, db, ada.ID, fast.ID) // lapsed, not revoked
		read := func(when string, want bool, get func() (map[string]bool, error)) {
			t.Helper()
			accounts, err := get()
			if want && (err != nil || !accounts[account]) || !want && !errors.Is(err, model.ErrNotFound) {
				t.Errorf("%s: %v, %v; want the accounts %v", when, accounts, err, want)
			}
		}
		ofKey := func(now time.Time) func() (map[string]bool, error) {
			return func() (map[string]bool, error) { return pools.AccountsForKey(ctx, fast.ID, key.ID, now) }
		}
		ofLease := func(pool *model.NamedPool) func() (map[string]bool, error) {
			return func() (map[string]bool, error) { return pools.AccountsForLease(ctx, pool.ID, lease.ID) }
		}
		read("a key before its expiry", true, ofKey(expires.Add(-time.Second)))
		read("a key at its expiry", false, ofKey(expires))
		read("a key after its expiry", false, ofKey(expires.Add(time.Second)))
		// The lease lapsed, and the key that opens the pool to it is long expired: both still read.
		read("a lapsed lease with an expired sponsor", true, ofLease(fast))
		read("a lease asked for another pool", false, ofLease(large))

		if err := r.users.SetActive(ctx, ada.ID, false, at); err != nil {
			t.Fatal(err)
		}
		read("a key of a deactivated user", false, ofKey(at))
		read("a lease of a deactivated user", false, ofLease(fast))
		if err := r.users.SetActive(ctx, ada.ID, true, at); err != nil {
			t.Fatal(err)
		}
		leases, err := NewLeaseRepository(&Options{Database: db})
		if err != nil {
			t.Fatal(err)
		}
		if err := leases.Revoke(ctx, ada.ID, lease.ID, at); err != nil {
			t.Fatal(err)
		}
		read("a revoked lease whose sponsor is on the pool", false, ofLease(fast))
		read("the key beside it", true, ofKey(at))
	})
}
