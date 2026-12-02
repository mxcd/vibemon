package repository

import (
	"context"
	"errors"
	"time"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository/internal/sqlc"
)

// AccountRepository keeps who owns which account of the vault and who it is shared with. The
// credentials themselves stay in the vault (plan D8).
type AccountRepository struct {
	database *database.Database
}

// NewAccountRepository builds the repository; Options.Database is required.
func NewAccountRepository(options *Options) (*AccountRepository, error) {
	if options == nil || options.Database == nil {
		return nil, errors.New(errNoDatabaseOption)
	}
	return &AccountRepository{database: options.Database}, nil
}

func (r *AccountRepository) queries(ctx context.Context) *sqlc.Queries {
	return sqlc.New(r.database.Executor(ctx))
}

// Claim makes the user the account's owner unless it has one; claimed false when it had.
func (r *AccountRepository) Claim(ctx context.Context, accountKey, userID string, at time.Time) (claimed bool, err error) {
	rows, err := r.queries(ctx).ClaimAccount(ctx, sqlc.ClaimAccountParams{AccountKey: accountKey, UserID: userID, CreatedAt: at})
	if err != nil {
		return false, mapError(err)
	}
	if rows > 0 {
		r.database.Touch(ctx, TableAccountOwners)
	}
	return rows > 0, nil
}

// Owner returns the account's owner row, or model.ErrNotFound for an account of the admins.
func (r *AccountRepository) Owner(ctx context.Context, accountKey string) (*model.AccountOwner, error) {
	row, err := r.queries(ctx).GetAccountOwner(ctx, accountKey)
	if err != nil {
		return nil, mapError(err)
	}
	return &model.AccountOwner{AccountKey: row.AccountKey, UserID: row.UserID, CreatedAt: row.CreatedAt.UTC()}, nil
}

// Owners returns every owner row.
func (r *AccountRepository) Owners(ctx context.Context) ([]model.AccountOwner, error) {
	rows, err := r.queries(ctx).ListAccountOwners(ctx, maximumListedRows)
	if err != nil {
		return nil, mapError(err)
	}
	owners := make([]model.AccountOwner, 0, len(rows))
	for _, row := range rows {
		owners = append(owners, model.AccountOwner{AccountKey: row.AccountKey, UserID: row.UserID, CreatedAt: row.CreatedAt.UTC()})
	}
	return owners, nil
}

// Forget drops the account's owner and every share of it, in one transaction.
func (r *AccountRepository) Forget(ctx context.Context, accountKey string) error {
	return r.database.InTransaction(ctx, func(ctx context.Context) error {
		q := r.queries(ctx)
		if err := q.DeleteSharesOfAccount(ctx, accountKey); err != nil {
			return mapError(err)
		}
		if err := q.DeleteAccountOwner(ctx, accountKey); err != nil {
			return mapError(err)
		}
		r.database.Touch(ctx, TableAccountOwners, TableAccountShares)
		return nil
	})
}

// Share lets the user use the account; shared false when it was shared with them already.
func (r *AccountRepository) Share(ctx context.Context, share *model.AccountShare) (shared bool, err error) {
	rows, err := r.queries(ctx).InsertShare(ctx, sqlc.InsertShareParams{
		AccountKey: share.AccountKey, UserID: share.UserID, CreatedBy: share.CreatedBy, CreatedAt: share.CreatedAt,
	})
	if err != nil {
		return false, mapError(err)
	}
	if rows > 0 {
		r.database.Touch(ctx, TableAccountShares)
	}
	return rows > 0, nil
}

// Unshare takes the account from the user; model.ErrNotFound when it was not shared with them.
func (r *AccountRepository) Unshare(ctx context.Context, accountKey, userID string) error {
	rows, err := r.queries(ctx).DeleteShare(ctx, sqlc.DeleteShareParams{AccountKey: accountKey, UserID: userID})
	if err != nil {
		return mapError(err)
	}
	if rows == 0 {
		return model.ErrNotFound
	}
	r.database.Touch(ctx, TableAccountShares)
	return nil
}

// Shares returns every share.
func (r *AccountRepository) Shares(ctx context.Context) ([]model.AccountShare, error) {
	rows, err := r.queries(ctx).ListShares(ctx, maximumListedRows)
	if err != nil {
		return nil, mapError(err)
	}
	shares := make([]model.AccountShare, 0, len(rows))
	for _, row := range rows {
		shares = append(shares, model.AccountShare{AccountKey: row.AccountKey, UserID: row.UserID, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt.UTC()})
	}
	return shares, nil
}
