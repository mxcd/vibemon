package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/govengers/auth"

	"github.com/mxcd/vibemon/internal/auditnote"
	"github.com/mxcd/vibemon/internal/authorization"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
)

// UserServiceOptions configures the UserService. The repositories and UnitOfWork are required;
// AdminEmails are the verified emails that are made admins at their login.
type UserServiceOptions struct {
	UserRepository       *repository.UserRepository
	LocalLoginRepository *repository.LocalLoginRepository
	AuditRepository      *repository.AuditRepository
	UnitOfWork           UnitOfWork
	AdminEmails          []string
	Clock                Clock
}

// UserService provisions users at their login, lets admins manage them and create local users, and
// keeps the local users' passwords.
type UserService struct {
	users       *repository.UserRepository
	localLogins *repository.LocalLoginRepository
	audit       *repository.AuditRepository
	unitOfWork  UnitOfWork
	adminEmails []string
	now         Clock
}

// NewUserService builds the service.
func NewUserService(options *UserServiceOptions) (*UserService, error) {
	if options == nil || options.UserRepository == nil || options.LocalLoginRepository == nil || options.AuditRepository == nil || options.UnitOfWork == nil {
		return nil, errors.New("service: UserServiceOptions needs the UserRepository, the LocalLoginRepository, the AuditRepository and the UnitOfWork")
	}
	emails := make([]string, 0, len(options.AdminEmails))
	for _, email := range options.AdminEmails {
		emails = append(emails, strings.ToLower(strings.TrimSpace(email)))
	}
	return &UserService{users: options.UserRepository, localLogins: options.LocalLoginRepository, audit: options.AuditRepository, unitOfWork: options.UnitOfWork,
		adminEmails: emails, now: clockOr(options.Clock)}, nil
}

// sessionPermissions are what a signed-in user holds: every scope.
var sessionPermissions = authorization.Permissions(model.AllScopes)

