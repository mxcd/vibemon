// Package repository is vibemon serve's persistence (ARC-001): one repository per business object,
// every query a sqlc query that runs on SQLite and PostgreSQL alike (plan D3), on the engine's
// transaction when the context carries one. Driver errors become model errors here and nowhere
// else (DAT-004).
package repository

import (
	"database/sql"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
)

// The tables a write reports to the change feed; the live reads name the same.
const (
	TableUsers          = "users"
	TableAPIKeys        = "api_keys"
	TableAccountOwners  = "account_owners"
	TableAccountShares  = "account_shares"
	TableAuditLog       = "audit_log"
	TableNamedPools     = "pools"
	TablePoolAccounts   = "pool_accounts"
	TableAPIKeyPools    = "api_key_pools"
	maximumListedRows   = 1000
	errNoDatabaseOption = "repository: Options.Database is required"
)

// Options configures every repository: the database it reads and writes.
type Options struct {
	Database *database.Database
}

// mapError turns a driver error into the model's: no row, a unique key, a check, a not-null or a
// foreign key violation, and a row lock that was not to be had in time (busy: the same call may pass a
// moment later). Any other error stays as it is.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return model.ErrNotFound
	}
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) {
		switch postgresError.Code {
		case "23505":
			return errors.Join(model.ErrConflict, err)
		case "23514", "23502", "22P02", "23503":
			return errors.Join(model.ErrInvalid, err)
		case "55P03": // lock_not_available
			return errors.Join(model.ErrBusy, err)
		}
		return err
	}
	var sqliteError *sqlite.Error
	if errors.As(err, &sqliteError) {
		switch sqliteError.Code() {
		case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
			return errors.Join(model.ErrConflict, err)
		case sqlite3.SQLITE_CONSTRAINT_CHECK, sqlite3.SQLITE_CONSTRAINT_NOTNULL, sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY:
			return errors.Join(model.ErrInvalid, err)
		}
	}
	return err
}

func nullTime(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC().Truncate(time.Microsecond), Valid: true}
}

func timeOf(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	utc := t.Time.UTC()
	return &utc
}

func nullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

func millis(milliseconds int64) time.Duration { return time.Duration(milliseconds) * time.Millisecond }
