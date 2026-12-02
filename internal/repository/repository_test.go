package repository

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/govengers/livewire"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

func TestMain(m *testing.M) { os.Exit(testdatabase.Main(m).Run()) }

type repositories struct {
	users    *UserRepository
	keys     *APIKeyRepository
	accounts *AccountRepository
	audit    *AuditRepository
}

func newRepositories(t *testing.T, db *database.Database) repositories {
	t.Helper()
	options := &Options{Database: db}
	users, err1 := NewUserRepository(options)
	keys, err2 := NewAPIKeyRepository(options)
	accounts, err3 := NewAccountRepository(options)
	audit, err4 := NewAuditRepository(options)
	if err := errors.Join(err1, err2, err3, err4); err != nil {
		t.Fatal(err)
	}
	return repositories{users, keys, accounts, audit}
}

var at = time.Date(2026, 12, 2, 12, 30, 15, 123456000, time.UTC)

func newUser(t *testing.T, r repositories, subject string, role model.Role) *model.User {
	t.Helper()
	return newUserIn(context.Background(), t, r, subject, role)
}

// newUserIn creates the user on ctx: inside a transaction, on the transaction's context, or SQLite's
// one connection waits for itself.
func newUserIn(ctx context.Context, t *testing.T, r repositories, subject string, role model.Role) *model.User {
	t.Helper()
	user := &model.User{ID: uuid.NewString(), Issuer: "https://idp.example.com", Subject: subject, Email: subject + "@example.com",
		Name: subject, Role: role, Active: true, CreatedAt: at, UpdatedAt: at}
	if err := r.users.Create(ctx, user); err != nil {
		t.Fatal(err)
	}
	return user
}

func TestUsers(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx, r := context.Background(), newRepositories(t, db)
		ada := newUser(t, r, "ada", model.RoleAdmin)
		bob := newUser(t, r, "bob", model.RoleUser)

		got, err := r.users.GetBySubject(ctx, ada.Issuer, "ada")
		if err != nil || got.ID != ada.ID || got.Role != model.RoleAdmin || !got.Active || !got.CreatedAt.Equal(at) || got.LastLoginAt != nil {
			t.Fatalf("GetBySubject = %+v, %v", got, err)
		}
		if _, err := r.users.GetBySubject(ctx, ada.Issuer, "nobody"); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("unknown subject: %v", err)
		}
		duplicate := *bob
		duplicate.ID = uuid.NewString()
		if err := r.users.Create(ctx, &duplicate); !errors.Is(err, model.ErrConflict) {
			t.Fatalf("a second user of one subject: %v", err)
		}
		invalid := &model.User{ID: uuid.NewString(), Issuer: "x", Subject: "y", Role: "root", CreatedAt: at, UpdatedAt: at}
		if err := r.users.Create(ctx, invalid); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("a user with an unknown role: %v", err)
		}

		login := at.Add(time.Hour)
		bob.Email, bob.Name, bob.LastLoginAt, bob.UpdatedAt = "robert@example.com", "Robert", &login, login
		if err := r.users.RecordLogin(ctx, bob); err != nil {
			t.Fatal(err)
		}
		if got, _ := r.users.Get(ctx, bob.ID); got.Email != "robert@example.com" || got.LastLoginAt == nil || !got.LastLoginAt.Equal(login) {
			t.Fatalf("after the login: %+v", got)
		}
		if err := r.users.SetRole(ctx, bob.ID, model.RoleAdmin, login); err != nil {
			t.Fatal(err)
		}
		if count, err := r.users.CountActiveAdmins(ctx); err != nil || count != 2 {
			t.Fatalf("admins = %d, %v", count, err)
		}
		if err := r.users.SetActive(ctx, ada.ID, false, login); err != nil {
			t.Fatal(err)
		}
		if count, _ := r.users.CountActiveAdmins(ctx); count != 1 {
			t.Fatalf("admins after deactivating one = %d", count)
		}
		if err := r.users.SetRole(ctx, uuid.NewString(), model.RoleUser, login); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("role of nobody: %v", err)
		}
		users, err := r.users.List(ctx)
		if err != nil || len(users) != 2 || users[0].Subject != "ada" {
			t.Fatalf("List = %+v, %v", users, err)
		}
	})
}

