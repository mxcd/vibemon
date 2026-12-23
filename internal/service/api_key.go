package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/govengers/auth"

	"github.com/mxcd/vibemon/internal/actor"
	"github.com/mxcd/vibemon/internal/auditnote"
	"github.com/mxcd/vibemon/internal/authorization"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
)

// APIKeyPrefix starts every key, so a leaked one is recognized by people and secret scanners.
const APIKeyPrefix = "vmk_"

const (
	keyIDBytes     = 16 // 32 hex characters, the row's id
	keySecretBytes = 32 // 43 base64url characters
	keyNameMaximum = 100
	// touchEvery bounds the last-use writes of a busy key.
	touchEvery = time.Minute
)

// APIKeyServiceOptions configures the APIKeyService; the repositories are required.
type APIKeyServiceOptions struct {
	APIKeyRepository *repository.APIKeyRepository
	UserRepository   *repository.UserRepository
	// NamedPoolRepository keeps the pools of pooled keys.
	NamedPoolRepository *repository.NamedPoolRepository
	Clock               Clock
}

// APIKeyService issues, lists and revokes a user's API keys and resolves a presented key to its
// user's identity. A key's secret is 256 random bits, kept as its SHA-256 and compared in constant
// time (plan D6, review round 1): a slow hash buys nothing against a secret nobody can guess, and
// every request of every key reads the key's row, so a revocation acts at once.
type APIKeyService struct {
	keys  *repository.APIKeyRepository
	users *repository.UserRepository
	pools *repository.NamedPoolRepository
	now   Clock
}

// NewAPIKeyService builds the service.
func NewAPIKeyService(options *APIKeyServiceOptions) (*APIKeyService, error) {
	if options == nil || options.APIKeyRepository == nil || options.UserRepository == nil || options.NamedPoolRepository == nil {
		return nil, errors.New("service: APIKeyServiceOptions needs the APIKeyRepository, the UserRepository and the NamedPoolRepository")
	}
	return &APIKeyService{keys: options.APIKeyRepository, users: options.UserRepository, pools: options.NamedPoolRepository,
		now: clockOr(options.Clock)}, nil
}

