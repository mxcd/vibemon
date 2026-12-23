package service

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/mxcd/vibemon/internal/auditnote"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
)

// ErrLeasePool is the proxy's refusal of a lease token whose named pool is gone or is opened to its
// user by no key any more.
var ErrLeasePool = errors.New("the lease's pool may not be used any more")

// ErrPoolClosed is the proxy's refusal of a key that is not authorized on the pool any more.
var ErrPoolClosed = errors.New("the pool may not be used any more")

const poolTitleMaximum = 100

// poolNamePattern is a named pool's name: what a client sends in a header and in a request.
var poolNamePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Filer answers every account the vault holds under its filing id, what a named pool refers to.
type Filer interface {
	Filings() ([]model.PoolFiling, error)
}

// NamedPoolServiceOptions configures the NamedPoolService; every field but Clock is required.
type NamedPoolServiceOptions struct {
	NamedPoolRepository *repository.NamedPoolRepository
	APIKeyRepository    *repository.APIKeyRepository
	UserRepository      *repository.UserRepository
	Pool                Filer
	Clock               Clock
}

// NamedPoolService keeps the named pools and says which of them a key or a lease may use. Nothing is
// cached: a change holds from the next request on.
type NamedPoolService struct {
	pools *repository.NamedPoolRepository
	keys  *repository.APIKeyRepository
	users *repository.UserRepository
	vault Filer
	now   Clock
}

// NewNamedPoolService builds the service.
func NewNamedPoolService(options *NamedPoolServiceOptions) (*NamedPoolService, error) {
	if options == nil || options.NamedPoolRepository == nil || options.APIKeyRepository == nil || options.UserRepository == nil || options.Pool == nil {
		return nil, errors.New("service: NamedPoolServiceOptions needs the NamedPoolRepository, the APIKeyRepository, the UserRepository and the Pool")
	}
	return &NamedPoolService{pools: options.NamedPoolRepository, keys: options.APIKeyRepository, users: options.UserRepository,
		vault: options.Pool, now: clockOr(options.Clock)}, nil
}

// OfKey reads the key now: whether it was made with named pools, and the pools it is authorized on,
// by name. An empty id (a browser session) is not pooled. A revoked or expired key is refused as
// unauthenticated: a socket's identity may be older than the key.
func (s *NamedPoolService) OfKey(ctx context.Context, keyID string) (pooled bool, pools []model.NamedPool, err error) {
	if keyID == "" {
		return false, nil, nil
	}
	key, err := s.keys.Get(ctx, keyID)
	if errors.Is(err, model.ErrNotFound) {
		return false, nil, refusedKey("unknown key")
	}
	if err != nil {
		return false, nil, err
	}
	if !key.Usable(s.now()) {
		return false, nil, refusedKey("revoked or expired key")
	}
	if !key.Pooled {
		return false, nil, nil
	}
	pools, err = s.pools.OfKey(ctx, keyID)
	return true, pools, err
}

// OfLease is the named pool of a lease of the user: ErrLeasePool when the pool is gone, or when no
// key of the user that is not revoked and has the scope lease is authorized on it.
func (s *NamedPoolService) OfLease(ctx context.Context, poolID, userID string) (*model.NamedPool, error) {
	open, err := s.pools.OpenToUser(ctx, poolID, userID)
	if err != nil {
		return nil, err
	}
	if !open {
		return nil, ErrLeasePool
	}
	pool, err := s.pools.Get(ctx, poolID)
	if errors.Is(err, model.ErrNotFound) {
		return nil, ErrLeasePool // deleted since
	}
	return pool, err
}

// AccountsForKey is the filing ids of the pool's accounts, an empty, never a nil map for none:
// ErrPoolClosed if the key may not use the pool now.
func (s *NamedPoolService) AccountsForKey(ctx context.Context, poolID, keyID string) (map[string]bool, error) {
	accounts, err := s.pools.AccountsForKey(ctx, poolID, keyID, s.now())
	if errors.Is(err, model.ErrNotFound) {
		return nil, ErrPoolClosed
	}
	return accounts, err
}

// AccountsForLease is AccountsForKey for the lease token with the id: ErrLeasePool if it may not use
// the pool now.
func (s *NamedPoolService) AccountsForLease(ctx context.Context, poolID, leaseID string) (map[string]bool, error) {
	accounts, err := s.pools.AccountsForLease(ctx, poolID, leaseID)
	if errors.Is(err, model.ErrNotFound) {
		return nil, ErrLeasePool
	}
	return accounts, err
}

// Open is the named pools of the calling key, each with its accounts and those that are ready.
func (s *NamedPoolService) Open(ctx context.Context) (*model.OpenPools, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, err
	}
	pooled, pools, err := s.OfKey(ctx, who.KeyID)
	if err != nil {
		return nil, err
	}
	open := &model.OpenPools{Pooled: pooled}
	if len(pools) == 0 {
		return open, nil
	}
	filings, err := s.vault.Filings()
	if err != nil {
		return nil, err
	}
	open.Pools, err = s.states(ctx, pools, filings)
	return open, err
}

