package repository

import (
	"context"
	"errors"
	"time"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository/internal/sqlc"
)

// UserRepository keeps the users.
type UserRepository struct {
	database *database.Database
}

// NewUserRepository builds the repository; Options.Database is required.
func NewUserRepository(options *Options) (*UserRepository, error) {
	if options == nil || options.Database == nil {
		return nil, errors.New(errNoDatabaseOption)
	}
	return &UserRepository{database: options.Database}, nil
}

func (r *UserRepository) queries(ctx context.Context) *sqlc.Queries {
	return sqlc.New(r.database.Executor(ctx))
}

// Get returns the user with the id, or model.ErrNotFound.
func (r *UserRepository) Get(ctx context.Context, id string) (*model.User, error) {
	row, err := r.queries(ctx).GetUser(ctx, id)
	if err != nil {
		return nil, mapError(err)
	}
	return toUser(row), nil
}

// GetBySubject returns the user the IdP names, or model.ErrNotFound.
func (r *UserRepository) GetBySubject(ctx context.Context, issuer, subject string) (*model.User, error) {
	row, err := r.queries(ctx).GetUserBySubject(ctx, sqlc.GetUserBySubjectParams{Issuer: issuer, Subject: subject})
	if err != nil {
		return nil, mapError(err)
	}
	return toUser(row), nil
}

// Create inserts the user as it is given.
func (r *UserRepository) Create(ctx context.Context, user *model.User) error {
	err := r.queries(ctx).InsertUser(ctx, sqlc.InsertUserParams{
		ID: user.ID, Issuer: user.Issuer, Subject: user.Subject, Email: user.Email, Name: user.Name,
		Role: string(user.Role), Active: user.Active, CreatedAt: user.CreatedAt, UpdatedAt: user.UpdatedAt,
		LastLoginAt: nullTime(user.LastLoginAt),
	})
	if err != nil {
		return mapError(err)
	}
	r.database.Touch(ctx, TableUsers)
	return nil
}

// RecordLogin stores what a login said about the user: email, name and when; never the role, which
// an admin may be changing at the same moment (review round 2, L).
func (r *UserRepository) RecordLogin(ctx context.Context, user *model.User) error {
	err := r.queries(ctx).UpdateUserLogin(ctx, sqlc.UpdateUserLoginParams{
		ID: user.ID, Email: user.Email, Name: user.Name, LastLoginAt: nullTime(user.LastLoginAt), UpdatedAt: user.UpdatedAt,
	})
	if err != nil {
		return mapError(err)
	}
	r.database.Touch(ctx, TableUsers)
	return nil
}

// List returns every user, by email, at most a thousand.
func (r *UserRepository) List(ctx context.Context) ([]model.User, error) {
	rows, err := r.queries(ctx).ListUsers(ctx, maximumListedRows)
	if err != nil {
		return nil, mapError(err)
	}
	users := make([]model.User, 0, len(rows))
	for _, row := range rows {
		users = append(users, *toUser(row))
	}
	return users, nil
}

// SetRole changes a user's role; model.ErrNotFound when there is no such user.
func (r *UserRepository) SetRole(ctx context.Context, id string, role model.Role, at time.Time) error {
	changed, err := r.queries(ctx).SetUserRole(ctx, sqlc.SetUserRoleParams{ID: id, Role: string(role), UpdatedAt: at})
	return r.changed(ctx, changed, err)
}

// SetActive turns a user on or off; model.ErrNotFound when there is no such user.
func (r *UserRepository) SetActive(ctx context.Context, id string, active bool, at time.Time) error {
	changed, err := r.queries(ctx).SetUserActive(ctx, sqlc.SetUserActiveParams{ID: id, Active: active, UpdatedAt: at})
	return r.changed(ctx, changed, err)
}

// LockAdmins takes the row locks of every admin for the rest of the transaction (review round 1,
// finding 22): on PostgreSQL two demotions at once then count one after the other; SQLite's write
// transactions are serialized already.
func (r *UserRepository) LockAdmins(ctx context.Context) error {
	return mapError(sqlc.New(r.database.Executor(ctx)).LockAdmins(ctx))
}

// CountActiveAdmins counts the admins who can still sign in.
func (r *UserRepository) CountActiveAdmins(ctx context.Context) (int, error) {
	count, err := r.queries(ctx).CountActiveAdmins(ctx)
	return int(count), mapError(err)
}

func (r *UserRepository) changed(ctx context.Context, rows int64, err error) error {
	if err != nil {
		return mapError(err)
	}
	if rows == 0 {
		return model.ErrNotFound
	}
	r.database.Touch(ctx, TableUsers)
	return nil
}

func toUser(row sqlc.User) *model.User {
	return &model.User{
		ID: row.ID, Issuer: row.Issuer, Subject: row.Subject, Email: row.Email, Name: row.Name,
		Role: model.Role(row.Role), Active: row.Active, CreatedAt: row.CreatedAt.UTC(), UpdatedAt: row.UpdatedAt.UTC(),
		LastLoginAt: timeOf(row.LastLoginAt),
	}
}
