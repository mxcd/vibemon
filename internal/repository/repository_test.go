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

// A Mac's history.jsonl loaded by SQL (README, "Moving accounts to a server"): the lines go into a
// staging table as they are (account, at as written, gauges as JSON), and one INSERT per dialect
// files them. The README's staging table is TEMP, which lives in its one psql or sqlite3 session;
// here the pool may run each statement on another connection, so it is a table of the test's
// database. On SQLite at is text compared as text, so it must be UTC in the driver's layout; the
// three fraction digits strftime gives compare correctly against the bounds the reads bind. A
// second load adds nothing.
func TestUsageSamplesLoadedBySQL(t *testing.T) {
	load := map[database.Dialect]string{
		database.SQLite: `INSERT INTO usage_samples (account_key, at, gauges)
SELECT account_key, strftime('%Y-%m-%d %H:%M:%f', at) || '+00:00', gauges FROM mac_history WHERE true
ON CONFLICT (account_key, at) DO NOTHING`,
		database.Postgres: `INSERT INTO usage_samples (account_key, at, gauges)
SELECT account_key, at::timestamptz, gauges FROM mac_history
ON CONFLICT (account_key, at) DO NOTHING`,
	}
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx := context.Background()
		history, err := NewHistoryRepository(&Options{Database: db})
		if err != nil {
			t.Fatal(err)
		}
		// at as history.jsonl writes it: RFC 3339 with the Mac's offset and up to nine fraction digits
		lines := [][3]string{
			{"u-moved", "2026-12-02T13:30:15.123456789+01:00", `{"Session":42,"Weekly":61.5}`},
			{"codex:moved@example.com", "2026-12-02T12:30:15Z", `{"Weekly":3}`},
		}
		executor := db.Executor(ctx)
		if _, err := executor.ExecContext(ctx, `CREATE TABLE mac_history (account_key text, at text, gauges text)`); err != nil {
			t.Fatal(err)
		}
		for _, line := range lines {
			if _, err := executor.ExecContext(ctx, `INSERT INTO mac_history VALUES (?, ?, ?)`, line[0], line[1], line[2]); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			if _, err := executor.ExecContext(ctx, load[db.Dialect()]); err != nil {
				t.Fatal(err)
			}
		}
		moved := time.Date(2026, 12, 2, 12, 30, 15, 123000000, time.UTC) // SQLite keeps milliseconds
		if db.Dialect() == database.Postgres {
			moved = time.Date(2026, 12, 2, 12, 30, 15, 123457000, time.UTC) // PostgreSQL rounds to microseconds
		}
		samples, err := history.Since(ctx, time.Date(2026, 12, 2, 12, 30, 15, 0, time.UTC))
		if err != nil || len(samples) != 2 {
			t.Fatalf("Since = %+v, %v", samples, err)
		}
		byKey := map[string]model.UsageSample{}
		for _, sample := range samples {
			byKey[sample.Account] = sample
		}
		if got := byKey["u-moved"]; !got.At.Equal(moved) || got.Gauges["Weekly"] != 61.5 {
			t.Fatalf("the moved login's sample: %+v", got)
		}
		if got := byKey["codex:moved@example.com"]; !got.At.Equal(time.Date(2026, 12, 2, 12, 30, 15, 0, time.UTC)) || got.Gauges["Weekly"] != 3 {
			t.Fatalf("the moved ChatGPT login's sample: %+v", got)
		}
		if from, err := history.Since(ctx, moved); err != nil || len(from) != 1 || from[0].Account != "u-moved" {
			t.Fatalf("Since the last sample's instant = %+v, %v", from, err)
		}
		if later, err := history.Since(ctx, moved.Add(time.Microsecond)); err != nil || len(later) != 0 {
			t.Fatalf("Since a microsecond after the last sample = %+v, %v", later, err)
		}
	})
}

