// Package actor reads who acts from the request's identity (AUTH-006): the user, whether they are an
// admin, and the API key they act through, if any.
package actor

import (
	"context"
	"slices"

	"github.com/google/uuid"
	"github.com/govengers/auth"
)

// APIKeyProvider is the provider of an API key's identity (govengers/auth's apikey).
const APIKeyProvider = "apikey"

// Actor is the user a request acts as.
type Actor struct {
	UserID string
	Admin  bool
	// KeyID is the API key the request came with; empty for a browser session.
	KeyID string
}

// From returns the actor of ctx's identity; false without an identity or a user behind it.
func From(ctx context.Context) (Actor, bool) {
	identity := auth.IdentityFrom(ctx)
	if identity == nil || identity.UserID == uuid.Nil {
		return Actor{}, false
	}
	acting := Actor{UserID: identity.UserID.String(), Admin: slices.Contains(identity.Roles, auth.RoleAdmin)}
	if identity.Provider == APIKeyProvider {
		acting.KeyID = identity.Subject
	}
	return acting, true
}

// WithUser puts an identity of the user into ctx, for work a user starts outside a request (tests,
// the provisioning of a login).
func WithUser(ctx context.Context, userID string, admin bool) context.Context {
	identity := &auth.Identity{Provider: "vibemon", Subject: userID, UserID: uuid.MustParse(userID), Active: true}
	if admin {
		identity.Roles = []string{auth.RoleAdmin}
	}
	return auth.WithIdentity(ctx, identity)
}
