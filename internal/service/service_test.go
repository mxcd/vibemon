package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/govengers/auth"

	"github.com/mxcd/vibemon/internal/actor"
	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

func TestMain(m *testing.M) { os.Exit(testdatabase.Main(m).Run()) }

type fixture struct {
	db       *database.Database
	users    *UserService
	keys     *APIKeyService
	named    *NamedPoolService
	userRepo *repository.UserRepository
	audit    *repository.AuditRepository
	clock    *time.Time
}

func newFixture(t *testing.T, db *database.Database) *fixture {
	t.Helper()
	options := &repository.Options{Database: db}
	userRepository, _ := repository.NewUserRepository(options)
	localLoginRepository, _ := repository.NewLocalLoginRepository(options)
	keyRepository, _ := repository.NewAPIKeyRepository(options)
	auditRepository, _ := repository.NewAuditRepository(options)
	poolRepository, _ := repository.NewNamedPoolRepository(options)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	f := &fixture{db: db, userRepo: userRepository, audit: auditRepository, clock: &now}
	clock := func() time.Time { return *f.clock }
	var err error
	f.users, err = NewUserService(&UserServiceOptions{UserRepository: userRepository, LocalLoginRepository: localLoginRepository, AuditRepository: auditRepository,
		UnitOfWork: db, AdminEmails: []string{" Ada@Example.com "}, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	f.keys, err = NewAPIKeyService(&APIKeyServiceOptions{APIKeyRepository: keyRepository, UserRepository: userRepository,
		NamedPoolRepository: poolRepository, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	f.named, err = NewNamedPoolService(&NamedPoolServiceOptions{NamedPoolRepository: poolRepository, APIKeyRepository: keyRepository,
		UserRepository: userRepository, Pool: noFilings{}, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// noFilings is a vault without accounts.
type noFilings struct{}

func (noFilings) Filings() ([]model.PoolFiling, error) { return nil, nil }

func oidcIdentity(subject, email string, verified bool) *auth.Identity {
	return &auth.Identity{Provider: "sso", Subject: subject, Email: email, Name: subject, Active: true,
		Claims: map[string]any{"iss": "https://idp.example.com", "email_verified": verified}}
}

// login signs the user in and answers a context acting as them through a session.
func (f *fixture) login(t *testing.T, subject, email string, verified bool) (context.Context, *auth.Identity) {
	t.Helper()
	identity, err := f.users.Login(context.Background(), oidcIdentity(subject, email, verified))
	if err != nil {
		t.Fatal(err)
	}
	return auth.WithIdentity(context.Background(), identity), identity
}

func TestLoginProvisionsAndPromotesOnlyVerifiedAdminEmails(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		f := newFixture(t, db)
		original := oidcIdentity("ada-sub", "ada@example.com", false)
		unverified, err := f.users.Login(context.Background(), original)
		if err != nil {
			t.Fatal(err)
		}
		if original.UserID != uuid.Nil || original.Roles != nil {
			t.Fatal("Login changed the identity it was given")
		}
		if unverified.UserID == uuid.Nil || len(unverified.Roles) != 0 || !unverified.Active || len(unverified.Permissions) != 4 {
			t.Fatalf("an unverified admin email: %+v", unverified)
		}
		verified, err := f.users.Login(context.Background(), oidcIdentity("ada-sub", "ada@example.com", true))
		if err != nil {
			t.Fatal(err)
		}
		if verified.UserID != unverified.UserID || len(verified.Roles) != 1 || verified.Roles[0] != auth.RoleAdmin {
			t.Fatalf("the verified login: %+v", verified)
		}
		entries, _ := f.audit.List(context.Background(), "")
		if len(entries) != 2 || entries[0].Action != "promoteUser" || entries[1].Action != "createUser" {
			t.Fatalf("audit: %+v", entries)
		}
		bob, err := f.users.Login(context.Background(), oidcIdentity("bob-sub", "bob@example.com", true))
		if err != nil || len(bob.Roles) != 0 {
			t.Fatalf("bob: %+v, %v", bob, err)
		}
	})
}

func TestAdminsManageUsersButNeverTheLastAdmin(t *testing.T) {
	f := newFixture(t, testdatabase.SQLite(t))
	adminContext, admin := f.login(t, "ada", "ada@example.com", true)
	bobContext, bob := f.login(t, "bob", "bob@example.com", true)

	if _, err := f.users.SetRole(bobContext, admin.UserID.String(), model.RoleUser); !errors.Is(err, model.ErrForbidden) {
		t.Fatalf("a user changed a role: %v", err)
	}
	if _, err := f.users.SetRole(adminContext, admin.UserID.String(), model.RoleUser); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("the last admin demoted: %v", err)
	}
	if _, err := f.users.SetActive(adminContext, admin.UserID.String(), false); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("an admin deactivated themselves: %v", err)
	}
	if _, err := f.users.SetRole(adminContext, bob.UserID.String(), "root"); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("an unknown role: %v", err)
	}
	promoted, err := f.users.SetRole(adminContext, bob.UserID.String(), model.RoleAdmin)
	if err != nil || promoted.Role != model.RoleAdmin {
		t.Fatalf("promote: %+v, %v", promoted, err)
	}
	// The session's identity follows the database on its next request.
	member, err := f.users.Member(context.Background(), bob)
	if err != nil || len(member.Roles) != 1 {
		t.Fatalf("Member after the promotion: %+v, %v", member, err)
	}
	if _, err := f.users.SetActive(adminContext, bob.UserID.String(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.users.Member(context.Background(), bob); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("a deactivated user's session: %v", err)
	}
	if _, err := f.users.Login(context.Background(), oidcIdentity("bob", "bob@example.com", true)); !errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("a deactivated user's login: %v", err)
	}
}

func TestAPIKeysResolveToTheirUserCappedByScopes(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		f := newFixture(t, db)
		adminContext, admin := f.login(t, "ada", "ada@example.com", true)
		ctx := context.Background()

		readKey, err := f.keys.Create(adminContext, CreateAPIKeyInput{Name: "reader", Scopes: []model.Scope{model.ScopeRead}})
		if err != nil {
			t.Fatal(err)
		}
		if !LooksLikeAPIKey(readKey.Text) || readKey.Key.SecretHash == "" {
			t.Fatalf("issued key: %+v", readKey)
		}
		identity, err := f.keys.Resolve(ctx, readKey.Text)
		if err != nil {
			t.Fatal(err)
		}
		if identity.Provider != actor.APIKeyProvider || identity.UserID != admin.UserID || identity.Subject != readKey.Key.ID ||
			len(identity.Roles) != 0 || len(identity.Permissions) != 1 || identity.Permissions[0].String() != "vibemon:read" {
			t.Fatalf("a read key of an admin: %+v", identity)
		}
		writeKey, _ := f.keys.Create(adminContext, CreateAPIKeyInput{Name: "writer", Scopes: []model.Scope{model.ScopeWrite, model.ScopeInference}})
		if identity, err := f.keys.Resolve(ctx, writeKey.Text); err != nil || len(identity.Roles) != 1 {
			t.Fatalf("a write key of an admin is an admin: %+v, %v", identity, err)
		}

		// A key cannot make, list or revoke keys.
		keyContext := auth.WithIdentity(ctx, identity)
		if _, err := f.keys.Create(keyContext, CreateAPIKeyInput{Name: "wider", Scopes: model.AllScopes}); !errors.Is(err, model.ErrForbidden) {
			t.Fatalf("a key made a key: %v", err)
		}
		if err := f.keys.Revoke(keyContext, readKey.Key.ID); !errors.Is(err, model.ErrForbidden) {
			t.Fatalf("a key revoked a key: %v", err)
		}

		wrong := readKey.Text[:len(readKey.Text)-1] + "A"
		if wrong == readKey.Text {
			wrong = readKey.Text[:len(readKey.Text)-1] + "B"
		}
		for name, text := range map[string]string{
			"malformed": "vmk_nothex.secret", "unknown": "vmk_" + "00112233445566778899aabbccddeeff" + readKey.Text[36:],
			"wrong secret": wrong, "foreign prefix": "sk-ant-" + readKey.Text[4:],
		} {
			if _, err := f.keys.Resolve(ctx, text); !errors.Is(err, auth.ErrUnauthenticated) {
				t.Errorf("%s: %v", name, err)
			}
		}

		// Revocation acts on the very next request although the verification is remembered.
		if err := f.keys.Revoke(adminContext, readKey.Key.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := f.keys.Resolve(ctx, readKey.Text); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Fatalf("a revoked key: %v", err)
		}
		keys, err := f.keys.List(adminContext)
		if err != nil || len(keys) != 1 || keys[0].ID != writeKey.Key.ID {
			t.Fatalf("List = %v, %v", keys, err)
		}
	})
}

