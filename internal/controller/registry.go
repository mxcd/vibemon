// Package controller is vibemon serve's transport layer (ARC-001): the livewire registry, whose
// declarations turn REST, the socket and the generated client into service calls. Every
// declaration carries its static check (internal/authorization); data-dependent rules (who owns
// which account) live in the services.
package controller

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/govengers/auth"
	"github.com/govengers/livewire"

	"github.com/mxcd/vibemon/internal/actor"
	"github.com/mxcd/vibemon/internal/api"
	"github.com/mxcd/vibemon/internal/authorization"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
	"github.com/mxcd/vibemon/internal/service"
)

// BasePath is the prefix of every route of the API.
const BasePath = "/api/v1"

// TablePool is the virtual table the engine's state changes under: the monitor's polls and the
// proxy's runs publish it to the change feed (plan D4).
const TablePool = "pool"

// RegistryOptions configures the registry; the services are required, Observer and StartUnit are
// the engine's outcome and unit hooks.
type RegistryOptions struct {
	UserService   *service.UserService
	APIKeyService *service.APIKeyService
	PoolService   *service.PoolService
	AuditService  *service.AuditService
	LeaseService  *service.LeaseService
	// NamedPoolService keeps the named pools.
	NamedPoolService *service.NamedPoolService
	Observer         livewire.Observer
	StartUnit        livewire.UnitStarter
}

// NewRegistry declares the API.
func NewRegistry(options *RegistryOptions) (*livewire.Registry, error) {
	if options == nil || options.UserService == nil || options.APIKeyService == nil || options.PoolService == nil || options.AuditService == nil ||
		options.LeaseService == nil || options.NamedPoolService == nil {
		return nil, errors.New("controller: RegistryOptions needs every service")
	}
	return newRegistry(&controllers{users: options.UserService, keys: options.APIKeyService, pool: options.PoolService,
		audit: options.AuditService, leases: options.LeaseService,
		named: options.NamedPoolService}, options.Observer, options.StartUnit)
}

// Contract is the registry without services, for the generator (cmd/generate): it describes every
// declaration, and none of its handlers may run.
func Contract() (*livewire.Registry, error) { return newRegistry(&controllers{}, nil, nil) }

type controllers struct {
	users  *service.UserService
	keys   *service.APIKeyService
	pool   *service.PoolService
	audit  *service.AuditService
	leases *service.LeaseService
	named  *service.NamedPoolService
}

