package repository

import (
	"context"
	"errors"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository/internal/sqlc"
)

// LocalLoginRepository keeps the password hashes of the local users; their users row is the
// UserRepository's.
type LocalLoginRepository struct {
	database *database.Database
}

// NewLocalLoginRepository builds the repository; Options.Database is required.
func NewLocalLoginRepository(options *Options) (*LocalLoginRepository, error) {
	if options == nil || options.Database == nil {
		return nil, errors.New(errNoDatabaseOption)
	}
	return &LocalLoginRepository{database: options.Database}, nil
}

func (r *LocalLoginRepository) queries(ctx context.Context) *sqlc.Queries {
	return sqlc.New(r.database.Executor(ctx))
}

// Create stores the password hash of a local user whose users row exists.
func (r *LocalLoginRepository) Create(ctx context.Context, userID, passwordHash string) error {
	return mapError(r.queries(ctx).InsertLocalLogin(ctx, sqlc.InsertLocalLoginParams{UserID: userID, PasswordHash: passwordHash}))
}

// GetByUsername returns the local user with the user name as stored (lower case), or
// model.ErrNotFound.
func (r *LocalLoginRepository) GetByUsername(ctx context.Context, username string) (*model.LocalLogin, error) {
	row, err := r.queries(ctx).GetLocalLoginByUsername(ctx, username)
	if err != nil {
		return nil, mapError(err)
	}
	return &model.LocalLogin{UserID: row.ID, Username: row.Subject, PasswordHash: row.PasswordHash}, nil
}

// Get returns the local user with the id, or model.ErrNotFound, also for a user of the IdP.
func (r *LocalLoginRepository) Get(ctx context.Context, userID string) (*model.LocalLogin, error) {
	row, err := r.queries(ctx).GetLocalLogin(ctx, userID)
	if err != nil {
		return nil, mapError(err)
	}
	return &model.LocalLogin{UserID: row.ID, Username: row.Subject, PasswordHash: row.PasswordHash}, nil
}

// SetPasswordHash replaces the hash; model.ErrNotFound when the user has none.
func (r *LocalLoginRepository) SetPasswordHash(ctx context.Context, userID, newHash string) error {
	changed, err := r.queries(ctx).SetLocalPassword(ctx, sqlc.SetLocalPasswordParams{UserID: userID, NewHash: newHash})
	if err != nil {
		return mapError(err)
	}
	if changed == 0 {
		return model.ErrNotFound
	}
	return nil
}

// SwapPasswordHash replaces the hash only while it is still currentHash and reports whether it did:
// a password changed at the same moment is never overwritten.
func (r *LocalLoginRepository) SwapPasswordHash(ctx context.Context, userID, currentHash, newHash string) (bool, error) {
	changed, err := r.queries(ctx).SwapLocalPassword(ctx, sqlc.SwapLocalPasswordParams{UserID: userID, CurrentHash: currentHash, NewHash: newHash})
	return changed == 1, mapError(err)
}
