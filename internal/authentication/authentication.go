// Package authentication wires govengers/auth for vibemon serve (plan D5, D6): OIDC login, and a
// password login for the local users an admin created, both with server-side sessions for the
// dashboard; user-bound API keys for scripts and clients; and the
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
	"github.com/govengers/auth/password"
	"github.com/govengers/auth/session"

	"github.com/mxcd/vibemon/internal/service"
)

// ProviderName is the OIDC provider's name: the identity's provider and the route prefix
// /auth/oidc/sso.
const ProviderName = "sso"

// Options configures Authentication; every field but HTTPClient, Observer and Sessions is required.
type Options struct {
	Issuer         string
	ClientID       string
	ClientSecret   string
	ExternalURL    string
	EncryptionKey  []byte
	InsecureCookie bool
	UserService    *service.UserService
	APIKeyService  *service.APIKeyService
	LocalLogins    LocalLogins
	HTTPClient     *http.Client
	Observer       auth.Observer
	// Sessions is where the sessions live: govengers/auth's PostgreSQL backend on PostgreSQL; nil keeps
	// them in memory (SQLite: one process, a restart asks for a new login).
	Sessions session.Backend
}

// Authentication authenticates the dashboard's and the API's requests and sockets.
type Authentication struct {
	provider *oidc.Provider
	password *password.Provider
	guard    *session.Guard
	keys     *apikey.Authenticator
	apiKeys  *service.APIKeyService
	users    *service.UserService
}

// New runs the IdP's discovery (it fails when the IdP cannot be reached) and wires the provider,
// the session store (Options.Sessions, else in memory), the Guard and the API keys.
func New(ctx context.Context, options *Options) (*Authentication, error) {
	if options == nil || options.UserService == nil || options.APIKeyService == nil || options.LocalLogins == nil {
		return nil, errors.New("authentication: Options.UserService, APIKeyService and LocalLogins are required")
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
	// Local users: by user name only (an "@" would be read as an email), no registration, no second
	// factor. The provider is the Guard's Refresher, so a reset or changed password ends the sessions
	// opened before it.
	local, err := password.New(&password.Options{Sessions: store, Storage: passwordStorage{logins: options.LocalLogins},
		PathPrefix: PasswordPrefix, DisableEmailLogin: true, OnLogin: options.UserService.LocalLogin, Observer: options.Observer})
	if err != nil {
		return nil, err
	}
	guard, err := session.NewGuard(&session.GuardOptions{Store: store, LoginURL: provider.LoginURL(), Observer: options.Observer,
		Refreshers: []session.Refresher{local}})
	if err != nil {
		return nil, err
	}
	keys, err := apikey.New(&apikey.Options{Resolver: options.APIKeyService.Resolve, Observer: options.Observer})
	if err != nil {
		return nil, err
	}
	return &Authentication{provider: provider, password: local, guard: guard, keys: keys, apiKeys: options.APIKeyService, users: options.UserService}, nil
}

// Routes are the OIDC routes (login, callback, logout, front-channel logout) and the password login's
// (login, logout). Never behind the Guard.
func (a *Authentication) Routes() []auth.Route {
	routes := a.provider.Routes()
	for _, route := range a.password.Routes() {
		if route.Path == PasswordPrefix+"/login" {
			route.Handler = hashing(route.Handler)
		}
		routes = append(routes, route)
	}
	return routes
}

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

// hashSlots bounds the password logins checked at once: each costs an Argon2id hash of 64 MiB, also
// for an unknown user, so a flood of logins on the public listener would otherwise take the memory.
// ponytail: one process-wide bound, no per-client limit; brute force against the generated 128-bit
// passwords is hopeless, a user's own has at least 12 characters. A proxy's rate limit is the upgrade.
var hashSlots = make(chan struct{}, 4)

// hashing answers 503 while every slot is busy instead of queuing the request.
func hashing(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		select {
		case hashSlots <- struct{}{}:
			defer func() { <-hashSlots }()
			next.ServeHTTP(writer, request)
		default:
			writer.Header().Set("Retry-After", "1")
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusServiceUnavailable)
			_, _ = writer.Write([]byte(`{"code":"busy","message":"too many sign-ins at once, try again"}`))
		}
	})
}