func newRegistry(c *controllers, observer livewire.Observer, startUnit livewire.UnitStarter) (*livewire.Registry, error) {
	registry, err := livewire.NewRegistry(&livewire.RegistryOptions{BasePath: BasePath, Observer: observer, StartUnit: startUnit})
	if err != nil {
		return nil, err
	}
	poolTables := []string{TablePool, repository.TableAccountOwners, repository.TableAccountShares, repository.TableUsers,
		repository.TableNamedPools, repository.TablePoolAccounts}
	namedPoolTables := []string{TablePool, repository.TableNamedPools, repository.TablePoolAccounts, repository.TableAPIKeyPools,
		repository.TableAPIKeys, repository.TableUsers}
	return registry, registry.Add(
		livewire.NewObject("me", "/me", &livewire.ObjectOptions[api.MeItem, livewire.NoParameters]{
			Description: "The signed-in user, or the user of the API key, with the scopes it acts with.",
			Tables:      []string{repository.TableUsers}, Read: authorization.CanRead(), Load: c.me,
		}),
		livewire.NewObject("overview", "/overview", &livewire.ObjectOptions[api.OverviewItem, livewire.NoParameters]{
			Description: "The accounts the caller may use with their usage, owners and shares; the runs on them; the order lists.",
			Tables:      poolTables, Read: authorization.CanRead(), Load: c.overview,
		}),
		livewire.NewObject("rundown", "/rundown", &livewire.ObjectOptions[api.RundownItem, api.RundownParameters]{
			Description: "Each limit of the caller's accounts over a range: the charts' lines, ticks, reserve and schedule.",
			Tables:      poolTables, Read: authorization.CanRead(), Load: c.rundown,
		}),
		livewire.NewList("users", "/users", &livewire.ListOptions[api.UserItem, livewire.NoParameters]{
			Description: "Every user, for sharing an account and for the admins' user list.",
			Tables:      []string{repository.TableUsers}, Read: authorization.CanRead(), Load: c.listUsers,
		}),
		livewire.NewList("apiKeys", "/keys", &livewire.ListOptions[api.KeyItem, livewire.NoParameters]{
			Description: "The caller's API keys, revoked and expired ones included; never a secret.",
			Tables:      []string{repository.TableAPIKeys, repository.TableAPIKeyPools, repository.TableNamedPools}, Read: authorization.CanManageKeys(), Load: c.listKeys,
		}),
		livewire.NewList("auditLog", "/audit", &livewire.ListOptions[api.AuditItem, livewire.NoParameters]{
			Description: "The newest audit entries: every entry for an admin, the caller's own otherwise.",
			Tables:      []string{repository.TableAuditLog}, Read: authorization.CanRead(), Load: c.listAudit,
		}),
		livewire.NewMutation("addAccount", http.MethodPost, "/accounts", &livewire.MutationOptions[livewire.NoParameters, api.AddAccountRequest, api.AccountItem]{
			Description: "Adds an account to the pool, owned by the caller: a Claude login or setup-token, a ChatGPT login, or an API key.",
			Check:       authorization.CanWrite(), Status: http.StatusCreated, Handle: c.addAccount,
		}),
		livewire.NewMutation("removeAccount", http.MethodDelete, "/accounts/{id}", &livewire.MutationOptions[api.AccountParameters, livewire.NoBody, livewire.NoContent]{
			Description: "Forgets an account the caller owns (an admin: any), with its shares.",
			Check:       authorization.CanWrite(), Handle: c.removeAccount,
		}),
		livewire.NewMutation("setReserve", http.MethodPut, "/accounts/{id}/reserve", &livewire.MutationOptions[api.AccountParameters, api.ReserveRequest, livewire.NoContent]{
			Description: "Keeps a percent of every window of an account out of the pool; 0 removes it. Admins only.",
			Check:       authorization.CanAdminister(), Handle: c.setReserve,
		}),
		livewire.NewMutation("shareAccount", http.MethodPost, "/accounts/{id}/shares", &livewire.MutationOptions[api.AccountParameters, api.ShareRequest, livewire.NoContent]{
			Description: "Lets a user send model requests with an account the caller owns.",
			Check:       authorization.CanWrite(), Handle: c.share,
		}),
		livewire.NewMutation("unshareAccount", http.MethodDelete, "/accounts/{id}/shares/{userId}", &livewire.MutationOptions[api.ShareParameters, livewire.NoBody, livewire.NoContent]{
			Description: "Takes an account the caller owns from a user.",
			Check:       authorization.CanWrite(), Handle: c.unshare,
		}),
		livewire.NewMutation("setOrder", http.MethodPut, "/order/{kind}", &livewire.MutationOptions[api.KindParameters, api.OrderRequest, livewire.NoContent]{
			Description: "Sets the order a kind's accounts are tried in: account ids and, for Claude, auto. Admins only.",
			Check:       authorization.CanAdminister(), Handle: c.setOrder,
		}),
		livewire.NewMutation("refreshUsage", http.MethodPost, "/refresh", &livewire.MutationOptions[livewire.NoParameters, livewire.NoBody, livewire.NoContent]{
			Description: "Polls every account's usage now.",
			Check:       authorization.CanWrite(), Handle: c.refresh,
		}),
		livewire.NewMutation("createApiKey", http.MethodPost, "/keys", &livewire.MutationOptions[livewire.NoParameters, api.CreateKeyRequest, api.CreatedKeyItem]{
			Description: "Issues an API key of the caller with the scopes read, write, inference and lease; the answer shows the key once. With pools (admins, scopes inference and lease only): a key that reaches their accounts and no others.",
			Check:       authorization.CanManageKeys(), Status: http.StatusCreated, SecretResponse: true, Handle: c.createKey,
		}),
		livewire.NewMutation("revokeApiKey", http.MethodDelete, "/keys/{id}", &livewire.MutationOptions[api.KeyParameters, livewire.NoBody, livewire.NoContent]{
			Description: "Revokes one of the caller's API keys; its next request is refused.",
			Check:       authorization.CanManageKeys(), Handle: c.revokeKey,
		}),
		livewire.NewObject("pools", "/pools", &livewire.ObjectOptions[api.NamedPoolsItem, livewire.NoParameters]{
			Description: "The named pools the calling key may use, sorted by name, each with its accounts and those that are ready, by kind. pooled: the key was made with pools.",
			Tables:      namedPoolTables, Read: authorization.CanListPools(), Load: c.namedPools,
		}),
		// The named pools as an admin manages them, in a browser session only. A change is one step: one
		// account or one key, never a whole set, which two admins would overwrite for each other.
		livewire.NewObject("namedPoolSettings", "/pools/settings", &livewire.ObjectOptions[api.NamedPoolSettingsItem, livewire.NoParameters]{
			Description: "Every named pool with its accounts and keys, every account and every pooled key that is not revoked. Admins in a browser session.",
			Tables:      namedPoolTables, Read: authorization.CanManageNamedPools(), Load: c.namedPoolSettings,
		}),
		livewire.NewMutation("createNamedPool", http.MethodPost, "/pools", &livewire.MutationOptions[livewire.NoParameters, api.CreateNamedPoolRequest, api.NamedPoolSettingItem]{
			Description: "Makes a named pool. 409 for a name taken. Admins in a browser session.",
			Check:       authorization.CanManageNamedPools(), Status: http.StatusCreated, Handle: c.createNamedPool,
		}),
		livewire.NewMutation("renameNamedPool", http.MethodPut, "/pools/{id}", &livewire.MutationOptions[api.NamedPoolParameters, api.NamedPoolTitleRequest, api.NamedPoolSettingItem]{
			Description: "Sets a named pool's title. Admins in a browser session.",
			Check:       authorization.CanManageNamedPools(), Handle: c.renameNamedPool,
		}),
		livewire.NewMutation("deleteNamedPool", http.MethodDelete, "/pools/{id}", &livewire.MutationOptions[api.NamedPoolParameters, livewire.NoBody, livewire.NoContent]{
			Description: "Deletes a named pool: its keys and leases reach it no more. Admins in a browser session.",
			Check:       authorization.CanManageNamedPools(), Handle: c.deleteNamedPool,
		}),
		livewire.NewMutation("addNamedPoolAccount", http.MethodPut, "/pools/{id}/accounts/{accountId}", &livewire.MutationOptions[api.NamedPoolAccountParameters, livewire.NoBody, livewire.NoContent]{
			Description: "Puts an account, by its filing id, into a named pool. 404 when no account has this id any more. Admins in a browser session.",
			Check:       authorization.CanManageNamedPools(), Handle: c.addNamedPoolAccount,
		}),
		livewire.NewMutation("removeNamedPoolAccount", http.MethodDelete, "/pools/{id}/accounts/{accountId}", &livewire.MutationOptions[api.NamedPoolAccountParameters, livewire.NoBody, livewire.NoContent]{
			Description: "Takes an account out of a named pool. Admins in a browser session.",
			Check:       authorization.CanManageNamedPools(), Handle: c.removeNamedPoolAccount,
		}),
		livewire.NewMutation("addNamedPoolKey", http.MethodPut, "/pools/{id}/keys/{keyId}", &livewire.MutationOptions[api.NamedPoolKeyParameters, livewire.NoBody, livewire.NoContent]{
			Description: "Opens a named pool to a pooled key. 400 for a key made without pools or revoked. Admins in a browser session.",
			Check:       authorization.CanManageNamedPools(), Handle: c.addNamedPoolKey,
		}),
		livewire.NewMutation("removeNamedPoolKey", http.MethodDelete, "/pools/{id}/keys/{keyId}", &livewire.MutationOptions[api.NamedPoolKeyParameters, livewire.NoBody, livewire.NoContent]{
			Description: "Withdraws a named pool from a key. Admins in a browser session.",
			Check:       authorization.CanManageNamedPools(), Handle: c.removeNamedPoolKey,
		}),
		// The lease tokens (docs/plan/impl/lease-tokens.md): the scope lease opens these four and /pools, and
		// nothing else. Each has one 409, so a plain Conflict needs no reason.
		livewire.NewMutation("mintToken", http.MethodPost, "/tokens", &livewire.MutationOptions[livewire.NoParameters, api.MintTokenRequest, api.MintedTokenItem]{
			Description: "Mints a lease token of the caller's user with the client's label; the answer shows the token once. 403 for a named pool that the key may not use, 409 at 256 live tokens.",
			Check:       authorization.CanLease(), Status: http.StatusCreated, SecretResponse: true, Handle: c.mintToken,
		}),
		livewire.NewMutation("extendToken", http.MethodPost, "/tokens/{id}/extend", &livewire.MutationOptions[api.TokenParameters, api.ExtendTokenRequest, api.TokenLeaseItem]{
			Description: "Sets a lease token's lease to leaseSeconds from now, reviving a lapsed one. With an API key only. 409 for a revoked token.",
			Check:       authorization.CanExtendLease(), Handle: c.extendToken,
		}),
		livewire.NewMutation("revokeToken", http.MethodDelete, "/tokens/{id}", &livewire.MutationOptions[api.TokenParameters, livewire.NoBody, livewire.NoContent]{
			Description: "Revokes a lease token: the proxy refuses its next request. No error for a token revoked or lapsed before.",
			Check:       authorization.CanLease(), Handle: c.revokeToken,
		}),
		livewire.NewObject("usage", "/usage", &livewire.ObjectOptions[api.LabelUsageItem, api.UsageParameters]{
			Description: "The usage of the caller's user's lease tokens with a label, by model, kind and billing; final once they are quiet. 400 \"the server is busy\" while a write of usage holds it longer than 5 s: transient, ask again.",
			Tables:      []string{repository.TableLeaseTokens}, Read: authorization.CanLease(), Load: c.usage,
		}),
		livewire.NewMutation("setUserRole", http.MethodPut, "/users/{id}/role", &livewire.MutationOptions[api.UserParameters, api.RoleRequest, api.UserItem]{
			Description: "Makes a user an admin or a user; never the last admin a user. Admins only.",
			Check:       authorization.CanAdminister(), Handle: c.setRole,
		}),
		livewire.NewMutation("setUserActive", http.MethodPut, "/users/{id}/active", &livewire.MutationOptions[api.UserParameters, api.ActiveRequest, api.UserItem]{
			Description: "Signs a user in or out for good: a deactivated user's sessions and keys stop at once. Admins only.",
			Check:       authorization.CanAdminister(), Handle: c.setActive,
		}),
		livewire.NewMutation("createLocalUser", http.MethodPost, "/users", &livewire.MutationOptions[livewire.NoParameters, api.CreateLocalUserRequest, api.CreatedLocalUserItem]{
			Description: "Creates a local user, who signs in with a username and a password instead of through the IdP; the answer shows the generated password once. 409 for a username taken. Admins only.",
			Check:       authorization.CanAdminister(), Status: http.StatusCreated, SecretResponse: true, Handle: c.createLocalUser,
		}),
		livewire.NewMutation("resetPassword", http.MethodPost, "/users/{id}/password", &livewire.MutationOptions[api.UserParameters, livewire.NoBody, api.PasswordItem]{
			Description: "Gives a local user a new generated password, shown once; their sessions end, their API keys stay. Admins only.",
			Check:       authorization.CanAdminister(), SecretResponse: true, Handle: c.resetPassword,
		}),
		livewire.NewMutation("changePassword", http.MethodPut, "/me/password", &livewire.MutationOptions[livewire.NoParameters, api.ChangePasswordRequest, livewire.NoContent]{
			Description: "Replaces the signed-in local user's own password after checking the current one; every session of the user ends with it. Never with an API key.",
			Check:       authorization.CanWrite(), Handle: c.changePassword,
		}),
	)
}

