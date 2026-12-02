// Package service is vibemon serve's business logic (ARC-001): who may see and do what with the
// users, their API keys, the pool's accounts and their shares. Services take the acting user from
// the context (AUTH-006) and know nothing of HTTP.
package service

import (
	"context"
	"time"

	"github.com/mxcd/vibemon/internal/actor"
	"github.com/mxcd/vibemon/internal/model"
)

// UnitOfWork runs operation in one transaction, or inside the one ctx carries already (the
// livewire engine's); *database.Database is the one main passes.
type UnitOfWork interface {
	InTransaction(ctx context.Context, operation func(ctx context.Context) error) error
	AfterCommit(ctx context.Context, work func())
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
