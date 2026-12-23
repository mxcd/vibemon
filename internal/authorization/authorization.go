// Package authorization holds vibemon serve's checks, composed from govengers/auth's primitives
// (All, Any, Not) over the identity in the context (plan D7). A browser session holds every scope;
// an API key holds the scopes it was issued with, write including read.
package authorization

import (
	"context"

	"github.com/govengers/auth"
	authz "github.com/govengers/auth/authorization"

	"github.com/mxcd/vibemon/internal/actor"
	"github.com/mxcd/vibemon/internal/model"
)

// The permissions the scopes stand for.
const (
	ResourceVibemon   = "vibemon"
	ResourceInference = "inference"
	ResourceLease     = "lease"
)

// Permissions are what the scopes grant: read is vibemon:read, write vibemon:write (which includes
// read), inference inference:write, lease lease:write.
func Permissions(scopes []model.Scope) []auth.Permission {
	var permissions []auth.Permission
	for _, scope := range scopes {
		switch scope {
		case model.ScopeRead:
			permissions = append(permissions, auth.Permission{Resource: ResourceVibemon, Access: auth.AccessRead})
		case model.ScopeWrite:
			permissions = append(permissions, auth.Permission{Resource: ResourceVibemon, Access: auth.AccessWrite})
		case model.ScopeInference:
			permissions = append(permissions, auth.Permission{Resource: ResourceInference, Access: auth.AccessWrite})
		case model.ScopeLease:
			permissions = append(permissions, auth.Permission{Resource: ResourceLease, Access: auth.AccessWrite})
		}
	}
	return permissions
}

// IsAPIKey passes an identity that came with an API key.
func IsAPIKey() authz.Check {
	return func(ctx context.Context) error {
		if identity := auth.IdentityFrom(ctx); identity != nil && identity.Provider == actor.APIKeyProvider {
			return nil
		}
		return &auth.Error{Kind: auth.ErrForbidden, Code: "forbidden", Reason: "not an API key"}
	}
}

// CanRead passes a user who may read the pool's state: sessions, usage, history, accounts.
func CanRead() authz.Check {
	return authz.All(authz.IsUser(), authz.HasPermission(ResourceVibemon, auth.AccessRead))
}

// CanWrite passes a user who may change settings, accounts and shares.
func CanWrite() authz.Check {
	return authz.All(authz.IsUser(), authz.HasPermission(ResourceVibemon, auth.AccessWrite))
}

// CanInfer passes a user who may send model requests through the pool.
func CanInfer() authz.Check {
	return authz.All(authz.IsUser(), authz.HasPermission(ResourceInference, auth.AccessWrite))
}

// CanLease passes a user who may mint, extend and revoke lease tokens and read their usage.
func CanLease() authz.Check {
	return authz.All(authz.IsUser(), authz.HasPermission(ResourceLease, auth.AccessWrite))
}

// CanExtendLease passes an API key that may lease: whether a lease may be extended depends on the key,
// and a browser session has none.
func CanExtendLease() authz.Check {
	return authz.All(IsAPIKey(), CanLease())
}

// CanListPools passes a user who may lease or send model requests: both have to know the named pools
// they may use.
func CanListPools() authz.Check {
	return authz.All(authz.IsUser(), authz.Any(authz.HasPermission(ResourceLease, auth.AccessWrite),
		authz.HasPermission(ResourceInference, auth.AccessWrite)))
}

// CanManageKeys passes a signed-in user, never an API key: a key cannot mint, list or revoke keys,
// so it can never make a wider one.
func CanManageKeys() authz.Check {
	return authz.All(authz.IsUser(), authz.Not(IsAPIKey()))
}

// CanManageNamedPools passes an admin in a browser session: the named pools decide what a key reaches,
// so no key changes them.
func CanManageNamedPools() authz.Check {
	return authz.All(CanManageKeys(), CanAdminister())
}

// CanAdminister passes an admin who may write: pool settings and users.
func CanAdminister() authz.Check {
	return authz.All(authz.IsAdmin(), CanWrite())
}