func (c *controllers) me(ctx context.Context, _ *livewire.NoParameters) (*api.MeItem, error) {
	user, err := c.users.Me(ctx)
	if err != nil {
		return nil, responseError(err)
	}
	who, _ := actor.From(ctx)
	item := &api.MeItem{ID: user.ID, Email: user.Email, Name: user.Name, Local: user.Local(), Role: string(user.Role), Admin: who.Admin, APIKeyID: who.KeyID}
	for _, scope := range model.AllScopes {
		if scopeHeld(ctx, scope) {
			item.Scopes = append(item.Scopes, string(scope))
		}
	}
	return item, nil
}

// scopeHeld reports whether the identity's permissions cover what the scope grants.
func scopeHeld(ctx context.Context, scope model.Scope) bool {
	identity := auth.IdentityFrom(ctx)
	for _, wanted := range authorization.Permissions([]model.Scope{scope}) {
		if !identity.Permits(wanted.Resource, wanted.Access) {
			return false
		}
	}
	return true
}

func (c *controllers) overview(ctx context.Context, _ *livewire.NoParameters) (*api.OverviewItem, error) {
	overview, err := c.pool.Overview(ctx)
	if err != nil {
		return nil, responseError(err)
	}
	item := &api.OverviewItem{Accounts: mapItems(overview.Accounts, toAccountItem), Runs: mapItems(overview.Runs, toRunItem),
		Order: orEmpty(overview.Order), CodexOrder: orEmpty(overview.CodexOrder)}
	return item, nil
}

