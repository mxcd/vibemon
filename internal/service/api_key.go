package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/govengers/auth"
	"github.com/govengers/auth/password"

	"github.com/mxcd/vibemon/internal/actor"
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
	// verifiedFor is how long a verified (or refused) key text is remembered: the argon2id cost is
	// paid once a minute per key, while the key's row is read on every request (plan D6).
	verifiedFor     = time.Minute
	verifiedMaximum = 10000
	// touchEvery bounds the last-use writes of a busy key.
	touchEvery = time.Minute
)

// APIKeyServiceOptions configures the APIKeyService. The repositories are required; HashParameters
// default to password.DefaultParameters, VerifySlots (argon2id verifications at once) to 2.
type APIKeyServiceOptions struct {
	APIKeyRepository *repository.APIKeyRepository
	UserRepository   *repository.UserRepository
	HashParameters   *password.Parameters
	VerifySlots      int
	Clock            Clock
}

// APIKeyService issues, lists and revokes a user's API keys and resolves a presented key to its
// user's identity.
type APIKeyService struct {
	keys       *repository.APIKeyRepository
	users      *repository.UserRepository
	parameters password.Parameters
	now        Clock
	slots      chan struct{}
	dummyHash  string

	mutex    sync.Mutex
	verified map[[sha256.Size]byte]verification
}

// verification is what a key text was found to be: the key it verified for, "" when refused.
type verification struct {
	keyID string
	until time.Time
}

// NewAPIKeyService builds the service; it hashes one dummy secret, which an unknown key id is
// verified against so its answer takes as long as a wrong secret's.
func NewAPIKeyService(options *APIKeyServiceOptions) (*APIKeyService, error) {
	if options == nil || options.APIKeyRepository == nil || options.UserRepository == nil {
		return nil, errors.New("service: APIKeyServiceOptions needs the APIKeyRepository and the UserRepository")
	}
	parameters := password.DefaultParameters()
	if options.HashParameters != nil {
		parameters = *options.HashParameters
	}
	slots := options.VerifySlots
	if slots <= 0 {
		slots = 2
	}
	dummyHash, err := password.Hash(rand.Text(), parameters)
	if err != nil {
		return nil, err
	}
	return &APIKeyService{keys: options.APIKeyRepository, users: options.UserRepository, parameters: parameters,
		now: clockOr(options.Clock), slots: make(chan struct{}, slots), dummyHash: dummyHash,
		verified: map[[sha256.Size]byte]verification{}}, nil
}

// CreateAPIKeyInput is a key to issue: a name, its scopes, and when it expires (nil: never).
type CreateAPIKeyInput struct {
	Name      string
	Scopes    []model.Scope
	ExpiresAt *time.Time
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
		return nil, errors.Join(model.ErrInvalid, errors.New("a key's name has 1 to 100 characters"))
	}
	scopes, err := model.NormalizeScopes(input.Scopes)
	if err != nil {
		return nil, err
	}
	now := s.now()
	if input.ExpiresAt != nil && !input.ExpiresAt.After(now) {
		return nil, errors.Join(model.ErrInvalid, errors.New("a key's expiry lies ahead"))
	}
	id, secret := make([]byte, keyIDBytes), make([]byte, keySecretBytes)
	rand.Read(id)
	rand.Read(secret)
	encodedSecret := base64.RawURLEncoding.EncodeToString(secret)
	hash, err := password.Hash(encodedSecret, s.parameters)
	if err != nil {
		return nil, err
	}
	key := model.APIKey{ID: hex.EncodeToString(id), UserID: who.UserID, Name: name, Scopes: scopes, SecretHash: hash,
		CreatedAt: now, ExpiresAt: input.ExpiresAt}
	if err := s.keys.Create(ctx, &key); err != nil {
		return nil, err
	}
	return &CreatedAPIKey{Key: key, Text: APIKeyPrefix + key.ID + "." + encodedSecret}, nil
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
	return slices.DeleteFunc(keys, func(key model.APIKey) bool { return key.RevokedAt != nil }), nil
}

