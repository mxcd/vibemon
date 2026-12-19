package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/govengers/auth"
	"github.com/govengers/auth/password"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

// passwordIdentity is what govengers/auth's password provider hands OnLogin for the local user id.
func passwordIdentity(id string) *auth.Identity {
	userID := uuid.MustParse(id)
	return &auth.Identity{Provider: auth.ProviderPassword, Subject: id, UserID: userID, Active: true}
}

func (f *fixture) localLogins(t *testing.T) *repository.LocalLoginRepository {
	t.Helper()
	logins, err := repository.NewLocalLoginRepository(&repository.Options{Database: f.db})
	if err != nil {
		t.Fatal(err)
	}
	return logins
}

func TestAdminsCreateLocalUsersWhoSignInWithTheGeneratedPassword(t *testing.T) {
	testdatabase.ForEachDialect(t, func(t *testing.T, db *database.Database) {
		f := newFixture(t, db)
		adminContext, _ := f.login(t, "ada", "ada@example.com", true)
		bobContext, _ := f.login(t, "bob", "bob@example.com", true)

		if _, _, err := f.users.CreateLocal(bobContext, NewLocalUser{Username: "carol"}); !errors.Is(err, model.ErrForbidden) {
			t.Fatalf("a user created a local user: %v", err)
		}
		for _, name := range []string{"", "carol@example.com", "with space", "-dash", string(make([]byte, 65))} {
			if _, _, err := f.users.CreateLocal(adminContext, NewLocalUser{Username: name}); !errors.Is(err, model.ErrInvalid) {
				t.Errorf("user name %q: %v", name, err)
			}
		}
		user, secret, err := f.users.CreateLocal(adminContext, NewLocalUser{Username: " Carol ", Email: "carol@example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if !user.Local() || user.Username() != "carol" || user.Name != "carol" || user.Role != model.RoleUser || !user.Active || len(secret) < 20 {
			t.Fatalf("created %+v with a password of %d characters", user, len(secret))
		}
		if _, _, err := f.users.CreateLocal(adminContext, NewLocalUser{Username: "CAROL"}); !errors.Is(err, model.ErrConflict) {
			t.Fatalf("a user name taken in another case: %v", err)
		}
		login, err := f.localLogins(t).GetByUsername(context.Background(), "carol")
		if err != nil || login.UserID != user.ID {
			t.Fatalf("stored login: %+v, %v", login, err)
		}
		if matched, err := password.Verify(secret, login.PasswordHash); err != nil || !matched {
			t.Fatalf("the generated password does not verify: %v", err)
		}

		signedIn, err := f.users.LocalLogin(context.Background(), passwordIdentity(user.ID))
		if err != nil || signedIn.UserID.String() != user.ID || len(signedIn.Roles) != 0 || len(signedIn.Permissions) != 4 || signedIn.Name != "carol" {
			t.Fatalf("local login: %+v, %v", signedIn, err)
		}
		member, err := f.users.Member(context.Background(), signedIn)
		if err != nil || member.UserID != signedIn.UserID {
			t.Fatalf("Member of a local session: %+v, %v", member, err)
		}
		if stored, _ := f.userRepo.Get(context.Background(), user.ID); stored.LastLoginAt == nil {
			t.Fatal("the local login was not recorded")
		}

		// A local user is deactivated like any other: no new session, and the open one ends.
		if _, err := f.users.SetActive(adminContext, user.ID, false); err != nil {
			t.Fatal(err)
		}
		if _, err := f.users.LocalLogin(context.Background(), passwordIdentity(user.ID)); !errors.Is(err, auth.ErrForbidden) {
			t.Fatalf("a deactivated local user signed in: %v", err)
		}
		if _, err := f.users.Member(context.Background(), signedIn); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Fatalf("a deactivated local user's session: %v", err)
		}
	})
}

func TestLocalLoginRefusesAUserOfTheIdP(t *testing.T) {
	f := newFixture(t, testdatabase.SQLite(t))
	_, bob := f.login(t, "bob", "bob@example.com", true)
	if _, err := f.users.LocalLogin(context.Background(), passwordIdentity(bob.UserID.String())); !errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("an IdP user signed in through the password provider: %v", err)
	}
}

func TestResetPasswordIsForAdminsAndLocalUsersOnly(t *testing.T) {
	f := newFixture(t, testdatabase.SQLite(t))
	adminContext, _ := f.login(t, "ada", "ada@example.com", true)
	bobContext, bob := f.login(t, "bob", "bob@example.com", true)
	user, first, err := f.users.CreateLocal(adminContext, NewLocalUser{Username: "carol"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.users.ResetPassword(bobContext, user.ID); !errors.Is(err, model.ErrForbidden) {
		t.Fatalf("a user reset a password: %v", err)
	}
	if _, err := f.users.ResetPassword(adminContext, bob.UserID.String()); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("an IdP user's password reset: %v", err)
	}
	second, err := f.users.ResetPassword(adminContext, user.ID)
	if err != nil || second == first {
		t.Fatalf("reset: %v", err)
	}
	login, _ := f.localLogins(t).Get(context.Background(), user.ID)
	if old, _ := password.Verify(first, login.PasswordHash); old {
		t.Fatal("the old password still verifies")
	}
	if fresh, _ := password.Verify(second, login.PasswordHash); !fresh {
		t.Fatal("the new password does not verify")
	}
}

func TestChangePasswordChecksTheCurrentOneAndNeverTakesAKey(t *testing.T) {
	f := newFixture(t, testdatabase.SQLite(t))
	adminContext, _ := f.login(t, "ada", "ada@example.com", true)
	user, first, err := f.users.CreateLocal(adminContext, NewLocalUser{Username: "carol"})
	if err != nil {
		t.Fatal(err)
	}
	signedIn, err := f.users.LocalLogin(context.Background(), passwordIdentity(user.ID))
	if err != nil {
		t.Fatal(err)
	}
	carolContext := auth.WithIdentity(context.Background(), signedIn)
	const next = "a long new password"

	if err := f.users.ChangePassword(carolContext, "wrong", next); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("a wrong current password: %v", err)
	}
	if err := f.users.ChangePassword(carolContext, first, "short"); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("a short new password: %v", err)
	}
	if err := f.users.ChangePassword(adminContext, "anything", next); !errors.Is(err, model.ErrInvalid) {
		t.Fatalf("an IdP user changed a password: %v", err)
	}
	key, err := f.keys.Create(carolContext, CreateAPIKeyInput{Name: "cli", Scopes: []model.Scope{model.ScopeWrite}})
	if err != nil {
		t.Fatal(err)
	}
	keyIdentity, err := f.keys.Resolve(context.Background(), key.Text)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.users.ChangePassword(auth.WithIdentity(context.Background(), keyIdentity), first, next); !errors.Is(err, model.ErrForbidden) {
		t.Fatalf("an API key changed the password: %v", err)
	}
	if err := f.users.ChangePassword(carolContext, first, next); err != nil {
		t.Fatal(err)
	}
	login, _ := f.localLogins(t).Get(context.Background(), user.ID)
	if matched, _ := password.Verify(next, login.PasswordHash); !matched {
		t.Fatal("the new password does not verify")
	}
}