func (c *controllers) rundown(ctx context.Context, parameters *api.RundownParameters) (*api.RundownItem, error) {
	chartRange := parameters.Range
	if !slices.Contains(model.ChartRanges, chartRange) {
		chartRange = "24h"
	}
	gauges := parameters.Gauges
	if len(gauges) == 0 {
		gauges = []string{"session", "weekly", "model"}
	}
	rundown, err := c.pool.Rundown(ctx, chartRange, gauges)
	if err != nil {
		return nil, responseError(err)
	}
	return &api.RundownItem{Range: chartRange, Ranges: model.ChartRanges, Rows: mapItems(rundown.Rows, toChartRowItem),
		Pools: mapItems(rundown.Pools, toPoolChartItem)}, nil
}

func (c *controllers) listUsers(ctx context.Context, _ *livewire.NoParameters) ([]api.UserItem, error) {
	users, err := c.users.List(ctx)
	if err != nil {
		return nil, responseError(err)
	}
	return mapItems(users, toUserItem), nil
}

func (c *controllers) listKeys(ctx context.Context, _ *livewire.NoParameters) ([]api.KeyItem, error) {
	keys, err := c.keys.List(ctx)
	if err != nil {
		return nil, responseError(err)
	}
	return mapItems(keys, toKeyItem), nil
}