func TestAPIKeyExpiryAndDeactivatedUsers(t *testing.T) {
	f := newFixture(t, testdatabase.SQLite(t))
	adminContext, _ := f.login(t, "ada", "ada@example.com", true)
	bobContext, bob := f.login(t, "bob", "bob@example.com", true)
	past := f.clock.Add(-time.Second)
	if _, err := f.keys.Create(bobContext, CreateAPIKeyInput{Name: "old", Scopes: []model.Scope{model.ScopeRead}, ExpiresAt: &past}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("a key that expired already: %v", err)
	}
	if _, err := f.keys.Create(bobContext, CreateAPIKeyInput{Name: " ", Scopes: []model.Scope{model.ScopeRead}}); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("a key without a name: %v", err)
	}
	expires := f.clock.Add(time.Hour)
	key, err := f.keys.Create(bobContext, CreateAPIKeyInput{Name: "day", Scopes: []model.Scope{model.ScopeInference}, ExpiresAt: &expires})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.keys.Resolve(context.Background(), key.Text); err != nil {
		t.Fatal(err)
	}
	if _, err := f.users.SetActive(adminContext, bob.UserID.String(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.keys.Resolve(context.Background(), key.Text); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("a deactivated user's key: %v", err)
	}
	if _, err := f.users.SetActive(adminContext, bob.UserID.String(), true); err != nil {
		t.Fatal(err)
	}
	*f.clock = expires
	if _, err := f.keys.Resolve(context.Background(), key.Text); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("an expired key: %v", err)
	}
}

