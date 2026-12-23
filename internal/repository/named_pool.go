package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository/internal/sqlc"
)

// NamedPoolRepository keeps the named pools, their accounts by filing id and the pooled keys that are
// authorized on them. Nothing of it is cached: a change holds from the next read on.
type NamedPoolRepository struct {
	database *database.Database
}

// NewNamedPoolRepository builds the repository; Options.Database is required.
func NewNamedPoolRepository(options *Options) (*NamedPoolRepository, error) {
	if options == nil || options.Database == nil {
		return nil, errors.New(errNoDatabaseOption)
	}
	return &NamedPoolRepository{database: options.Database}, nil
}

func (r *NamedPoolRepository) queries(ctx context.Context) *sqlc.Queries {
	return sqlc.New(r.database.Executor(ctx))
}

// Create inserts the pool; model.ErrConflict when the name is taken.
func (r *NamedPoolRepository) Create(ctx context.Context, pool *model.NamedPool) error {
	err := r.queries(ctx).InsertPool(ctx, sqlc.InsertPoolParams{
		ID: pool.ID, Name: pool.Name, Title: pool.Title, CreatedBy: pool.CreatedBy, CreatedAt: utc(pool.CreatedAt),
	})
	if err != nil {
		return mapError(err)
	}
	r.database.Touch(ctx, TableNamedPools)
	return nil
}

// Get returns the pool with the id, or model.ErrNotFound.
func (r *NamedPoolRepository) Get(ctx context.Context, id string) (*model.NamedPool, error) {
	row, err := r.queries(ctx).GetPool(ctx, id)
	if err != nil {
		return nil, mapError(err)
	}
	return toNamedPool(row), nil
}

// GetByName returns the pool with the name, or model.ErrNotFound.
func (r *NamedPoolRepository) GetByName(ctx context.Context, name string) (*model.NamedPool, error) {
	row, err := r.queries(ctx).GetPoolByName(ctx, name)
	if err != nil {
		return nil, mapError(err)
	}
	return toNamedPool(row), nil
}

// List returns the pools by name.
func (r *NamedPoolRepository) List(ctx context.Context) ([]model.NamedPool, error) {
	rows, err := r.queries(ctx).ListPools(ctx, maximumListedRows)
	if err != nil {
		return nil, mapError(err)
	}
	return toNamedPools(rows), nil
}

// SetTitle renames what the pool is called for people; model.ErrNotFound for no such pool.
func (r *NamedPoolRepository) SetTitle(ctx context.Context, id, title string) error {
	rows, err := r.queries(ctx).SetPoolTitle(ctx, sqlc.SetPoolTitleParams{ID: id, Title: title})
	if err != nil {
		return mapError(err)
	}
	if rows == 0 {
		return model.ErrNotFound
	}
	r.database.Touch(ctx, TableNamedPools)
	return nil
}

// Delete removes the pool with its members and authorizations; model.ErrNotFound for no such pool.
// Lease tokens of the pool keep its id, so that they are refused.
func (r *NamedPoolRepository) Delete(ctx context.Context, id string) error {
	rows, err := r.queries(ctx).DeletePool(ctx, id)
	if err != nil {
		return mapError(err)
	}
	if rows == 0 {
		return model.ErrNotFound
	}
	r.database.Touch(ctx, TableNamedPools, TablePoolAccounts, TableAPIKeyPools)
	return nil
}

// AddAccount puts the account into the pool; added false when it was in it already. model.ErrInvalid
// for no such pool.
func (r *NamedPoolRepository) AddAccount(ctx context.Context, member *model.PoolMember) (added bool, err error) {
	rows, err := r.queries(ctx).InsertPoolAccount(ctx, sqlc.InsertPoolAccountParams{
		PoolID: member.PoolID, AccountID: member.AccountID, CreatedBy: member.CreatedBy, CreatedAt: utc(member.CreatedAt),
	})
	return r.changed(ctx, TablePoolAccounts, rows, err)
}

// RemoveAccount takes the account out of the pool; removed false when it was not in it.
func (r *NamedPoolRepository) RemoveAccount(ctx context.Context, poolID, accountID string) (removed bool, err error) {
	rows, err := r.queries(ctx).DeletePoolAccount(ctx, sqlc.DeletePoolAccountParams{PoolID: poolID, AccountID: accountID})
	return r.changed(ctx, TablePoolAccounts, rows, err)
}

// ForgetAccount takes the account out of every pool.
func (r *NamedPoolRepository) ForgetAccount(ctx context.Context, accountID string) error {
	rows, err := r.queries(ctx).DeleteAccountFromPools(ctx, accountID)
	_, err = r.changed(ctx, TablePoolAccounts, rows, err)
	return err
}

