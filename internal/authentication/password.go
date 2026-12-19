package authentication

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/govengers/auth/password"

	"github.com/mxcd/vibemon/internal/model"
)

// PasswordPrefix is the password provider's route prefix: POST /auth/password/login and /logout.
const PasswordPrefix = "/auth/password"

// LocalLogins is what the password provider reads the local users from and writes a rehash to
// (repository.LocalLoginRepository).
type LocalLogins interface {
	GetByUsername(ctx context.Context, username string) (*model.LocalLogin, error)
	Get(ctx context.Context, userID string) (*model.LocalLogin, error)
	SwapPasswordHash(ctx context.Context, userID, currentHash, newHash string) (bool, error)
}

// errNoTOTP answers the second-factor methods, which the provider never calls with TOTP off.
var errNoTOTP = errors.New("authentication: vibemon has no second factor for local users")

// passwordStorage is govengers/auth's password.Storage on the local users: login by user name only,
// no registration and no TOTP (both off in the provider), so their methods refuse.
type passwordStorage struct {
	logins LocalLogins
}

func (s passwordStorage) CreateUser(context.Context, *password.User) error {
	return errors.New("authentication: local users are created by an admin, never registered")
}

// GetUserByUsername looks the name up as stored: lower case (service.CreateLocal).
func (s passwordStorage) GetUserByUsername(ctx context.Context, username string) (*password.User, error) {
	return userOf(s.logins.GetByUsername(ctx, strings.ToLower(username)))
}

func (s passwordStorage) GetUserByEmail(context.Context, string) (*password.User, error) {
	return nil, password.ErrUserNotFound
}

func (s passwordStorage) GetUserByID(ctx context.Context, id uuid.UUID) (*password.User, error) {
	return userOf(s.logins.Get(ctx, id.String()))
}

func (s passwordStorage) UpdatePasswordHash(ctx context.Context, id uuid.UUID, currentHash, newHash string) error {
	_, err := s.logins.SwapPasswordHash(ctx, id.String(), currentHash, newHash)
	return err
}

func (s passwordStorage) ConsumeTOTPAttempt(context.Context, uuid.UUID, int) (int, error) {
	return 0, errNoTOTP
}
func (s passwordStorage) ResetTOTPAttempts(context.Context, uuid.UUID) error { return errNoTOTP }
func (s passwordStorage) ConsumeTOTPStep(context.Context, uuid.UUID, time.Time) (bool, error) {
	return false, errNoTOTP
}
func (s passwordStorage) ConsumeBackupCode(context.Context, uuid.UUID, string) (bool, error) {
	return false, errNoTOTP
}
func (s passwordStorage) SetTOTP(context.Context, uuid.UUID, string, []string) (bool, error) {
	return false, errNoTOTP
}
func (s passwordStorage) ClearTOTP(context.Context, uuid.UUID) error { return errNoTOTP }

func userOf(login *model.LocalLogin, err error) (*password.User, error) {
	if errors.Is(err, model.ErrNotFound) {
		return nil, password.ErrUserNotFound
	}
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(login.UserID)
	if err != nil {
		return nil, err
	}
	return &password.User{ID: id, Username: &login.Username, PasswordHash: login.PasswordHash}, nil
}

var _ password.Storage = passwordStorage{}