// Revoke revokes one of the acting user's keys; its next request is refused (the row is read on
// every request).
func (s *APIKeyService) Revoke(ctx context.Context, id string) error {
	who, err := s.signedIn(ctx)
	if err != nil {
		return err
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
	id, secret, ok := parseKey(text)
	if !ok {
		return nil, refusedKey("malformed key")
	}
	digest := sha256.Sum256([]byte(text))
	now := s.now()
	remembered, known := s.remembered(digest, now)
	if known && remembered.keyID == "" {
		return nil, refusedKey("wrong key")
	}
	key, err := s.keys.Get(ctx, id)
	if errors.Is(err, model.ErrNotFound) {
		if !known {
			_ = s.verify(ctx, secret, s.dummyHash) // the same time as a wrong secret
			s.remember(digest, "", now)
		}
		return nil, refusedKey("unknown key")
	}
	if err != nil {
		return nil, err
	}
	if !known || remembered.keyID != key.ID {
		if err := s.verify(ctx, secret, key.SecretHash); err != nil {
			if errors.Is(err, errWrongSecret) {
				s.remember(digest, "", now)
				return nil, refusedKey("wrong key")
			}
			return nil, err
		}
		s.remember(digest, key.ID, now)
	}
	if !key.Usable(now) {
		return nil, refusedKey("revoked or expired key")
	}
	user, err := s.users.Get(ctx, key.UserID)
	if err != nil {
		return nil, err
	}
	if !user.Active {
		return nil, refusedKey("user deactivated")
	}
	if key.LastUsedAt == nil || now.Sub(*key.LastUsedAt) >= touchEvery {
		if err := s.keys.Touch(ctx, key.ID, now); err != nil {
			return nil, err
		}
	}
	identity := &auth.Identity{Provider: actor.APIKeyProvider, Subject: key.ID, UserID: uuid.MustParse(user.ID),
		Username: key.Name, Name: user.Name, Email: user.Email, Active: true, Permissions: authorization.Permissions(key.Scopes)}
	if user.Role == model.RoleAdmin && containsScope(key.Scopes, model.ScopeWrite) {
		identity.Roles = []string{auth.RoleAdmin} // a key without write is no admin (govengers/auth's rule)
	}
	return identity, nil
}

var errWrongSecret = errors.New("wrong secret")

// verify checks secret against hash in one of the verify slots: argon2id takes 64 MiB each.
func (s *APIKeyService) verify(ctx context.Context, secret, hash string) error {
	select {
	case s.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.slots }()
	ok, err := password.Verify(secret, hash)
	if err != nil {
		return err
	}
	if !ok {
		return errWrongSecret
	}
	return nil
}

func (s *APIKeyService) remembered(digest [sha256.Size]byte, now time.Time) (verification, bool) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	found, ok := s.verified[digest]
	if !ok || !now.Before(found.until) {
		return verification{}, false
	}
	return found, true
}

func (s *APIKeyService) remember(digest [sha256.Size]byte, keyID string, now time.Time) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if len(s.verified) >= verifiedMaximum {
		for remembered, found := range s.verified {
			if !now.Before(found.until) || len(s.verified) >= verifiedMaximum {
				delete(s.verified, remembered)
			}
		}
	}
	s.verified[digest] = verification{keyID: keyID, until: now.Add(verifiedFor)}
}

// parseKey splits vmk_<32 hex>.<43 base64url> into id and secret.
func parseKey(text string) (id, secret string, ok bool) {
	rest, found := strings.CutPrefix(text, APIKeyPrefix)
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

// ResolveForInference is the user and the id of a presented key that may send model requests
// through the pool: auth.ErrUnauthenticated as Resolve answers it, model.ErrForbidden for a key
// without the inference scope.
func (s *APIKeyService) ResolveForInference(ctx context.Context, text string) (userID, keyID string, err error) {
	identity, err := s.Resolve(ctx, text)
	if err != nil {
		return "", "", err
	}
	if !identity.Permits(authorization.ResourceInference, auth.AccessWrite) {
		return "", "", model.ErrForbidden
	}
	return identity.UserID.String(), identity.Subject, nil
}