// secretHash is how a key's secret is stored: its SHA-256 in hex.
func secretHash(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// CreateAPIKeyInput is a key to issue: a name, its scopes, when it expires (nil: never) and, for a
// pooled key, the ids of its named pools: a pool made again under a name is another one.
type CreateAPIKeyInput struct {
	Name      string
	Scopes    []model.Scope
	ExpiresAt *time.Time
	Pools     []string
}

// CreatedAPIKey is an issued key and its text, which exists nowhere else and is shown once.
type CreatedAPIKey struct {
	Key  model.APIKey
	Text string
}

// Create issues a key of the acting user. Only a signed-in user does: a key cannot make keys.
func (s *APIKeyService) Create(ctx context.Context, input CreateAPIKeyInput) (*CreatedAPIKey, error) {
	who, err := s.signedIn(ctx)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(input.Name)
	if name == "" || len(name) > keyNameMaximum {
		return nil, model.Invalid("a key's name has 1 to 100 characters")
	}
	scopes, err := model.NormalizeScopes(input.Scopes)
	if err != nil {
		return nil, err
	}
	now := s.now()
	if input.ExpiresAt != nil && !input.ExpiresAt.After(now) {
		return nil, model.Invalid("a key's expiry lies ahead")
	}
	pools, err := s.poolsForNewKey(ctx, who, scopes, input.Pools)
	if err != nil {
		return nil, err
	}
	id, secret := make([]byte, keyIDBytes), make([]byte, keySecretBytes)
	rand.Read(id)
	rand.Read(secret)
	encodedSecret := base64.RawURLEncoding.EncodeToString(secret)
	key := model.APIKey{ID: hex.EncodeToString(id), UserID: who.UserID, Name: name, Scopes: scopes, SecretHash: secretHash(encodedSecret),
		CreatedAt: now, ExpiresAt: input.ExpiresAt, Pooled: len(pools) > 0}
	if err := s.keys.Create(ctx, &key); err != nil {
		return nil, err
	}
	for _, pool := range pools {
		if _, err := s.pools.AddKey(ctx, &model.PoolKey{PoolID: pool.ID, APIKeyID: key.ID, CreatedBy: who.UserID, CreatedAt: now}); err != nil {
			return nil, err
		}
		key.Pools = append(key.Pools, pool.Name)
	}
	sentence := strings.ReplaceAll(model.JoinScopes(scopes), ",", ", ")
	if key.Pooled {
		sentence += "; pools " + strings.Join(key.Pools, ", ")
	}
	auditnote.Note(ctx, "issued the API key %s (%s)", key.Name, sentence)
	return &CreatedAPIKey{Key: key, Text: APIKeyPrefix + key.ID + "." + encodedSecret}, nil
}

// poolsForNewKey is the pools of the ids, by name, for a new key of who: admins only, and a pooled key
// lists and changes no accounts, so it takes neither read nor write. nil for no ids.
func (s *APIKeyService) poolsForNewKey(ctx context.Context, who actor.Actor, scopes []model.Scope, ids []string) ([]model.NamedPool, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	// the identity was read before the request's body: a demotion may lie between
	if !who.Admin {
		return nil, model.ErrForbidden
	}
	if err := activeAdmin(ctx, s.users, who.UserID); err != nil {
		return nil, err
	}
	if containsScope(scopes, model.ScopeRead) || containsScope(scopes, model.ScopeWrite) {
		return nil, model.Invalid("a key with pools has no scope but inference and lease")
	}
	var pools []model.NamedPool
	for _, id := range slices.Compact(slices.Sorted(slices.Values(ids))) {
		pool, err := s.pools.Get(ctx, id)
		if errors.Is(err, model.ErrNotFound) {
			return nil, model.Invalid("there is no such pool")
		}
		if err != nil {
			return nil, err
		}
		pools = append(pools, *pool)
	}
	slices.SortFunc(pools, func(a, b model.NamedPool) int { return strings.Compare(a.Name, b.Name) })
	return pools, nil
}

// activeAdmin reads the user's row: nil for an active admin, model.ErrForbidden for everybody else. An
// identity may be older than a demotion.
func activeAdmin(ctx context.Context, users *repository.UserRepository, userID string) error {
	user, err := users.Get(ctx, userID)
	if errors.Is(err, model.ErrNotFound) {
		return model.ErrForbidden
	}
	if err != nil {
		return err
	}
	if !user.Active || user.Role != model.RoleAdmin {
		return model.ErrForbidden
	}
	return nil
}

// List returns the acting user's keys that are not revoked, expired ones included; a revoked key
// lives on in the audit log only.
func (s *APIKeyService) List(ctx context.Context) ([]model.APIKey, error) {
	who, err := s.signedIn(ctx)
	if err != nil {
		return nil, err
	}
	keys, err := s.keys.ListOfUser(ctx, who.UserID)
	if err != nil {
		return nil, err
	}
	keys = slices.DeleteFunc(keys, func(key model.APIKey) bool { return key.RevokedAt != nil })
	for i := range keys {
		if !keys[i].Pooled {
			continue
		}
		pools, err := s.pools.OfKey(ctx, keys[i].ID)
		if err != nil {
			return nil, err
		}
		for _, pool := range pools {
			keys[i].Pools = append(keys[i].Pools, pool.Name)
		}
	}
	return keys, nil
}

// Revoke revokes one of the acting user's keys; its next request is refused (the row is read on
// every request).
func (s *APIKeyService) Revoke(ctx context.Context, id string) error {
	who, err := s.signedIn(ctx)
	if err != nil {
		return err
	}
	if key, err := s.keys.Get(ctx, id); err == nil && key.UserID == who.UserID {
		auditnote.Note(ctx, "revoked the API key %s", key.Name)
	}
	return s.keys.Revoke(ctx, who.UserID, id, s.now())
}

func (s *APIKeyService) signedIn(ctx context.Context) (actor.Actor, error) {
	who, err := acting(ctx)
	if err != nil {
		return who, err
	}
	if who.KeyID != "" {
		return who, model.ErrForbidden
	}
	return who, nil
}

// Resolve is the identity of a presented key (apikey.Resolver): its user, capped by its scopes. A
// malformed, unknown, wrong, revoked or expired key and one of a deactivated user are
// auth.ErrUnauthenticated, and the key text never appears in an error.
func (s *APIKeyService) Resolve(ctx context.Context, text string) (*auth.Identity, error) {
	identity, _, err := s.resolve(ctx, text)
	return identity, err
}

// resolve is Resolve with the key's row.
func (s *APIKeyService) resolve(ctx context.Context, text string) (*auth.Identity, *model.APIKey, error) {
	id, secret, ok := parseKey(text)
	if !ok {
		return nil, nil, refusedKey("malformed key")
	}
	now := s.now()
	key, err := s.keys.Get(ctx, id)
	if errors.Is(err, model.ErrNotFound) {
		return nil, nil, refusedKey("unknown key")
	}
	if err != nil {
		return nil, nil, err
	}
	if subtle.ConstantTimeCompare([]byte(secretHash(secret)), []byte(key.SecretHash)) != 1 {
		return nil, nil, refusedKey("wrong key")
	}
	if !key.Usable(now) {
		return nil, nil, refusedKey("revoked or expired key")
	}
	user, err := s.users.Get(ctx, key.UserID)
	if err != nil {
		return nil, nil, err
	}
	if !user.Active {
		return nil, nil, refusedKey("user deactivated")
	}
	if key.LastUsedAt == nil || now.Sub(*key.LastUsedAt) >= touchEvery {
		if err := s.keys.Touch(ctx, key.ID, now); err != nil {
			return nil, nil, err
		}
	}
	identity := &auth.Identity{Provider: actor.APIKeyProvider, Subject: key.ID, UserID: uuid.MustParse(user.ID),
		Username: key.Name, Name: user.Name, Email: user.Email, Active: true, Permissions: authorization.Permissions(key.Scopes)}
	if user.Role == model.RoleAdmin && containsScope(key.Scopes, model.ScopeWrite) {
		identity.Roles = []string{auth.RoleAdmin} // a key without write is no admin (govengers/auth's rule)
	}
	if key.Pooled {
		// whoever holds a pooled key may be somebody else than its user: it names none of them
		identity.Name, identity.Email = "", ""
	}
	return identity, key, nil
}

// parseKey splits vmk_<32 hex>.<43 base64url> into id and secret.
func parseKey(text string) (id, secret string, ok bool) { return parseSecret(APIKeyPrefix, text) }

// parseSecret splits <prefix><32 hex>.<43 base64url>, a key's or a lease token's form, into id and
// secret.
func parseSecret(prefix, text string) (id, secret string, ok bool) {
	rest, found := strings.CutPrefix(text, prefix)
	if !found {
		return "", "", false
	}
	id, secret, found = strings.Cut(rest, ".")
	if !found || len(id) != 2*keyIDBytes || len(secret) != base64.RawURLEncoding.EncodedLen(keySecretBytes) {
		return "", "", false
	}
	if _, err := hex.DecodeString(id); err != nil || strings.ToLower(id) != id {
		return "", "", false
	}
	if _, err := base64.RawURLEncoding.DecodeString(secret); err != nil {
		return "", "", false
	}
	return id, secret, true
}

// LooksLikeAPIKey reports whether text has a key's shape, for the proxy's admission.
func LooksLikeAPIKey(text string) bool {
	_, _, ok := parseKey(text)
	return ok
}

func refusedKey(reason string) error {
	return &auth.Error{Kind: auth.ErrUnauthenticated, Code: "invalid_api_key", Reason: reason}
}

func containsScope(scopes []model.Scope, scope model.Scope) bool {
	for _, held := range scopes {
		if held == scope {
			return true
		}
	}
	return false
}

// ResolveForInference is what a presented key that may send model requests reaches:
// auth.ErrUnauthenticated as Resolve answers it, model.ErrForbidden for a key without the inference
// scope.
func (s *APIKeyService) ResolveForInference(ctx context.Context, text string) (model.KeyAccess, error) {
	identity, key, err := s.resolve(ctx, text)
	if err != nil {
		return model.KeyAccess{}, err
	}
	if !identity.Permits(authorization.ResourceInference, auth.AccessWrite) {
		return model.KeyAccess{}, model.ErrForbidden
	}
	access := model.KeyAccess{UserID: key.UserID, KeyID: key.ID, Pooled: key.Pooled}
	if key.Pooled {
		access.Pools, err = s.pools.OfKey(ctx, key.ID)
	}
	return access, err
}
