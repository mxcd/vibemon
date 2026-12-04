package repository

import (
	"context"
	"errors"
	"time"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository/internal/sqlc"
)

// TableLeaseTokens is the lease tokens' table. A write of a token is reported to the change feed; a
// write of usage is not, since no live read shows it.
const TableLeaseTokens = "lease_tokens"

// LeaseRepository keeps the lease tokens, the secret as its hash only, and their usage.
type LeaseRepository struct {
	database *database.Database
}

// NewLeaseRepository builds the repository; Options.Database is required.
func NewLeaseRepository(options *Options) (*LeaseRepository, error) {
	if options == nil || options.Database == nil {
		return nil, errors.New(errNoDatabaseOption)
	}
	return &LeaseRepository{database: options.Database}, nil
}

func (r *LeaseRepository) queries(ctx context.Context) *sqlc.Queries {
	return sqlc.New(r.database.Executor(ctx))
}

func utc(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

// Create inserts the token.
func (r *LeaseRepository) Create(ctx context.Context, token *model.LeaseToken) error {
	err := r.queries(ctx).InsertLeaseToken(ctx, sqlc.InsertLeaseTokenParams{ID: token.ID, UserID: token.UserID, Label: token.Label,
		SecretHash: token.SecretHash, CreatedAt: utc(token.CreatedAt), LeaseUntil: utc(token.LeaseUntil)})
	if err != nil {
		return mapError(err)
	}
	r.database.Touch(ctx, TableLeaseTokens)
	return nil
}

// Get returns the token with the id, or model.ErrNotFound.
func (r *LeaseRepository) Get(ctx context.Context, id string) (*model.LeaseToken, error) {
	row, err := r.queries(ctx).GetLeaseToken(ctx, id)
	if err != nil {
		return nil, mapError(err)
	}
	return toLeaseToken(row), nil
}

// CountLive is how many of the user's tokens are not revoked and have a lease that runs at now.
func (r *LeaseRepository) CountLive(ctx context.Context, userID string, now time.Time) (int, error) {
	n, err := r.queries(ctx).CountLiveLeaseTokensOfUser(ctx, sqlc.CountLiveLeaseTokensOfUserParams{UserID: userID, Now: utc(now)})
	return int(n), mapError(err)
}

// Extend sets the lease of the user's token that is not revoked; model.ErrNotFound when the user has
// no such token.
func (r *LeaseRepository) Extend(ctx context.Context, userID, id string, until time.Time) error {
	rows, err := r.queries(ctx).ExtendLeaseToken(ctx, sqlc.ExtendLeaseTokenParams{ID: id, UserID: userID, LeaseUntil: utc(until)})
	if err != nil {
		return mapError(err)
	}
	if rows == 0 {
		return model.ErrNotFound
	}
	r.database.Touch(ctx, TableLeaseTokens)
	return nil
}

// Revoke revokes the user's token and ends its lease at the time when it ran later; model.ErrNotFound
// when the user has no such token that is not revoked already.
func (r *LeaseRepository) Revoke(ctx context.Context, userID, id string, at time.Time) error {
	rows, err := r.queries(ctx).RevokeLeaseToken(ctx, sqlc.RevokeLeaseTokenParams{ID: id, UserID: userID, RevokedAt: nullTime(&at)})
	if err != nil {
		return mapError(err)
	}
	if rows == 0 {
		return model.ErrNotFound
	}
	r.database.Touch(ctx, TableLeaseTokens)
	return nil
}

// OfLabel returns the user's tokens with the label and their usage lines as written, by token.
func (r *LeaseRepository) OfLabel(ctx context.Context, userID, label string) ([]model.LeaseToken, map[string][]model.LeaseUsageLine, error) {
	queries := r.queries(ctx)
	rows, err := queries.ListLeaseTokensOfLabel(ctx, sqlc.ListLeaseTokensOfLabelParams{UserID: userID, Label: label})
	if err != nil {
		return nil, nil, mapError(err)
	}
	tokens := make([]model.LeaseToken, 0, len(rows))
	for _, row := range rows {
		tokens = append(tokens, *toLeaseToken(row))
	}
	usage, err := queries.ListLeaseUsageOfLabel(ctx, sqlc.ListLeaseUsageOfLabelParams{UserID: userID, Label: label})
	if err != nil {
		return nil, nil, mapError(err)
	}
	lines := map[string][]model.LeaseUsageLine{}
	for _, u := range usage {
		lines[u.TokenID] = append(lines[u.TokenID], model.LeaseUsageLine{Model: u.Model, Kind: u.Kind, Billing: u.Billing,
			Tokens: u.Tokens, CostMicroUSD: u.CostMicroUsd, Unpriced: u.Unpriced})
	}
	return tokens, lines, nil
}

// AddUsage adds the proxy's usage to what is written, in one transaction: the lines to their
// token's, model's, kind's and billing's totals, the unmetered requests to their token's.
func (r *LeaseRepository) AddUsage(ctx context.Context, usage []model.LeaseUsage) error {
	return r.database.InTransaction(ctx, func(ctx context.Context) error {
		queries := r.queries(ctx)
		for _, u := range usage {
			for _, l := range u.Lines {
				if err := queries.AddLeaseUsage(ctx, sqlc.AddLeaseUsageParams{TokenID: u.TokenID, Model: l.Model, Kind: l.Kind,
					Billing: l.Billing, Tokens: l.Tokens, CostMicroUsd: l.CostMicroUSD, Unpriced: l.Unpriced}); err != nil {
					return mapError(err)
				}
			}
			if u.Unmetered > 0 {
				if err := queries.AddLeaseUnmetered(ctx, sqlc.AddLeaseUnmeteredParams{ID: u.TokenID, Unmetered: u.Unmetered}); err != nil {
					return mapError(err)
				}
			}
		}
		return nil
	})
}

// DeleteBefore deletes the tokens whose lease ran out before before, with their usage, and answers
// how many tokens.
func (r *LeaseRepository) DeleteBefore(ctx context.Context, before time.Time) (int, error) {
	var deleted int64
	err := r.database.InTransaction(ctx, func(ctx context.Context) error {
		queries := r.queries(ctx)
		var err error
		if deleted, err = queries.DeleteLeaseTokensBefore(ctx, utc(before)); err != nil {
			return mapError(err)
		}
		_, err = queries.DeleteOrphanLeaseUsage(ctx)
		return mapError(err)
	})
	if err == nil && deleted > 0 {
		r.database.Touch(ctx, TableLeaseTokens)
	}
	return int(deleted), err
}

func toLeaseToken(row sqlc.LeaseToken) *model.LeaseToken {
	return &model.LeaseToken{ID: row.ID, UserID: row.UserID, Label: row.Label, SecretHash: row.SecretHash,
		CreatedAt: row.CreatedAt.UTC(), LeaseUntil: row.LeaseUntil.UTC(), RevokedAt: timeOf(row.RevokedAt), Unmetered: row.Unmetered}
}