// Settings is what an admin manages the named pools with: every pool, every account and every pooled
// key that is not revoked.
func (s *NamedPoolService) Settings(ctx context.Context) (*model.NamedPoolSettings, error) {
	if _, err := s.admin(ctx); err != nil {
		return nil, err
	}
	pools, err := s.pools.List(ctx)
	if err != nil {
		return nil, err
	}
	filings, err := s.vault.Filings()
	if err != nil {
		return nil, err
	}
	settings := &model.NamedPoolSettings{Accounts: filings}
	if settings.Pools, err = s.states(ctx, pools, filings); err != nil {
		return nil, err
	}
	keys, err := s.keys.ListPooled(ctx)
	if err != nil {
		return nil, err
	}
	users, err := s.users.List(ctx)
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, user := range users {
		names[user.ID] = displayOf(&user)
	}
	for _, key := range keys {
		pooled := model.PooledKey{Key: key, User: names[key.UserID]}
		for _, state := range settings.Pools {
			if slices.Contains(state.Keys, key.ID) {
				pooled.Key.Pools = append(pooled.Key.Pools, state.Pool.Name)
			}
		}
		settings.Keys = append(settings.Keys, pooled)
	}
	// Authorizations of revoked keys stay in the table and are not shown.
	for i := range settings.Pools {
		settings.Pools[i].Keys = slices.DeleteFunc(settings.Pools[i].Keys, func(id string) bool {
			return !slices.ContainsFunc(keys, func(key model.APIKey) bool { return key.ID == id })
		})
	}
	return settings, nil
}

// states puts to each pool its accounts that the vault holds, counted by kind, and its keys.
func (s *NamedPoolService) states(ctx context.Context, pools []model.NamedPool, filings []model.PoolFiling) ([]model.NamedPoolState, error) {
	members, err := s.pools.Members(ctx)
	if err != nil {
		return nil, err
	}
	authorized, err := s.pools.Keys(ctx)
	if err != nil {
		return nil, err
	}
	states := make([]model.NamedPoolState, 0, len(pools))
	for _, pool := range pools {
		state := model.NamedPoolState{Pool: pool, Kinds: []model.PoolKindCount{{Kind: model.KindClaude}, {Kind: model.KindCodex}}}
		for _, filing := range filings {
			if !slices.ContainsFunc(members, func(m model.PoolMember) bool { return m.PoolID == pool.ID && m.AccountID == filing.ID }) {
				continue
			}
			state.Accounts = append(state.Accounts, filing.ID)
			for i := range state.Kinds {
				if state.Kinds[i].Kind == filing.Kind {
					state.Kinds[i].Accounts++
					if filing.Ready {
						state.Kinds[i].Ready++
					}
				}
			}
		}
		for _, key := range authorized {
			if key.PoolID == pool.ID {
				state.Keys = append(state.Keys, key.APIKeyID)
			}
		}
		states = append(states, state)
	}
	return states, nil
}

// Create makes a named pool; model.ErrConflict for a name taken.
func (s *NamedPoolService) Create(ctx context.Context, name, title string) (*model.NamedPoolState, error) {
	who, err := s.admin(ctx)
	if err != nil {
		return nil, err
	}
	if !poolNamePattern.MatchString(name) {
		return nil, model.Invalid("a pool's name is 1 to 63 characters of a-z 0-9 -, neither first nor last a -")
	}
	if title, err = poolTitle(title); err != nil {
		return nil, err
	}
	pool := model.NamedPool{ID: uuid.NewString(), Name: name, Title: title, CreatedBy: who, CreatedAt: s.now()}
	if err := s.pools.Create(ctx, &pool); err != nil {
		return nil, err
	}
	auditnote.Note(ctx, "made the named pool %s", name)
	return s.state(ctx, pool)
}

// Rename sets what the pool is called for people.
func (s *NamedPoolService) Rename(ctx context.Context, id, title string) (*model.NamedPoolState, error) {
	pool, _, err := s.managed(ctx, id)
	if err != nil {
		return nil, err
	}
	if pool.Title, err = poolTitle(title); err != nil {
		return nil, err
	}
	if err := s.pools.SetTitle(ctx, pool.ID, pool.Title); err != nil {
		return nil, err
	}
	auditnote.Note(ctx, "renamed the named pool %s to %s", pool.Name, pool.Title)
	return s.state(ctx, *pool)
}

// Delete removes the pool: its keys and leases reach it no more, and a pool made again under the
// name is another one.
func (s *NamedPoolService) Delete(ctx context.Context, id string) error {
	pool, _, err := s.managed(ctx, id)
	if err != nil {
		return err
	}
	auditnote.Note(ctx, "deleted the named pool %s", pool.Name)
	return s.pools.Delete(ctx, pool.ID)
}

// AddAccount puts the account filed under the id into the pool: model.ErrNotFound when the vault
// holds that id no more, so that an account filed again since the page was read is not put in.
func (s *NamedPoolService) AddAccount(ctx context.Context, id, filingID string) error {
	pool, who, err := s.managed(ctx, id)
	if err != nil {
		return err
	}
	filing, err := s.filing(filingID)
	if err != nil {
		return err
	}
	added, err := s.pools.AddAccount(ctx, &model.PoolMember{PoolID: pool.ID, AccountID: filingID, CreatedBy: who, CreatedAt: s.now()})
	if added {
		auditnote.Note(ctx, "put the account %s into the named pool %s", filing.Name, pool.Name)
	}
	return err
}

