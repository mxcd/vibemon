package authorization

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/govengers/auth"
	authz "github.com/govengers/auth/authorization"

	"github.com/mxcd/vibemon/internal/model"
)

func TestChecks(t *testing.T) {
	user := uuid.New()
	session := func(admin bool) *auth.Identity {
		identity := &auth.Identity{Provider: "sso", Subject: "s", UserID: user, Active: true, Permissions: Permissions(model.AllScopes)}
		if admin {
			identity.Roles = []string{auth.RoleAdmin}
		}
		return identity
	}
	key := func(admin bool, scopes ...model.Scope) *auth.Identity {
		identity := &auth.Identity{Provider: "apikey", Subject: "k", UserID: user, Active: true, Permissions: Permissions(scopes)}
		if admin {
			identity.Roles = []string{auth.RoleAdmin}
		}
		return identity
	}
	identities := map[string]*auth.Identity{
		"anonymous":       nil,
		"session":         session(false),
		"admin session":   session(true),
		"read key":        key(false, model.ScopeRead),
		"write key":       key(false, model.ScopeWrite),
		"inference key":   key(false, model.ScopeInference),
		"admin write key": key(true, model.ScopeWrite),
		"inactive session": func() *auth.Identity {
			identity := session(true)
			identity.Active = false
			return identity
		}(),
	}
	checks := map[string]authz.Check{
		"read": CanRead(), "write": CanWrite(), "infer": CanInfer(), "keys": CanManageKeys(), "administer": CanAdminister(),
	}
	allowed := map[string]map[string]bool{
		"anonymous":        {},
		"session":          {"read": true, "write": true, "infer": true, "keys": true},
		"admin session":    {"read": true, "write": true, "infer": true, "keys": true, "administer": true},
		"read key":         {"read": true},
		"write key":        {"read": true, "write": true},
		"inference key":    {"infer": true},
		"admin write key":  {"read": true, "write": true, "administer": true},
		"inactive session": {},
	}
	for identityName, identity := range identities {
		ctx := context.Background()
		if identity != nil {
			ctx = auth.WithIdentity(ctx, identity)
		}
		for checkName, check := range checks {
			if got, want := check(ctx) == nil, allowed[identityName][checkName]; got != want {
				t.Errorf("%s / %s: allowed %v, want %v", identityName, checkName, got, want)
			}
		}
	}
}