func TestParseKey(t *testing.T) {
	good := "vmk_0123456789abcdef0123456789abcdef.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQ"
	cases := map[string]bool{
		good: true,
		"vmk_0123456789ABCDEF0123456789abcdef.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQ": false, // upper-case hex
		"vmk_0123456789abcdef0123456789abcdef":                                             false,
		"vmk_0123456789abcdef0123456789abcde.abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQ":  false,
		"vmk_0123456789abcdef0123456789abcdef.abc":                                         false,
		"vmr1.key.worker.1.mac":                                                            false,
		"":                                                                                 false,
	}
	for text, want := range cases {
		if got := LooksLikeAPIKey(text); got != want {
			t.Errorf("LooksLikeAPIKey(%q) = %v", text, got)
		}
	}
}

// Review round 1, MAJOR 6: a key is kept as the SHA-256 of its secret, and a flood of well-formed
// unknown keys costs a lookup each, nothing a real key waits behind.
func TestUnknownKeysCostNothingAKeyWaitsFor(t *testing.T) {
	f := newFixture(t, testdatabase.SQLite(t))
	ctx, _ := f.login(t, "bob", "bob@example.com", true)
	created, err := f.keys.Create(ctx, CreateAPIKeyInput{Name: "real", Scopes: []model.Scope{model.ScopeRead}})
	if err != nil {
		t.Fatal(err)
	}
	if len(created.Key.SecretHash) != 64 || strings.HasPrefix(created.Key.SecretHash, "$argon2") {
		t.Fatalf("stored hash %q is no SHA-256", created.Key.SecretHash)
	}
	start := time.Now()
	var wait sync.WaitGroup
	for i := range 200 {
		wait.Go(func() {
			unknown := fmt.Sprintf("vmk_%032x.%s", i, created.Text[len(created.Text)-43:])
			if _, err := f.keys.Resolve(context.Background(), unknown); !errors.Is(err, auth.ErrUnauthenticated) {
				t.Errorf("an unknown key: %v", err)
			}
		})
	}
	wait.Wait()
	if _, err := f.keys.Resolve(context.Background(), created.Text); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("200 unknown keys and one real one took %s", took)
	}
}

// Review round 1, finding 22: two admins demoting each other at once leave one admin, on both
// dialects (the admins' rows are locked before they are counted).
func TestTwoDemotionsAtOnceLeaveAnAdmin(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		f := newFixture(t, db)
		f.users.adminEmails = []string{"ada@example.com", "bob@example.com"}
		adaContext, ada := f.login(t, "ada", "ada@example.com", true)
		bobContext, bob := f.login(t, "bob", "bob@example.com", true)
		for range 5 {
			var wait sync.WaitGroup
			wait.Go(func() { _, _ = f.users.SetRole(adaContext, bob.UserID.String(), model.RoleUser) })
			wait.Go(func() { _, _ = f.users.SetRole(bobContext, ada.UserID.String(), model.RoleUser) })
			wait.Wait()
			if admins, err := f.userRepo.CountActiveAdmins(context.Background()); err != nil || admins != 1 {
				t.Fatalf("admins after two demotions at once: %d, %v", admins, err)
			}
			// make both admins again for the next round
			for _, id := range []string{ada.UserID.String(), bob.UserID.String()} {
				if err := f.userRepo.SetRole(context.Background(), id, model.RoleAdmin, *f.clock); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}