func (c *controllers) listAudit(ctx context.Context, _ *livewire.NoParameters) ([]api.AuditItem, error) {
	entries, err := c.audit.List(ctx)
	if err != nil {
		return nil, responseError(err)
	}
	return mapItems(entries, toAuditItem), nil
}

func (c *controllers) addAccount(ctx context.Context, _ *livewire.NoParameters, body *api.AddAccountRequest) (*api.AccountItem, error) {
	account, err := c.pool.AddAccount(ctx, service.AddAccountInput{Kind: body.Kind, Method: body.Method, Credential: body.Credential,
		Email: body.Email, Name: body.Name, BudgetUSD: body.BudgetUSD})
	if err != nil {
		return nil, responseError(err)
	}
	return new(toAccountItem(*account)), nil
}

func (c *controllers) removeAccount(ctx context.Context, parameters *api.AccountParameters, _ *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(c.pool.RemoveAccount(ctx, parameters.ID))
}

func (c *controllers) setReserve(ctx context.Context, parameters *api.AccountParameters, body *api.ReserveRequest) (*livewire.NoContent, error) {
	return noContent(c.pool.SetReserve(ctx, parameters.ID, body.Percent, body.Min))
}

func (c *controllers) share(ctx context.Context, parameters *api.AccountParameters, body *api.ShareRequest) (*livewire.NoContent, error) {
	return noContent(c.pool.Share(ctx, parameters.ID, body.UserID))
}