func TestAPIKeys(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx, r := context.Background(), newRepositories(t, db)
		ada := newUser(t, r, "ada", model.RoleUser)
		expires := at.Add(24 * time.Hour)
		key := &model.APIKey{ID: "0123456789abcdef0123456789abcdef", UserID: ada.ID, Name: "laptop",
			Scopes: []model.Scope{model.ScopeRead, model.ScopeInference}, SecretHash: "$argon2id$...", CreatedAt: at, ExpiresAt: &expires}
		if err := r.keys.Create(ctx, key); err != nil {
			t.Fatal(err)
		}
		got, err := r.keys.Get(ctx, key.ID)
		if err != nil || got.UserID != ada.ID || !slices.Equal(got.Scopes, key.Scopes) || got.SecretHash != key.SecretHash ||
			got.ExpiresAt == nil || !got.ExpiresAt.Equal(expires) || got.RevokedAt != nil {
			t.Fatalf("Get = %+v, %v", got, err)
		}
		if err := r.keys.Touch(ctx, key.ID, at.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := r.keys.Revoke(ctx, "someone-else", key.ID, at); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("revoke by another user: %v", err)
		}
		if err := r.keys.Revoke(ctx, ada.ID, key.ID, at.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := r.keys.Revoke(ctx, ada.ID, key.ID, at.Add(3*time.Minute)); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("a second revoke: %v", err)
		}
		keys, err := r.keys.ListOfUser(ctx, ada.ID)
		if err != nil || len(keys) != 1 || keys[0].RevokedAt == nil || !keys[0].RevokedAt.Equal(at.Add(2*time.Minute)) ||
			keys[0].LastUsedAt == nil || !keys[0].LastUsedAt.Equal(at.Add(time.Minute)) {
			t.Fatalf("ListOfUser = %+v, %v", keys, err)
		}
		orphan := *key
		orphan.ID, orphan.UserID = "fedcba9876543210fedcba9876543210", uuid.NewString()
		if err := r.keys.Create(ctx, &orphan); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("a key of no user: %v", err)
		}
	})
}

func TestAccountsOwnersAndShares(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx, r := context.Background(), newRepositories(t, db)
		ada, bob := newUser(t, r, "ada", model.RoleUser), newUser(t, r, "bob", model.RoleUser)
		if claimed, err := r.accounts.Claim(ctx, "acc-1", ada.ID, at); err != nil || !claimed {
			t.Fatalf("first claim: %v, %v", claimed, err)
		}
		if claimed, err := r.accounts.Claim(ctx, "acc-1", bob.ID, at); err != nil || claimed {
			t.Fatalf("a second claim must not take the account: %v, %v", claimed, err)
		}
		if owner, err := r.accounts.Owner(ctx, "acc-1"); err != nil || owner.UserID != ada.ID {
			t.Fatalf("Owner = %+v, %v", owner, err)
		}
		if _, err := r.accounts.Owner(ctx, "acc-of-the-admins"); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("an unowned account: %v", err)
		}
		share := &model.AccountShare{AccountKey: "acc-1", UserID: bob.ID, CreatedBy: ada.ID, CreatedAt: at}
		if shared, err := r.accounts.Share(ctx, share); err != nil || !shared {
			t.Fatalf("share: %v, %v", shared, err)
		}
		if shared, err := r.accounts.Share(ctx, share); err != nil || shared {
			t.Fatalf("a second share: %v, %v", shared, err)
		}
		if shares, err := r.accounts.Shares(ctx); err != nil || len(shares) != 1 || shares[0].UserID != bob.ID {
			t.Fatalf("Shares = %+v, %v", shares, err)
		}
		if err := r.accounts.Forget(ctx, "acc-1"); err != nil {
			t.Fatal(err)
		}
		owners, _ := r.accounts.Owners(ctx)
		shares, _ := r.accounts.Shares(ctx)
		if len(owners) != 0 || len(shares) != 0 {
			t.Fatalf("after Forget: owners %v, shares %v", owners, shares)
		}
		if err := r.accounts.Unshare(ctx, "acc-1", bob.ID); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("unshare of nothing: %v", err)
		}
	})
}

