package service

import (
	"context"
	"crypto/rand"
	"errors"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/govengers/auth"
	"github.com/govengers/auth/password"

	"github.com/mxcd/vibemon/internal/auditnote"
	"github.com/mxcd/vibemon/internal/model"
)

// usernamePattern is a local user's name: lower case, so the unique (issuer, subject) index keeps
// names unique however they are typed, and never an "@", which govengers/auth's login reads as an
// email.
var usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// passwordPolicy is what a password a user picks must meet; the generated ones meet it by far.
var passwordPolicy = password.Policy{MinimumLength: 12}

// NewLocalUser is what an admin gives for a local user: the user name they sign in with, the name
// others see them by (the user name when empty), an email (optional) and the role.
type NewLocalUser struct {
	Username string
	Name     string
	Email    string
	Role     model.Role
}

// CreateLocal creates a user who signs in with a user name and a password instead of through the IdP;
// admins only. The password is generated and returned once: the admin hands it over, the user
// changes it (ChangePassword).
func (s *UserService) CreateLocal(ctx context.Context, input NewLocalUser) (*model.User, string, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, "", err
	}
	if !who.Admin {
		return nil, "", model.ErrForbidden
	}
	username := strings.ToLower(strings.TrimSpace(input.Username))
	if !usernamePattern.MatchString(username) {
		return nil, "", model.Invalid("a user name is 1 to 64 of a-z, 0-9, '.', '_' and '-', starting with a letter or digit")
	}
	role := input.Role
	if role == "" {
		role = model.RoleUser
	}
	if !role.Valid() {
		return nil, "", model.Invalid("unknown role")
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		name = username
	}
	secret, hash, err := generatedPassword()
	if err != nil {
		return nil, "", err
	}
	now := s.now()
	user := &model.User{ID: uuid.NewString(), Issuer: model.IssuerLocal, Subject: username, Email: strings.TrimSpace(input.Email),
		Name: name, Role: role, Active: true, CreatedAt: now, UpdatedAt: now}
	err = s.unitOfWork.InTransaction(ctx, func(ctx context.Context) error {
		if err := s.users.Create(ctx, user); err != nil {
			if errors.Is(err, model.ErrConflict) {
				return errors.Join(model.ErrConflict, model.Reason("the user name "+username+" is taken"))
			}
			return err
		}
		auditnote.Note(ctx, "created the local user %s", username)
		return s.localLogins.Create(ctx, user.ID, hash)
	})
	if err != nil {
		return nil, "", err
	}
	return user, secret, nil
}

// ResetPassword gives a local user a new generated password, returned once; admins only. The user's
// sessions end at their next request (govengers/auth's credential stamp), their API keys stay.
func (s *UserService) ResetPassword(ctx context.Context, id string) (string, error) {
	who, err := acting(ctx)
	if err != nil {
		return "", err
	}
	if !who.Admin {
		return "", model.ErrForbidden
	}
	secret, hash, err := generatedPassword()
	if err != nil {
		return "", err
	}
	err = s.unitOfWork.InTransaction(ctx, func(ctx context.Context) error {
		user, err := s.users.Get(ctx, id)
		if err != nil {
			return err
		}
		if !user.Local() {
			return model.Invalid(displayOf(user) + " signs in through the IdP and has no password here")
		}
		auditnote.Note(ctx, "reset the password of %s", displayOf(user))
		return s.localLogins.SetPasswordHash(ctx, id, hash)
	})
	if err != nil {
		return "", err
	}
	return secret, nil
}

// ChangePassword replaces the acting local user's password after checking the current one; only from
// a signed-in session, never with an API key. Every session of the user ends with it, this one too.
func (s *UserService) ChangePassword(ctx context.Context, current, next string) error {
	who, err := acting(ctx)
	if err != nil {
		return err
	}
	if who.KeyID != "" {
		return model.ErrForbidden
	}
	if err := passwordPolicy.Validate(next); err != nil {
		return model.Invalid(err.Error())
	}
	login, err := s.localLogins.Get(ctx, who.UserID)
	if errors.Is(err, model.ErrNotFound) {
		return model.Invalid("you sign in through the IdP and have no password here")
	}
	if err != nil {
		return err
	}
	matched, err := password.Verify(current, login.PasswordHash)
	if err != nil || !matched {
		return model.Invalid("the current password is wrong")
	}
	// ponytail: both hashes run inside the mutation's transaction, which on SQLite holds the write
	// lock for their ~0.3 s; rare enough. Hashing before the engine opens the transaction is the upgrade.
	hash, err := password.Hash(next, password.DefaultParameters())
	if err != nil {
		return err
	}
	return s.unitOfWork.InTransaction(ctx, func(ctx context.Context) error {
		swapped, err := s.localLogins.SwapPasswordHash(ctx, who.UserID, login.PasswordHash, hash)
		if err != nil {
			return err
		}
		if !swapped {
			return errors.Join(model.ErrConflict, model.Reason("the password changed meanwhile"))
		}
		auditnote.Note(ctx, "changed their password")
		return nil
	})
}

// LocalLogin is the password provider's OnLogin hook: it records the login of a local user and
// answers the session's identity with the user's role and every scope. A deactivated user is
// refused, and so is anyone but a local user, whatever the storage answered.
func (s *UserService) LocalLogin(ctx context.Context, identity *auth.Identity) (*auth.Identity, error) {
	now := s.now()
	var user *model.User
	err := s.unitOfWork.InTransaction(ctx, func(ctx context.Context) error {
		found, err := s.users.Get(ctx, identity.UserID.String())
		switch {
		case err != nil:
			return err
		case !found.Local():
			return &auth.Error{Kind: auth.ErrForbidden, Code: "forbidden", Reason: "not a local user"}
		case !found.Active:
			return &auth.Error{Kind: auth.ErrForbidden, Code: "forbidden", Reason: "user deactivated"}
		}
		user = found
		user.LastLoginAt, user.UpdatedAt = &now, now
		return s.users.RecordLogin(ctx, user)
	})
	if err != nil {
		return nil, err
	}
	signedIn := identity.Clone()
	signedIn.Name, signedIn.Email, signedIn.Active, signedIn.Roles = user.Name, user.Email, true, rolesOf(user)
	signedIn.Permissions = sessionPermissions
	return signedIn, nil
}

// generatedPassword is a new random password (128 bits, base32) and its Argon2id hash.
func generatedPassword() (secret, hash string, err error) {
	secret = rand.Text()
	hash, err = password.Hash(secret, password.DefaultParameters())
	return secret, hash, err
}