func (c *controllers) unshare(ctx context.Context, parameters *api.ShareParameters, _ *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(c.pool.Unshare(ctx, parameters.ID, parameters.UserID))
}

func (c *controllers) setOrder(ctx context.Context, parameters *api.KindParameters, body *api.OrderRequest) (*livewire.NoContent, error) {
	return noContent(c.pool.SetOrder(ctx, parameters.Kind, body.Keys))
}

func (c *controllers) refresh(ctx context.Context, _ *livewire.NoParameters, _ *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(c.pool.Refresh(ctx))
}

func (c *controllers) createKey(ctx context.Context, _ *livewire.NoParameters, body *api.CreateKeyRequest) (*api.CreatedKeyItem, error) {
	scopes := make([]model.Scope, 0, len(body.Scopes))
	for _, scope := range body.Scopes {
		scopes = append(scopes, model.Scope(scope))
	}
	created, err := c.keys.Create(ctx, service.CreateAPIKeyInput{Name: body.Name, Scopes: scopes, ExpiresAt: body.ExpiresAt, Pools: body.Pools})
	if err != nil {
		return nil, responseError(err)
	}
	return &api.CreatedKeyItem{KeyItem: toKeyItem(created.Key), Secret: created.Text}, nil
}

func (c *controllers) revokeKey(ctx context.Context, parameters *api.KeyParameters, _ *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(c.keys.Revoke(ctx, parameters.ID))
}

func (c *controllers) setRole(ctx context.Context, parameters *api.UserParameters, body *api.RoleRequest) (*api.UserItem, error) {
	user, err := c.users.SetRole(ctx, parameters.ID, model.Role(body.Role))
	if err != nil {
		return nil, responseError(err)
	}
	return new(toUserItem(*user)), nil
}

func (c *controllers) setActive(ctx context.Context, parameters *api.UserParameters, body *api.ActiveRequest) (*api.UserItem, error) {
	user, err := c.users.SetActive(ctx, parameters.ID, body.Active)
	if err != nil {
		return nil, responseError(err)
	}
	return new(toUserItem(*user)), nil
}

func (c *controllers) mintToken(ctx context.Context, _ *livewire.NoParameters, body *api.MintTokenRequest) (*api.MintedTokenItem, error) {
	minted, err := c.leases.Mint(ctx, body.Label, body.Pool, body.LeaseSeconds)
	if err != nil {
		return nil, responseError(err)
	}
	return &api.MintedTokenItem{ID: minted.Token.ID, Token: minted.Text, Label: minted.Token.Label, LeaseUntil: minted.Token.LeaseUntil,
		Pool: minted.Pool}, nil
}