func TestAuditLog(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx, r := context.Background(), newRepositories(t, db)
		ada := newUser(t, r, "ada", model.RoleUser)
		for i, userID := range []string{ada.ID, "", ada.ID} {
			entry := &model.AuditEntry{ID: uuid.NewString(), At: at.Add(time.Duration(i) * time.Minute), UserID: userID,
				Actor: "sso:ada", RealActor: "sso:ada", Action: "createKey", Parameters: "{}", Status: 201, RequestID: "r", Duration: 1500 * time.Millisecond}
			if err := r.audit.Write(ctx, entry); err != nil {
				t.Fatal(err)
			}
		}
		all, err := r.audit.List(ctx, "")
		if err != nil || len(all) != 3 || !all[0].At.After(all[1].At) || all[0].Duration != 1500*time.Millisecond {
			t.Fatalf("List = %+v, %v", all, err)
		}
		mine, err := r.audit.List(ctx, ada.ID)
		if err != nil || len(mine) != 2 {
			t.Fatalf("List of ada = %+v, %v", mine, err)
		}
	})
}

// A write inside a transaction reaches the feed when it commits, and never when it rolls back.
func TestChangesPublishOnCommitOnly(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx, r := context.Background(), newRepositories(t, db)
		changes := make(chan string, 16)
		feedContext, stop := context.WithCancel(ctx)
		defer stop()
		ready := make(chan struct{})
		go func() {
			_ = db.Feed().Run(feedContext, func(change livewire.Change) { changes <- change.Table }, func() { close(ready) })
		}()
		<-ready

		failed := errors.New("rolled back")
		err := db.InTransaction(ctx, func(ctx context.Context) error {
			newUserIn(ctx, t, r, "ada", model.RoleUser)
			return failed
		})
		if !errors.Is(err, failed) {
			t.Fatalf("InTransaction = %v", err)
		}
		if _, err := r.users.GetBySubject(ctx, "https://idp.example.com", "ada"); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("the rolled back user exists: %v", err)
		}
		select {
		case table := <-changes:
			t.Fatalf("a rollback published %s", table)
		default:
		}
		if err := db.InTransaction(ctx, func(ctx context.Context) error {
			newUserIn(ctx, t, r, "bob", model.RoleUser)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if table := <-changes; table != TableUsers {
			t.Fatalf("published %s", table)
		}
	})
}

func TestUsageHistory(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx := context.Background()
		history, err := NewHistoryRepository(&Options{Database: db})
		if err != nil {
			t.Fatal(err)
		}
		samples := []model.UsageSample{
			{Account: "a", At: at.Add(-48 * time.Hour), Gauges: map[string]float64{"Session": 10}},
			{Account: "a", At: at, Gauges: map[string]float64{"Session": 42, "Weekly": 61.5}},
			{Account: "b", At: at, Gauges: map[string]float64{"Weekly": 3}},
		}
		if added, err := history.Append(ctx, samples); err != nil || added != 3 {
			t.Fatalf("Append = %d, %v", added, err)
		}
		if added, err := history.Append(ctx, samples); err != nil || added != 0 {
			t.Fatalf("a second Append of the same samples = %d, %v", added, err)
		}
		recent, err := history.Since(ctx, at.Add(-time.Hour))
		if err != nil || len(recent) != 2 || recent[0].Gauges["Weekly"] != 61.5 || !recent[0].At.Equal(at) {
			t.Fatalf("Since = %+v, %v", recent, err)
		}
		if dropped, err := history.DeleteBefore(ctx, at.Add(-time.Hour)); err != nil || dropped != 1 {
			t.Fatalf("DeleteBefore = %d, %v", dropped, err)
		}
		if count, err := history.Count(ctx); err != nil || count != 2 {
			t.Fatalf("Count = %d, %v", count, err)
		}
	})
}

// Review round 2, L: a login's write never carries a role: an admin's change at the same moment stays.
func TestRecordLoginLeavesTheRole(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx, r := context.Background(), newRepositories(t, db)
		bob := newUser(t, r, "bob", model.RoleUser)
		bob.Role = model.RoleAdmin // what a login read before an admin demoted bob
		if err := r.users.RecordLogin(ctx, bob); err != nil {
			t.Fatal(err)
		}
		if got, _ := r.users.Get(ctx, bob.ID); got.Role != model.RoleUser {
			t.Fatalf("the login wrote the role: %s", got.Role)
		}
	})
}
