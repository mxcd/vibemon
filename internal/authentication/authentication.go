// Package authentication wires govengers/auth for vibemon serve (plan D5, D6): OIDC login with
// server-side sessions for the dashboard, user-bound API keys for scripts and clients, and the
// identity source the livewire engine re-validates every socket with. Every request's identity is
// read against the users table, so a deactivated user or a changed role acts at once.
package authentication

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/govengers/auth"
	"github.com/govengers/auth/apikey"
	"github.com/govengers/auth/oidc"
	"github.com/govengers/auth/session"

	"github.com/mxcd/vibemon/internal/service"
)

// ProviderName is the OIDC provider's name: the identity's provider and the route prefix
// /auth/oidc/sso.
const ProviderName = "sso"

// Options configures Authentication; every field but HTTPClient and Observer is required.
type Options struct {
	Issuer         string
	ClientID       string
	ClientSecret   string
	ExternalURL    string
	EncryptionKey  []byte
	InsecureCookie bool
	UserService    *service.UserService
	APIKeyService  *service.APIKeyService
	HTTPClient     *http.Client
	Observer       auth.Observer
	// Sessions is where the sessions live: govengers/auth's PostgreSQL backend on PostgreSQL; nil keeps
	// them in memory (SQLite: one process, a restart asks for a new login).
	Sessions session.Backend
}

// Authentication authenticates the dashboard's and the API's requests and sockets.
type Authentication struct {
	provider *oidc.Provider
	guard    *session.Guard
	keys     *apikey.Authenticator
	apiKeys  *service.APIKeyService
	users    *service.UserService
}

// New runs the IdP's discovery (it fails when the IdP cannot be reached) and wires the provider,
// the session store (Options.Sessions, else in memory), the Guard and the API keys.
func New(ctx context.Context, options *Options) (*Authentication, error) {
	if options == nil || options.UserService == nil || options.APIKeyService == nil {
		return nil, errors.New("authentication: Options.UserService and APIKeyService are required")
	}
	backend := options.Sessions
	if backend == nil {
		memory, err := session.NewMemoryBackend(nil)
		if err != nil {
			return nil, err
		}
		backend = memory
	}
	store, err := session.NewStore(&session.StoreOptions{Backend: backend, EncryptionKey: options.EncryptionKey,
		CookieName: "vibemon_session", InsecureCookie: options.InsecureCookie})
	if err != nil {
		return nil, err
	}
	provider, err := oidc.New(ctx, &oidc.Options{
		Name: ProviderName, Issuer: options.Issuer, ClientID: options.ClientID, ClientSecret: options.ClientSecret,
		ExternalURL: options.ExternalURL, Sessions: store, OnLogin: options.UserService.Login, HTTPClient: options.HTTPClient,
		ErrorURL: "/login", Observer: options.Observer,
	})
	if err != nil {
		return nil, err
	}
	guard, err := session.NewGuard(&session.GuardOptions{Store: store, LoginURL: provider.LoginURL(), Observer: options.Observer})
	if err != nil {
		return nil, err
	}
	keys, err := apikey.New(&apikey.Options{Resolver: options.APIKeyService.Resolve, Observer: options.Observer})
	if err != nil {
		return nil, err
	}
	return &Authentication{provider: provider, guard: guard, keys: keys, apiKeys: options.APIKeyService, users: options.UserService}, nil
}

// Routes are the OIDC routes: login, callback, logout, front-channel logout. Never behind the Guard.
func (a *Authentication) Routes() []auth.Route { return a.provider.Routes() }

// LoginURL starts a login.
func (a *Authentication) LoginURL() string { return a.provider.LoginURL() }

// Middleware authenticates a request by its API key, else by its session, with the user as the
// database has them now; 401 JSON without either, 403 for a refused identity.
func (a *Authentication) Middleware(next http.Handler) http.Handler {
	member := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		identity, err := a.users.Member(request.Context(), auth.IdentityFrom(request.Context()))
		if err != nil {
			auth.WriteError(writer, err)
			return
		}
		next.ServeHTTP(writer, request.WithContext(auth.WithIdentity(request.Context(), identity)))
	})
	return a.keys.Middleware()(a.guard.RequireAPI()(member))
}

// Identify re-validates a socket by its upgrade request (livewire.IdentitySource): its API key, or
// else its session, against the users table.
func (a *Authentication) Identify(ctx context.Context, request *http.Request) (*auth.Identity, error) {
	if key := presentedKey(request); key != "" {
		return a.apiKeys.Resolve(ctx, key)
	}
	identity, err := a.guard.Identify(ctx, request)
	if err != nil {
		return nil, err
	}
	return a.users.Member(ctx, identity)
}

// presentedKey is the API key of a request as apikey reads it: X-API-Key, else a bearer.
func presentedKey(request *http.Request) string {
	if key := strings.TrimSpace(request.Header.Get("X-API-Key")); key != "" {
		return key
	}
	if scheme, key, found := strings.Cut(request.Header.Get("Authorization"), " "); found && strings.EqualFold(scheme, "Bearer") {
		return strings.TrimSpace(key)
	}
	return ""
}