func (c *controllers) extendToken(ctx context.Context, parameters *api.TokenParameters, body *api.ExtendTokenRequest) (*api.TokenLeaseItem, error) {
	token, err := c.leases.Extend(ctx, parameters.ID, body.LeaseSeconds)
	if err != nil {
		return nil, responseError(err)
	}
	return &api.TokenLeaseItem{ID: token.ID, LeaseUntil: token.LeaseUntil}, nil
}

func (c *controllers) revokeToken(ctx context.Context, parameters *api.TokenParameters, _ *livewire.NoBody) (*livewire.NoContent, error) {
	return noContent(c.leases.Revoke(ctx, parameters.ID))
}

func (c *controllers) usage(ctx context.Context, parameters *api.UsageParameters) (*api.LabelUsageItem, error) {
	usage, err := c.leases.Usage(ctx, parameters.Label)
	if err != nil {
		return nil, responseError(err)
	}
	item := &api.LabelUsageItem{Label: usage.Label, Final: usage.Final, Unmetered: usage.Unmetered, Entries: []api.UsageEntryItem{}}
	for _, l := range usage.Lines {
		item.Entries = append(item.Entries, api.UsageEntryItem{Model: l.Model, Kind: l.Kind, Billing: l.Billing, Tokens: l.Tokens,
			CostMicroUSD: l.CostMicroUSD, Unpriced: l.Unpriced})
	}
	return item, nil
}

func noContent(err error) (*livewire.NoContent, error) {
	if err != nil {
		return nil, responseError(err)
	}
	return &livewire.NoContent{}, nil
}

// responseError maps the domain's errors to livewire's refusals in one place (API-002); an
// *auth.Error answers its kind, anything else a 500 without its text.
func responseError(err error) error {
	switch {
	case errors.Is(err, model.ErrNotFound):
		return livewire.NotFound()
	case errors.Is(err, model.ErrConflict):
		return livewire.Conflict()
	case errors.Is(err, model.ErrInvalid):
		return livewire.Invalid(map[string]string{"request": invalidReason(err)})
	case errors.Is(err, model.ErrForbidden):
		return &auth.Error{Kind: auth.ErrForbidden, Code: "forbidden", Reason: "not yours"}
	case errors.Is(err, model.ErrBusy):
		// livewire's closed set has no 503 for a handler: the reason says to send it again
		return livewire.Invalid(map[string]string{"request": "the server is busy: try again in a moment"})
	}
	return err
}

// invalidReason is the Reason an ErrInvalid carries, words safe to show; anything else (a driver's
// constraint text) stays on the server (review round 1, finding 21).
func invalidReason(err error) string {
	var reason model.Reason
	if errors.As(err, &reason) {
		return string(reason)
	}
	return "the request is not valid"
}

func (c *controllers) createLocalUser(ctx context.Context, _ *livewire.NoParameters, body *api.CreateLocalUserRequest) (*api.CreatedLocalUserItem, error) {
	user, secret, err := c.users.CreateLocal(ctx, service.NewLocalUser{Username: body.Username, Name: body.Name, Email: body.Email, Role: model.Role(body.Role)})
	if err != nil {
		return nil, responseError(err)
	}
	return &api.CreatedLocalUserItem{UserItem: toUserItem(*user), Password: secret}, nil
}

func (c *controllers) resetPassword(ctx context.Context, parameters *api.UserParameters, _ *livewire.NoBody) (*api.PasswordItem, error) {
	secret, err := c.users.ResetPassword(ctx, parameters.ID)
	if err != nil {
		return nil, responseError(err)
	}
	return &api.PasswordItem{Password: secret}, nil
}

func (c *controllers) changePassword(ctx context.Context, _ *livewire.NoParameters, body *api.ChangePasswordRequest) (*livewire.NoContent, error) {
	return noContent(c.users.ChangePassword(ctx, body.Current, body.New))
}