// Login is the OIDC provider's OnLogin hook: it creates the user of a first login, records every
// later one, and answers the session's identity with the user's id, role and every scope. An admin
// email makes the user an admin only when the IdP verified it; nothing at a login ever demotes one.
// A deactivated user is refused.
func (s *UserService) Login(ctx context.Context, identity *auth.Identity) (*auth.Identity, error) {
	issuer, _ := identity.Claims["iss"].(string)
	if issuer == "" {
		issuer = identity.Provider
	}
	verified, _ := identity.Claims["email_verified"].(bool)
	named := verified && slices.Contains(s.adminEmails, strings.ToLower(identity.Email))
	now := s.now()
	var user *model.User
	err := s.unitOfWork.InTransaction(ctx, func(ctx context.Context) error {
		found, err := s.users.GetBySubject(ctx, issuer, identity.Subject)
		switch {
		case errors.Is(err, model.ErrNotFound):
			user = &model.User{ID: uuid.NewString(), Issuer: issuer, Subject: identity.Subject, Email: identity.Email,
				Name: displayName(identity), Role: model.RoleUser, Active: true, CreatedAt: now, UpdatedAt: now, LastLoginAt: &now}
			if named {
				user.Role = model.RoleAdmin
			}
			if err := s.users.Create(ctx, user); err != nil {
				return err
			}
			return s.record(ctx, user, "createUser", now)
		case err != nil:
			return err
		case !found.Active:
			return &auth.Error{Kind: auth.ErrForbidden, Code: "forbidden", Reason: "user deactivated"}
		}
		user = found
		user.Email, user.Name, user.LastLoginAt, user.UpdatedAt = identity.Email, displayName(identity), &now, now
		if err := s.users.RecordLogin(ctx, user); err != nil {
			return err
		}
		if named && user.Role != model.RoleAdmin {
			if err := s.users.SetRole(ctx, user.ID, model.RoleAdmin, now); err != nil {
				return err
			}
			user.Role = model.RoleAdmin
			return s.record(ctx, user, "promoteUser", now)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	signedIn := identity.Clone()
	signedIn.UserID, signedIn.Active, signedIn.Roles = uuid.MustParse(user.ID), true, rolesOf(user)
	signedIn.Permissions = sessionPermissions
	return signedIn, nil
}

// Member is a session's identity with the user as the database has them now, on every request: a
// deactivated user is signed out and a changed role acts at once, since OIDC refreshes nothing
// during a session. An API key's identity is built from the database already and passes as it is.
func (s *UserService) Member(ctx context.Context, identity *auth.Identity) (*auth.Identity, error) {
	if identity == nil || identity.Provider == "apikey" {
		return identity, nil
	}
	user, err := s.users.Get(ctx, identity.UserID.String())
	if errors.Is(err, model.ErrNotFound) {
		return nil, &auth.Error{Kind: auth.ErrUnauthenticated, Code: "unauthenticated", Reason: "user gone"}
	}
	if err != nil {
		return nil, err
	}
	if !user.Active {
		return nil, &auth.Error{Kind: auth.ErrUnauthenticated, Code: "unauthenticated", Reason: "user deactivated"}
	}
	current := identity.Clone()
	current.Roles, current.Permissions = rolesOf(user), sessionPermissions
	return current, nil
}

// Me returns the acting user.
func (s *UserService) Me(ctx context.Context) (*model.User, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, err
	}
	return s.users.Get(ctx, who.UserID)
}

// List returns the users: every field to an admin; to anyone else the active users with their id and
// name only, what picking a user to share an account with needs (review round 1, finding 18).
func (s *UserService) List(ctx context.Context) ([]model.User, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, err
	}
	users, err := s.users.List(ctx)
	if err != nil || who.Admin {
		return users, err
	}
	shown := make([]model.User, 0, len(users))
	for _, user := range users {
		if user.Active {
			shown = append(shown, model.User{ID: user.ID, Name: user.Name, Active: true})
		}
	}
	return shown, nil
}

// SetRole changes a user's role; admins only, and never the last active admin's away.
func (s *UserService) SetRole(ctx context.Context, id string, role model.Role) (*model.User, error) {
	return s.change(ctx, id, func(ctx context.Context, user *model.User) error {
		if !role.Valid() {
			return model.Invalid("unknown role")
		}
		if user.Role == model.RoleAdmin && role != model.RoleAdmin && user.Active {
			if err := s.notLastAdmin(ctx); err != nil {
				return err
			}
		}
		auditnote.Note(ctx, "made %s %s", displayOf(user), map[model.Role]string{model.RoleAdmin: "an admin", model.RoleUser: "a user"}[role])
		return s.users.SetRole(ctx, id, role, s.now())
	})
}

// SetActive signs a user in or out for good; admins only, never themselves.
func (s *UserService) SetActive(ctx context.Context, id string, active bool) (*model.User, error) {
	return s.change(ctx, id, func(ctx context.Context, user *model.User) error {
		if who, _ := acting(ctx); who.UserID == id && !active {
			return model.Invalid("an admin cannot deactivate themselves")
		}
		if !active && user.Role == model.RoleAdmin && user.Active {
			if err := s.notLastAdmin(ctx); err != nil {
				return err
			}
		}
		if active {
			auditnote.Note(ctx, "activated %s", displayOf(user))
		} else {
			auditnote.Note(ctx, "deactivated %s", displayOf(user))
		}
		return s.users.SetActive(ctx, id, active, s.now())
	})
}

// change applies a change to the user in one transaction; apply runs on the transaction's context.
func (s *UserService) change(ctx context.Context, id string, apply func(ctx context.Context, user *model.User) error) (*model.User, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, err
	}
	if !who.Admin {
		return nil, model.ErrForbidden
	}
	var changed *model.User
	err = s.unitOfWork.InTransaction(ctx, func(ctx context.Context) error {
		// The admins are locked before the target is read (review round 2, L): a promotion or demotion
		// at the same moment then reads what this one wrote.
		if err := s.users.LockAdmins(ctx); err != nil {
			return err
		}
		user, err := s.users.Get(ctx, id)
		if err != nil {
			return err
		}
		if err := apply(ctx, user); err != nil {
			return err
		}
		changed, err = s.users.Get(ctx, id)
		return err
	})
	return changed, err
}

func (s *UserService) notLastAdmin(ctx context.Context) error {
	admins, err := s.users.CountActiveAdmins(ctx)
	if err != nil {
		return err
	}
	if admins <= 1 {
		return errors.Join(model.ErrConflict, errors.New("the last admin stays an admin"))
	}
	return nil
}

// record writes an audit entry for what a login did, which no livewire mutation covers.
func (s *UserService) record(ctx context.Context, user *model.User, action string, now time.Time) error {
	summary := map[string]string{"createUser": "signed in for the first time", "promoteUser": "became an admin through VIBEMON_ADMIN_EMAILS"}[action]
	actor := "oidc:" + user.Subject
	parameters, err := json.Marshal(map[string]string{"email": user.Email})
	if err != nil {
		return err
	}
	return s.audit.Write(ctx, &model.AuditEntry{ID: uuid.Must(uuid.NewV7()).String(), At: now, UserID: user.ID,
		Actor: actor, RealActor: actor, Action: action, Parameters: string(parameters), Summary: summary, Status: 200})
}

func rolesOf(user *model.User) []string {
	if user.Role == model.RoleAdmin {
		return []string{auth.RoleAdmin}
	}
	return nil
}

func displayName(identity *auth.Identity) string {
	if identity.Name != "" {
		return identity.Name
	}
	if identity.Username != "" {
		return identity.Username
	}
	return identity.Email
}
