// Package service is vibemon serve's business logic (ARC-001): who may see and do what with the
// users, their API keys, the pool's accounts and their shares. Services take the acting user from
// the context (AUTH-006) and know nothing of HTTP.
package service

import (
	"context"
	"errors"
	"time"

	"github.com/mxcd/vibemon/internal/actor"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
)

// UnitOfWork runs operation in one transaction, or inside the one ctx carries already (the
// livewire engine's); *database.Database is the one main passes.
type UnitOfWork interface {
	InTransaction(ctx context.Context, operation func(ctx context.Context) error) error
	BeforeCommit(ctx context.Context, work func() error) error
	OnRollback(ctx context.Context, work func())
	Exclusive(ctx context.Context, operation func(ctx context.Context) error) error
}

// Clock is the time a service records; tests pass a fixed one.
type Clock func() time.Time

func systemClock() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

func clockOr(clock Clock) Clock {
	if clock == nil {
		return systemClock
	}
	return clock
}

// acting is the actor of ctx, or model.ErrForbidden when no user acts.
func acting(ctx context.Context) (actor.Actor, error) {
	who, ok := actor.From(ctx)
	if !ok {
		return actor.Actor{}, model.ErrForbidden
	}
	return who, nil
}

// writableBy decides whether the acting user may write a credential into the existing account key:
// its owner may, an admin may write the admins' own (ownerless) accounts, and nobody writes into an
// account another user owns, admins included (review round 2, B): an admin is told whose it is.
func writableBy(ctx context.Context, accounts *repository.AccountRepository, users *repository.UserRepository, who actor.Actor, key string) error {
	owner, err := accounts.Owner(ctx, key)
	switch {
	case errors.Is(err, model.ErrNotFound):
		if !who.Admin {
			return notYours // the admins' account
		}
		return nil
	case err != nil:
		return err
	case owner.UserID == who.UserID:
		return nil
	case !who.Admin:
		return notYours
	}
	name := "another user"
	if user, err := users.Get(ctx, owner.UserID); err == nil {
		name = displayOf(user)
	}
	return model.Invalid("that account belongs to " + name + ": remove it first, or leave it to them")
}

// notYours is a user's refusal for an existing account of another user or of the admins: it says
// why without naming whose it is (review round 3, finding 5).
var notYours = model.Invalid("an account of that email or name exists and is not yours: ask an admin")

// claimFresh makes the user the owner of a key the vault does not hold. Every row of that key, an
// owner or a share, outlived its account (the vault forgot it outside the dashboard) and is dropped
// first, so none of them reaches the next account under that key (review rounds 2 and 3, D and 2).
// The caller holds vault.lock and runs it before the vault is written. Both happen in one transaction,
// committed when it returns (on SQLite it joins the mutation's), so that the database's fence covers
// them: a process that is not active any more takes nobody's account.
func claimFresh(ctx context.Context, unitOfWork UnitOfWork, accounts *repository.AccountRepository, key, userID string, at time.Time) error {
	return unitOfWork.InTransaction(ctx, func(ctx context.Context) error {
		if err := accounts.Forget(ctx, key); err != nil {
			return err
		}
		claimed, err := accounts.Claim(ctx, key, userID, at)
		if err == nil && !claimed {
			err = errors.New("the account's owner could not be recorded")
		}
		return err
	})
}
