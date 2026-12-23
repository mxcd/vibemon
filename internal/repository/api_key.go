package repository

import (
	"context"
	"errors"
	"time"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository/internal/sqlc"
)

// APIKeyRepository keeps the users' API keys, the secret as its hash only.
type APIKeyRepository struct {
	database *database.Database
}

// NewAPIKeyRepository builds the repository; Options.Database is required.
func NewAPIKeyRepository(options *Options) (*APIKeyRepository, error) {
	if options == nil || options.Database == nil {
		return nil, errors.New(errNoDatabaseOption)
	}
	return &APIKeyRepository{database: options.Database}, nil
}

func (r *APIKeyRepository) queries(ctx context.Context) *sqlc.Queries {
	return sqlc.New(r.database.Executor(ctx))
}

// Create inserts the key.
func (r *APIKeyRepository) Create(ctx context.Context, key *model.APIKey) error {
	err := r.queries(ctx).InsertAPIKey(ctx, sqlc.InsertAPIKeyParams{
		ID: key.ID, UserID: key.UserID, Name: key.Name, Scopes: model.JoinScopes(key.Scopes),
		SecretHash: key.SecretHash, CreatedAt: key.CreatedAt, ExpiresAt: nullTime(key.ExpiresAt),
		Pooled: key.Pooled,
	})
	if err != nil {
		return mapError(err)
	}
	r.database.Touch(ctx, TableAPIKeys)
	return nil
}

// Get returns the key with the id, or model.ErrNotFound.
func (r *APIKeyRepository) Get(ctx context.Context, id string) (*model.APIKey, error) {
	row, err := r.queries(ctx).GetAPIKey(ctx, id)
	if err != nil {
		return nil, mapError(err)
	}
	return toAPIKey(row), nil
}

// ListOfUser returns the user's keys, newest first, revoked and expired ones included.
func (r *APIKeyRepository) ListOfUser(ctx context.Context, userID string) ([]model.APIKey, error) {
	rows, err := r.queries(ctx).ListAPIKeysOfUser(ctx, sqlc.ListAPIKeysOfUserParams{UserID: userID, PageLimit: maximumListedRows})
	if err != nil {
		return nil, mapError(err)
	}
	keys := make([]model.APIKey, 0, len(rows))
	for _, row := range rows {
		keys = append(keys, *toAPIKey(row))
	}
	return keys, nil
}

// ListPooled returns the pooled keys of all users that are not revoked, newest first.
func (r *APIKeyRepository) ListPooled(ctx context.Context) ([]model.APIKey, error) {
	rows, err := r.queries(ctx).ListPooledAPIKeys(ctx, maximumListedRows)
	if err != nil {
		return nil, mapError(err)
	}
	keys := make([]model.APIKey, 0, len(rows))
	for _, row := range rows {
		keys = append(keys, *toAPIKey(row))
	}
	return keys, nil
}

// Revoke revokes the user's key; model.ErrNotFound when the user has no such key that is not
// revoked already.
func (r *APIKeyRepository) Revoke(ctx context.Context, userID, id string, at time.Time) error {
	rows, err := r.queries(ctx).RevokeAPIKey(ctx, sqlc.RevokeAPIKeyParams{ID: id, UserID: userID, RevokedAt: nullTime(&at)})
	if err != nil {
		return mapError(err)
	}
	if rows == 0 {
		return model.ErrNotFound
	}
	r.database.Touch(ctx, TableAPIKeys)
	return nil
}

// Touch records that the key was used at the time; it reports no change, so no live read re-runs
// for every request a key sends.
func (r *APIKeyRepository) Touch(ctx context.Context, id string, at time.Time) error {
	return mapError(r.queries(ctx).TouchAPIKey(ctx, sqlc.TouchAPIKeyParams{ID: id, LastUsedAt: nullTime(&at)}))
}

func toAPIKey(row sqlc.ApiKey) *model.APIKey {
	return &model.APIKey{
		ID: row.ID, UserID: row.UserID, Name: row.Name, Scopes: model.SplitScopes(row.Scopes), SecretHash: row.SecretHash,
		CreatedAt: row.CreatedAt.UTC(), ExpiresAt: timeOf(row.ExpiresAt), LastUsedAt: timeOf(row.LastUsedAt),
		RevokedAt: timeOf(row.RevokedAt), Pooled: row.Pooled,
	}
}