// RemoveAccount takes the account out of the pool; no error when it was not in it.
func (s *NamedPoolService) RemoveAccount(ctx context.Context, id, filingID string) error {
	pool, _, err := s.managed(ctx, id)
	if err != nil {
		return err
	}
	removed, err := s.pools.RemoveAccount(ctx, pool.ID, filingID)
	if removed {
		named := filingID
		if filing, err := s.filing(filingID); err == nil {
			named = filing.Name
		}
		auditnote.Note(ctx, "took the account %s out of the named pool %s", named, pool.Name)
	}
	return err
}

// AddKey opens the pool to a key that was made with pools and is not revoked.
func (s *NamedPoolService) AddKey(ctx context.Context, id, keyID string) error {
	pool, who, err := s.managed(ctx, id)
	if err != nil {
		return err
	}
	key, err := s.keys.Get(ctx, keyID)
	if err != nil {
		return err
	}
	if !key.Pooled {
		return model.Invalid("the key was made without pools and never gets one")
	}
	if key.RevokedAt != nil {
		return model.Invalid("the key is revoked")
	}
	added, err := s.pools.AddKey(ctx, &model.PoolKey{PoolID: pool.ID, APIKeyID: keyID, CreatedBy: who, CreatedAt: s.now()})
	if added {
		auditnote.Note(ctx, "opened the named pool %s to the API key %s", pool.Name, key.Name)
	}
	return err
}

// RemoveKey withdraws the pool from the key; no error when the key was not on it.
func (s *NamedPoolService) RemoveKey(ctx context.Context, id, keyID string) error {
	pool, _, err := s.managed(ctx, id)
	if err != nil {
		return err
	}
	key, err := s.keys.Get(ctx, keyID)
	if err != nil {
		return err
	}
	removed, err := s.pools.RemoveKey(ctx, pool.ID, keyID)
	if removed {
		auditnote.Note(ctx, "withdrew the named pool %s from the API key %s", pool.Name, key.Name)
	}
	return err
}

// admin is the acting admin in a browser session, model.ErrForbidden for everybody else: a key must not
// widen a key. The user is read now: a socket's identity may be older than a demotion.
func (s *NamedPoolService) admin(ctx context.Context) (userID string, err error) {
	who, err := acting(ctx)
	if err != nil {
		return "", err
	}
	if !who.Admin || who.KeyID != "" {
		return "", model.ErrForbidden
	}
	user, err := s.users.Get(ctx, who.UserID)
	if errors.Is(err, model.ErrNotFound) {
		return "", model.ErrForbidden
	}
	if err != nil {
		return "", err
	}
	if !user.Active || user.Role != model.RoleAdmin {
		return "", model.ErrForbidden
	}
	return who.UserID, nil
}

// managed is the pool with the id for an admin who changes it, and the admin's user id.
func (s *NamedPoolService) managed(ctx context.Context, id string) (*model.NamedPool, string, error) {
	who, err := s.admin(ctx)
	if err != nil {
		return nil, "", err
	}
	pool, err := s.pools.Get(ctx, id)
	return pool, who, err
}

func (s *NamedPoolService) state(ctx context.Context, pool model.NamedPool) (*model.NamedPoolState, error) {
	filings, err := s.vault.Filings()
	if err != nil {
		return nil, err
	}
	states, err := s.states(ctx, []model.NamedPool{pool}, filings)
	if err != nil {
		return nil, err
	}
	return &states[0], nil
}

func (s *NamedPoolService) filing(id string) (*model.PoolFiling, error) {
	filings, err := s.vault.Filings()
	if err != nil {
		return nil, err
	}
	for _, filing := range filings {
		if filing.ID == id {
			return &filing, nil
		}
	}
	return nil, model.ErrNotFound
}

func poolTitle(title string) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" || utf8.RuneCountInString(title) > poolTitleMaximum {
		return "", model.Invalid("a pool's title has 1 to 100 characters")
	}
	return title, nil
}

// leasePool is the pool a new lease stays in: of a pooled key the one it names, or its only one. A key
// without pools names none. nil for a lease without a pool.
func leasePool(pooled bool, pools []model.NamedPool, named string) (*model.NamedPool, error) {
	if !pooled {
		if named != "" {
			return nil, model.ErrForbidden
		}
		return nil, nil
	}
	if named == "" {
		switch len(pools) {
		case 0:
			return nil, model.ErrForbidden
		case 1:
			return &pools[0], nil
		}
		names := make([]string, len(pools))
		for i, pool := range pools {
			names[i] = pool.Name
		}
		return nil, model.Invalid("the key may use several pools, name one: " + strings.Join(names, ", "))
	}
	for i := range pools {
		if pools[i].Name == named {
			return &pools[i], nil
		}
	}
	return nil, model.ErrForbidden
}