// AccountsForKey returns the filing ids of the pool's accounts if the key may use the pool now (not
// revoked, not expired at now, its user active, authorized on it): an empty, never a nil map for a
// pool without any, model.ErrNotFound if it may not.
func (r *NamedPoolRepository) AccountsForKey(ctx context.Context, poolID, apiKeyID string, now time.Time) (map[string]bool, error) {
	rows, err := r.queries(ctx).ListPoolAccountsForKey(ctx, sqlc.ListPoolAccountsForKeyParams{PoolID: poolID, ApiKeyID: apiKeyID,
		Now: nullTime(&now)})
	return accountsOfAuthorized(rows, err)
}

// AccountsForLease is AccountsForKey for the lease token with the id: not revoked, in this pool, its
// user active and the pool open to them as OpenToUser says. Whether the lease has lapsed is not asked.
func (r *NamedPoolRepository) AccountsForLease(ctx context.Context, poolID, leaseID string) (map[string]bool, error) {
	rows, err := r.queries(ctx).ListPoolAccountsForLease(ctx, sqlc.ListPoolAccountsForLeaseParams{PoolID: poolID, LeaseID: leaseID})
	return accountsOfAuthorized(rows, err)
}

func accountsOfAuthorized(rows []sql.NullString, err error) (map[string]bool, error) {
	if err != nil {
		return nil, mapError(err)
	}
	if len(rows) == 0 {
		return nil, model.ErrNotFound
	}
	accounts := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.Valid {
			accounts[row.String] = true
		}
	}
	return accounts, nil
}

// Members returns every account of every pool.
func (r *NamedPoolRepository) Members(ctx context.Context) ([]model.PoolMember, error) {
	rows, err := r.queries(ctx).ListPoolAccounts(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	members := make([]model.PoolMember, 0, len(rows))
	for _, row := range rows {
		members = append(members, model.PoolMember{PoolID: row.PoolID, AccountID: row.AccountID, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt.UTC()})
	}
	return members, nil
}

// AddKey authorizes the key on the pool; added false when it was already. model.ErrInvalid for no
// such key or pool. That the key was made pooled is the caller's to check.
func (r *NamedPoolRepository) AddKey(ctx context.Context, key *model.PoolKey) (added bool, err error) {
	rows, err := r.queries(ctx).InsertAPIKeyPool(ctx, sqlc.InsertAPIKeyPoolParams{
		ApiKeyID: key.APIKeyID, PoolID: key.PoolID, CreatedBy: key.CreatedBy, CreatedAt: utc(key.CreatedAt),
	})
	return r.changed(ctx, TableAPIKeyPools, rows, err)
}

// RemoveKey withdraws the pool from the key; removed false when the key was not on it.
func (r *NamedPoolRepository) RemoveKey(ctx context.Context, poolID, apiKeyID string) (removed bool, err error) {
	rows, err := r.queries(ctx).DeleteAPIKeyPool(ctx, sqlc.DeleteAPIKeyPoolParams{ApiKeyID: apiKeyID, PoolID: poolID})
	return r.changed(ctx, TableAPIKeyPools, rows, err)
}

// OfKey returns the pools the key is authorized on, by name.
func (r *NamedPoolRepository) OfKey(ctx context.Context, apiKeyID string) ([]model.NamedPool, error) {
	rows, err := r.queries(ctx).ListPoolsOfAPIKey(ctx, apiKeyID)
	if err != nil {
		return nil, mapError(err)
	}
	return toNamedPools(rows), nil
}

// Keys returns every authorization of a key on a pool, of revoked keys too.
func (r *NamedPoolRepository) Keys(ctx context.Context) ([]model.PoolKey, error) {
	rows, err := r.queries(ctx).ListAPIKeyPools(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	keys := make([]model.PoolKey, 0, len(rows))
	for _, row := range rows {
		keys = append(keys, model.PoolKey{PoolID: row.PoolID, APIKeyID: row.ApiKeyID, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt.UTC()})
	}
	return keys, nil
}

// OpenToUser reports whether a lease of the user may use the pool: a key of the user that is not
// revoked and has the scope lease is authorized on it. An expired key counts.
func (r *NamedPoolRepository) OpenToUser(ctx context.Context, poolID, userID string) (bool, error) {
	n, err := r.queries(ctx).CountLeaseKeysOfUserOnPool(ctx, sqlc.CountLeaseKeysOfUserOnPoolParams{PoolID: poolID, UserID: userID})
	return n > 0, mapError(err)
}

// changed reports a write that touched rows of table to the change feed.
func (r *NamedPoolRepository) changed(ctx context.Context, table string, rows int64, err error) (bool, error) {
	if err != nil {
		return false, mapError(err)
	}
	if rows > 0 {
		r.database.Touch(ctx, table)
	}
	return rows > 0, nil
}

func toNamedPool(row sqlc.Pool) *model.NamedPool {
	return &model.NamedPool{ID: row.ID, Name: row.Name, Title: row.Title, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt.UTC()}
}

func toNamedPools(rows []sqlc.Pool) []model.NamedPool {
	pools := make([]model.NamedPool, 0, len(rows))
	for _, row := range rows {
		pools = append(pools, *toNamedPool(row))
	}
	return pools
}