// Lease tokens on both dialects: the live count, an extension, a revocation that ends the lease (and
// keeps an earlier one), usage that adds up per line and unmetered per token, and the deletion of
// tokens past a time with their usage.
func TestLeaseTokens(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		ctx, r := context.Background(), newRepositories(t, db)
		leases, err := NewLeaseRepository(&Options{Database: db})
		if err != nil {
			t.Fatal(err)
		}
		ada := newUser(t, r, "ada", model.RoleUser)
		token := func(id, label string, until time.Time) *model.LeaseToken {
			lease := &model.LeaseToken{ID: id, UserID: ada.ID, Label: label, SecretHash: "hash", CreatedAt: at, LeaseUntil: until}
			if err := leases.Create(ctx, lease); err != nil {
				t.Fatal(err)
			}
			return lease
		}
		one := token("0123456789abcdef0123456789abcde1", "w-1", at.Add(time.Hour))
		two := token("0123456789abcdef0123456789abcde2", "w-1", at.Add(time.Minute))
		token("0123456789abcdef0123456789abcde3", "w-2", at.Add(-time.Minute))
		if n, err := leases.CountLive(ctx, ada.ID, at); err != nil || n != 2 {
			t.Fatalf("CountLive = %d, %v", n, err)
		}
		if err := leases.Extend(ctx, ada.ID, two.ID, at.Add(2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := leases.Extend(ctx, "someone-else", two.ID, at.Add(2*time.Hour)); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("another user's extension: %v", err)
		}
		if err := leases.Revoke(ctx, ada.ID, one.ID, at.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := leases.Revoke(ctx, ada.ID, one.ID, at.Add(time.Minute)); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("a second revocation: %v", err)
		}
		if err := leases.Extend(ctx, ada.ID, one.ID, at.Add(time.Hour)); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("a revoked token's extension: %v", err)
		}
		got, err := leases.Get(ctx, one.ID)
		if err != nil || got.RevokedAt == nil || !got.LeaseUntil.Equal(at.Add(time.Minute)) || !got.Over(at.Add(time.Minute)) {
			t.Fatalf("a revoked token = %+v, %v", got, err)
		}
		if err := leases.Extend(ctx, ada.ID, two.ID, at.Add(-time.Hour)); err != nil { // lapsed before its revocation
			t.Fatal(err)
		}
		if err := leases.Revoke(ctx, ada.ID, two.ID, at); err != nil {
			t.Fatal(err)
		}
		if got, _ := leases.Get(ctx, two.ID); !got.LeaseUntil.Equal(at.Add(-time.Hour)) {
			t.Fatalf("a revocation keeps an earlier lapse: %+v", got)
		}
		line := model.LeaseUsageLine{Model: "claude-opus-5-5", Kind: "input", Billing: "list", Tokens: 10, CostMicroUSD: 50}
		unpriced := line
		unpriced.Unpriced = true
		first := model.LeaseBatch{ID: "b0000000000000000000000000000001", Usage: []model.LeaseUsage{{TokenID: one.ID, Lines: []model.LeaseUsageLine{line}, Unmetered: 1}}}
		second := model.LeaseBatch{ID: "b0000000000000000000000000000002", Usage: []model.LeaseUsage{
			{TokenID: one.ID, Lines: []model.LeaseUsageLine{unpriced}}, {TokenID: two.ID, Lines: []model.LeaseUsageLine{line}, Unmetered: 2}}}
		// The second batch twice: a replay after a crash between the commit and the acknowledgement.
		for _, batch := range []model.LeaseBatch{first, second, second} {
			if err := leases.ApplyBatch(ctx, batch, at); err != nil {
				t.Fatal(err)
			}
		}
		if applied, err := leases.BatchApplied(ctx, second.ID); err != nil || !applied {
			t.Fatalf("BatchApplied = %v, %v", applied, err)
		}
		if applied, _ := leases.BatchApplied(ctx, "b0000000000000000000000000000003"); applied {
			t.Fatal("an unknown batch is applied")
		}
		tokens, lines, err := leases.OfLabel(ctx, ada.ID, "w-1")
		if err != nil || len(tokens) != 2 || tokens[0].Unmetered != 1 || tokens[1].Unmetered != 2 {
			t.Fatalf("OfLabel tokens = %+v, %v", tokens, err)
		}
		if l := lines[one.ID]; len(l) != 1 || l[0].Tokens != 20 || l[0].CostMicroUSD != 100 || !l[0].Unpriced {
			t.Fatalf("one's usage adds up: %+v", l)
		}
		bad := model.LeaseBatch{ID: "b0000000000000000000000000000004", Usage: []model.LeaseUsage{{TokenID: one.ID, Lines: []model.LeaseUsageLine{{Model: "m", Kind: "thinking", Billing: "list"}}}}}
		if !errors.Is(leases.ApplyBatch(ctx, bad, at), model.ErrInvalid) {
			t.Fatal("a kind outside the four must be refused")
		}
		if applied, _ := leases.BatchApplied(ctx, bad.ID); applied {
			t.Fatal("a refused batch is recorded")
		}
		if n, err := leases.DeleteBefore(ctx, at.Add(30*time.Second)); err != nil || n != 2 { // two (lapsed) and the w-2 token
			t.Fatalf("DeleteBefore = %d, %v", n, err)
		}
		if applied, _ := leases.BatchApplied(ctx, first.ID); applied {
			t.Fatal("a batch record older than the cut is deleted")
		}
		if _, lines, _ := leases.OfLabel(ctx, ada.ID, "w-1"); len(lines[two.ID]) != 0 || len(lines[one.ID]) != 1 {
			t.Fatalf("after the deletion: %+v", lines)
		}
	})
}
