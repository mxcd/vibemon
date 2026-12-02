package repository

import (
	"context"
	"errors"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository/internal/sqlc"
)

// AuditRepository keeps the audit log: one row per mutation, written in the mutation's own
// transaction (INT-001).
type AuditRepository struct {
	database *database.Database
}

// NewAuditRepository builds the repository; Options.Database is required.
func NewAuditRepository(options *Options) (*AuditRepository, error) {
	if options == nil || options.Database == nil {
		return nil, errors.New(errNoDatabaseOption)
	}
	return &AuditRepository{database: options.Database}, nil
}

func (r *AuditRepository) queries(ctx context.Context) *sqlc.Queries {
	return sqlc.New(r.database.Executor(ctx))
}

// Write inserts the entry.
func (r *AuditRepository) Write(ctx context.Context, entry *model.AuditEntry) error {
	err := r.queries(ctx).InsertAuditEntry(ctx, sqlc.InsertAuditEntryParams{
		ID: entry.ID, At: entry.At, UserID: nullString(entry.UserID), Actor: entry.Actor, RealActor: entry.RealActor,
		Action: entry.Action, Parameters: entry.Parameters, Status: int64(entry.Status), RequestID: entry.RequestID,
		DurationMs: entry.Duration.Milliseconds(), Summary: entry.Summary,
	})
	if err != nil {
		return mapError(err)
	}
	r.database.Touch(ctx, TableAuditLog)
	return nil
}

// List returns the newest entries, of one user when userID is set, at most a thousand.
func (r *AuditRepository) List(ctx context.Context, userID string) ([]model.AuditEntry, error) {
	var rows []sqlc.AuditLog
	var err error
	if userID == "" {
		rows, err = r.queries(ctx).ListAuditEntries(ctx, maximumListedRows)
	} else {
		rows, err = r.queries(ctx).ListAuditEntriesOfUser(ctx, sqlc.ListAuditEntriesOfUserParams{UserID: nullString(userID), PageLimit: maximumListedRows})
	}
	if err != nil {
		return nil, mapError(err)
	}
	entries := make([]model.AuditEntry, 0, len(rows))
	for _, row := range rows {
		entries = append(entries, model.AuditEntry{
			ID: row.ID, At: row.At.UTC(), UserID: row.UserID.String, Actor: row.Actor, RealActor: row.RealActor,
			Action: row.Action, Parameters: row.Parameters, Status: int(row.Status), RequestID: row.RequestID,
			Duration: millis(row.DurationMs), Summary: row.Summary,
		})
	}
	return entries, nil
}
