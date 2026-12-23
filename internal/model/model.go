// Package model holds vibemon serve's domain types and errors, imported by every layer.
package model

import (
	"errors"
	"slices"
	"strings"
	"time"
)

// The domain's errors; the repository maps driver errors to them and the controller maps them to
// answers, each in one place.
var (
	ErrNotFound  = errors.New("not found")
	ErrConflict  = errors.New("conflict")
	ErrInvalid   = errors.New("invalid")
	ErrForbidden = errors.New("forbidden")
	// ErrBusy: the server could not take the request on now; the same request may pass a moment later.
	ErrBusy = errors.New("busy")
)

// Reason is why a request was refused, in words that are safe to show the caller: no driver text,
// no secret. The controller shows only a Reason, never another error's text (review round 1).
type Reason string

func (r Reason) Error() string { return string(r) }

// Invalid is ErrInvalid with the reason the caller is told.
func Invalid(reason string) error { return errors.Join(ErrInvalid, Reason(reason)) }

// Role is what a user may do beyond their own accounts and keys.
type Role string

// The roles. An admin configures the pool and uses every account; a user uses their own and the
// ones shared with them.
const (
	RoleAdmin Role = "admin"
	RoleUser  Role = "user"
)

// Valid reports whether r is one of the roles.
func (r Role) Valid() bool { return r == RoleAdmin || r == RoleUser }

// IssuerLocal is the issuer of the users an admin created: they sign in with a user name, which is
// their Subject, and a password, never through the IdP.
const IssuerLocal = "local"

// User is a person who signs in, identified by its issuer and subject: the IdP's, or IssuerLocal and
// the user name.
type User struct {
	ID          string
	Issuer      string
	Subject     string
	Email       string
	Name        string
	Role        Role
	Active      bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
	LastLoginAt *time.Time
}

// Local reports whether the user signs in with a password instead of through the IdP.
func (u *User) Local() bool { return u.Issuer == IssuerLocal }

// Username is a local user's user name; "" for a user of the IdP.
func (u *User) Username() string {
	if !u.Local() {
		return ""
	}
	return u.Subject
}

// LocalLogin is what a local user signs in with: the user name and the password's hash.
type LocalLogin struct {
	UserID       string
	Username     string
	PasswordHash string
}

// Scope is what an API key may do (plan D7).
type Scope string

// The scopes: read the pool's state, change settings and accounts, send model requests, and mint,
// extend and revoke lease tokens and read their usage (and nothing else).
const (
	ScopeRead      Scope = "read"
	ScopeWrite     Scope = "write"
	ScopeInference Scope = "inference"
	ScopeLease     Scope = "lease"
)

// AllScopes is every scope in its fixed order.
var AllScopes = []Scope{ScopeRead, ScopeWrite, ScopeInference, ScopeLease}

// NormalizeScopes returns the scopes in their fixed order without duplicates; an unknown or no
// scope is ErrInvalid.
func NormalizeScopes(scopes []Scope) ([]Scope, error) {
	var normalized []Scope
	for _, scope := range AllScopes {
		if slices.Contains(scopes, scope) {
			normalized = append(normalized, scope)
		}
	}
	for _, scope := range scopes {
		if !slices.Contains(AllScopes, scope) {
			return nil, Invalid("unknown scope " + string(scope))
		}
	}
	if len(normalized) == 0 {
		return nil, Invalid("a key needs at least one scope")
	}
	return normalized, nil
}

// JoinScopes is the stored form of scopes: comma separated.
func JoinScopes(scopes []Scope) string {
	parts := make([]string, len(scopes))
	for i, scope := range scopes {
		parts[i] = string(scope)
	}
	return strings.Join(parts, ",")
}

// SplitScopes reads the stored form back.
func SplitScopes(stored string) []Scope {
	var scopes []Scope
	for part := range strings.SplitSeq(stored, ",") {
		if part != "" {
			scopes = append(scopes, Scope(part))
		}
	}
	return scopes
}

// APIKey is a key a user issued; the secret is only ever held as its hash.
type APIKey struct {
	ID         string
	UserID     string
	Name       string
	Scopes     []Scope
	SecretHash string
	CreatedAt  time.Time
	ExpiresAt  *time.Time
	LastUsedAt *time.Time
	RevokedAt  *time.Time
	// Pooled keys reach the accounts of their pools and no others; set when the key is made, for good.
	Pooled bool
	// Pools is the names of the key's named pools, filled by the service.
	Pools []string
}

// Usable reports whether the key may act at now: not revoked, not expired.
func (k *APIKey) Usable(now time.Time) bool {
	return k.RevokedAt == nil && (k.ExpiresAt == nil || now.Before(*k.ExpiresAt))
}

// AccountOwner says which user added an account of the vault; an account without one belongs to
// the admins (plan D8).
type AccountOwner struct {
	AccountKey string
	UserID     string
	CreatedAt  time.Time
}

// AccountShare lets a user use an account someone else owns.
type AccountShare struct {
	AccountKey string
	UserID     string
	CreatedBy  string
	CreatedAt  time.Time
}

// AuditEntry is one mutation as the audit log keeps it. UserID is empty for an actor that is no
// user; Parameters is the JSON of the call's parameters, never its body.
type AuditEntry struct {
	ID         string
	At         time.Time
	UserID     string
	Actor      string
	RealActor  string
	Action     string
	Parameters string
	Status     int
	RequestID  string
	Duration   time.Duration
	// Summary is what the entry says in a sentence, with names; ActorName is who acted, read from the
	// users when the log is listed (not stored).
	Summary   string
	ActorName string
}
