package service

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mxcd/vibemon/internal/auditnote"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
)

// LeaseTokenPrefix starts every lease token. Its form is part of the contract: a client redacts a
// token by it when it no longer holds its value (vmt_, the id as 32 lowercase hexadecimal digits, a
// dot, 43 base64url characters), the form of a key with its own prefix.
const LeaseTokenPrefix = "vmt_"

// The lease's bounds, the bound of live tokens per user, and how long a token and its usage are kept
// after its lease ran out (a revocation ends the lease).
const (
	leaseDefault     = 900
	leaseMinimum     = 60
	leaseMaximum     = 3600
	leaseLiveMaximum = 256
	leaseKeep        = 90 * 24 * time.Hour
)

// labelPattern is what a client may label a token with: opaque to vibemon.
var labelPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,200}$`)

// ErrLeaseLapsed is the proxy's refusal of a token whose lease ran out and that is not revoked: the
// client may revive it, so it is no refused credential.
var ErrLeaseLapsed = errors.New("the lease token's lease ran out")

// LeaseMeter is what the proxy holds of the lease tokens' usage before it is written: *core.Serve is
// the one main passes. A batch it answers stays its own until acknowledged, and it answers the same
// batch again until then (core.Serve.TakeLeaseBatch).
type LeaseMeter interface {
	TakeLeaseBatch() (model.LeaseBatch, error)
	AckLeaseBatch(id string)
	HeldLeaseUsage(ids []string) (map[string]model.LeaseUsage, []model.LeaseBatch)
	// Active says whether this process is still the one that serves; once false it stays false.
	Active() bool
}

// usageReadWait bounds how long a usage read waits for a flush: a read on PostgreSQL holds its
// transaction's connection meanwhile, and the flush needs one of the same pool, so a read that would
// wait longer gives its connection back with model.ErrBusy and the client asks again.
var usageReadWait = 5 * time.Second

// LeaseServiceOptions configures the LeaseService; every field but Clock is required.
type LeaseServiceOptions struct {
	LeaseRepository *repository.LeaseRepository
	UserRepository  *repository.UserRepository
	Meter           LeaseMeter
	// NamedPools says which named pools a key and a lease may use.
	NamedPools *NamedPoolService
	Clock      Clock
}

// LeaseService mints, extends and revokes lease tokens, reads their usage by label, admits them on
// the proxy and writes the proxy's usage to the database (docs/plan/impl/lease-tokens.md). A token
// belongs to the user of the key that minted it, not to the key: any key of the scope lease of that
// user manages it, and revoking the minting key ends no token.
type LeaseService struct {
	tokens *repository.LeaseRepository
	users  *repository.UserRepository
	meter  LeaseMeter
	pools  *NamedPoolService
	now    Clock
	// flushing is held for writing by a flush, from the take to the acknowledgement, and for reading
	// by a usage read: a read sees each batch in exactly one place. A flush takes it before it takes a
	// connection (a read on SQLite holds none while it waits; one on PostgreSQL waits usageReadWait at
	// most), so neither waits for the other in a circle.
	flushing sync.RWMutex
}

// NewLeaseService builds the service.
func NewLeaseService(options *LeaseServiceOptions) (*LeaseService, error) {
	if options == nil || options.LeaseRepository == nil || options.UserRepository == nil || options.Meter == nil || options.NamedPools == nil {
		return nil, errors.New("service: LeaseServiceOptions needs the LeaseRepository, the UserRepository, the Meter and the NamedPools")
	}
	return &LeaseService{tokens: options.LeaseRepository, users: options.UserRepository, meter: options.Meter,
		pools: options.NamedPools, now: clockOr(options.Clock)}, nil
}

// MintedLeaseToken is a minted token and its text, which exists nowhere else and is answered once.
// Pool is the name of the lease's named pool, empty without one.
type MintedLeaseToken struct {
	Token model.LeaseToken
	Text  string
	Pool  string
}

// leaseFor is the lease of leaseSeconds from now: 900 when absent, 60 to 3600.
func (s *LeaseService) leaseFor(leaseSeconds *int) (time.Time, error) {
	seconds := leaseDefault
	if leaseSeconds != nil {
		seconds = *leaseSeconds
	}
	if seconds < leaseMinimum || seconds > leaseMaximum {
		return time.Time{}, model.Invalid("leaseSeconds is 60 to 3600")
	}
	return s.now().Add(time.Duration(seconds) * time.Second), nil
}

// Mint mints a token of the acting user with the label. A pooled key's lease stays in the named pool,
// or in the key's only one when pool is empty. model.ErrForbidden for a pool the key may not use, model.ErrConflict when the user holds
// leaseLiveMaximum tokens whose lease runs and that are not revoked.
func (s *LeaseService) Mint(ctx context.Context, label, pool string, leaseSeconds *int) (*MintedLeaseToken, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, err
	}
	if !labelPattern.MatchString(label) {
		return nil, model.Invalid("a label is 1 to 200 characters of A-Z a-z 0-9 . _ : -")
	}
	until, err := s.leaseFor(leaseSeconds)
	if err != nil {
		return nil, err
	}
	pooled, pools, err := s.pools.OfKey(ctx, who.KeyID)
	if err != nil {
		return nil, err
	}
	chosen, err := leasePool(pooled, pools, pool)
	if err != nil {
		return nil, err
	}
	// The user's row is locked until the mutation commits: two mints of one user count and insert one
	// after the other (SQLite's write lock serializes them anyway).
	if err := s.tokens.LockOwner(ctx, who.UserID); err != nil {
		return nil, err
	}
	live, err := s.tokens.CountLive(ctx, who.UserID, s.now())
	if err != nil {
		return nil, err
	}
	if live >= leaseLiveMaximum {
		return nil, model.ErrConflict
	}
	id, secret := make([]byte, keyIDBytes), make([]byte, keySecretBytes)
	rand.Read(id)
	rand.Read(secret)
	encodedSecret := base64.RawURLEncoding.EncodeToString(secret)
	token := model.LeaseToken{ID: hex.EncodeToString(id), UserID: who.UserID, Label: label, SecretHash: secretHash(encodedSecret),
		CreatedAt: s.now(), LeaseUntil: until}
	minted := &MintedLeaseToken{Text: LeaseTokenPrefix + token.ID + "." + encodedSecret}
	if chosen != nil {
		token.PoolID, minted.Pool = chosen.ID, chosen.Name
	}
	if err := s.tokens.Create(ctx, &token); err != nil {
		return nil, err
	}
	minted.Token = token
	if minted.Pool != "" {
		auditnote.Note(ctx, "minted a lease token labelled %s in the named pool %s", label, minted.Pool)
	} else {
		auditnote.Note(ctx, "minted a lease token labelled %s", label)
	}
	return minted, nil
}

// own is the acting user's token with the id: model.ErrNotFound for an unknown id or another user's.
func (s *LeaseService) own(ctx context.Context, id string) (*model.LeaseToken, string, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, "", err
	}
	token, err := s.tokens.Get(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if token.UserID != who.UserID {
		return nil, "", model.ErrNotFound
	}
	return token, who.UserID, nil
}

// Extend sets the token's lease to leaseSeconds from now, also for a token whose lease ran out: it is
// revived, outside the bound of live tokens (that bounds what a user mints; refusing a revival would
// turn capacity into a cut session, and the same key could mint a new token anyway). A revoked token
// is model.ErrConflict. A key without pools extends a lease without one, a pooled key a lease of a pool
// it is authorized on; every other pairing is model.ErrForbidden.
func (s *LeaseService) Extend(ctx context.Context, id string, leaseSeconds *int) (*model.LeaseToken, error) {
	until, err := s.leaseFor(leaseSeconds)
	if err != nil {
		return nil, err
	}
	token, userID, err := s.own(ctx, id)
	if err != nil {
		return nil, err
	}
	if token.RevokedAt != nil {
		return nil, model.ErrConflict
	}
	if err := s.mayExtend(ctx, token); err != nil {
		return nil, err
	}
	if err := s.tokens.Extend(ctx, userID, id, until); errors.Is(err, model.ErrNotFound) {
		return nil, model.ErrConflict // revoked meanwhile
	} else if err != nil {
		return nil, err
	}
	token.LeaseUntil = until
	auditnote.Note(ctx, "extended the lease token labelled %s", token.Label)
	return token, nil
}

// mayExtend: the calling key and the lease are both without pools, or the key is on the lease's pool.
func (s *LeaseService) mayExtend(ctx context.Context, token *model.LeaseToken) error {
	who, err := acting(ctx)
	if err != nil {
		return err
	}
	pooled, pools, err := s.pools.OfKey(ctx, who.KeyID)
	if err != nil {
		return err
	}
	onPool := slices.ContainsFunc(pools, func(pool model.NamedPool) bool { return pool.ID == token.PoolID })
	if pooled != (token.PoolID != "") || pooled && !onPool {
		return model.ErrForbidden
	}
	return nil
}

// Revoke revokes the token: from the next request on the proxy refuses it; requests in flight end
// with their client and are counted. A token revoked before is no error.
func (s *LeaseService) Revoke(ctx context.Context, id string) error {
	token, userID, err := s.own(ctx, id)
	if err != nil || token.RevokedAt != nil {
		return err
	}
	if err := s.tokens.Revoke(ctx, userID, id, s.now()); err != nil && !errors.Is(err, model.ErrNotFound) {
		return err // ErrNotFound: revoked meanwhile
	}
	auditnote.Note(ctx, "revoked the lease token labelled %s", token.Label)
	return nil
}

// Usage is the usage of every token of the acting user with the label, whatever account answered:
// what the database holds and what the proxy holds unwritten, by model, kind and billing. Final
// while every such token is revoked or lapsed and none has a request in flight; Unmetered counts
// their requests whose usage is not complete. An unknown label is no usage, final.
func (s *LeaseService) Usage(ctx context.Context, label string) (*model.LabelUsage, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, err
	}
	if !labelPattern.MatchString(label) {
		return nil, model.Invalid("a label is 1 to 200 characters of A-Z a-z 0-9 . _ : -")
	}
	if !s.readLock() {
		return nil, model.ErrBusy
	}
	defer s.flushing.RUnlock()
	// The lapse is judged as of now, before what is in flight is read: a request that enters later
	// checks its token again at a later time (core's serveLease), so a lease that has run out at now
	// has run out for it too and it sends nothing.
	now := s.now()
	// The database first, what is in flight second: a request checks its token again once it counts as
	// in flight (core's serveLease), so final never misses one admitted before a revocation.
	tokens, written, err := s.tokens.OfLabel(ctx, who.UserID, label)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(tokens))
	for _, token := range tokens {
		ids = append(ids, token.ID)
	}
	held, batches := s.meter.HeldLeaseUsage(ids)
	result := &model.LabelUsage{Label: label, Final: true}
	type line struct{ model, kind, billing string }
	totals := map[line]*model.LeaseUsageLine{}
	add := func(lines []model.LeaseUsageLine) {
		for _, l := range lines {
			key := line{l.Model, l.Kind, l.Billing}
			total := totals[key]
			if total == nil {
				total = &model.LeaseUsageLine{Model: l.Model, Kind: l.Kind, Billing: l.Billing}
				totals[key] = total
			}
			total.Tokens += l.Tokens
			total.CostMicroUSD += l.CostMicroUSD
			total.Unpriced = total.Unpriced || l.Unpriced
		}
	}
	ofLabel := map[string]bool{}
	for _, id := range ids {
		ofLabel[id] = true
	}
	// A batch not yet acknowledged is the database's already when a crash came between its commit and
	// the acknowledgement: then it counts from there.
	for _, batch := range batches {
		applied, err := s.tokens.BatchApplied(ctx, batch.ID)
		if err != nil {
			return nil, err
		}
		for _, u := range batch.Usage {
			if !applied && ofLabel[u.TokenID] {
				add(u.Lines)
				result.Unmetered += u.Unmetered
			}
		}
	}
	for _, token := range tokens {
		add(written[token.ID])
		add(held[token.ID].Lines)
		result.Unmetered += token.Unmetered + held[token.ID].Unmetered
		if !token.Over(now) || held[token.ID].InFlight > 0 {
			result.Final = false
		}
	}
	for _, total := range totals {
		result.Lines = append(result.Lines, *total)
	}
	// Asked at the end, after the last read: then every read above happened while this process was the
	// active one, and what it holds in flight was all there was.
	if !s.meter.Active() {
		return nil, model.ErrBusy
	}
	slices.SortFunc(result.Lines, func(a, b model.LeaseUsageLine) int {
		return strings.Compare(a.Model+"\x00"+a.Kind+"\x00"+a.Billing, b.Model+"\x00"+b.Kind+"\x00"+b.Billing)
	})
	return result, nil
}

// Flush moves the proxy's lease usage into the database, one batch per call: the batch is applied
// under its id in one transaction (a batch applied before adds nothing) and acknowledged after the
// commit. A batch whose write fails stays the proxy's, and the next call answers it again.
func (s *LeaseService) Flush(ctx context.Context) error {
	s.flushing.Lock()
	defer s.flushing.Unlock()
	batch, err := s.meter.TakeLeaseBatch()
	if err != nil || batch.ID == "" {
		return err
	}
	if err := s.tokens.ApplyBatch(ctx, batch, s.now()); err != nil {
		return err
	}
	s.meter.AckLeaseBatch(batch.ID)
	return nil
}

// readLock takes flushing for a usage read, waiting usageReadWait at most.
func (s *LeaseService) readLock() bool {
	for deadline := time.Now().Add(usageReadWait); ; {
		if s.flushing.TryRLock() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond) // ponytail: a poll; a flush holds the lock for one transaction
	}
}

// DeleteExpired deletes the tokens whose lease ran out leaseKeep ago, with their usage.
func (s *LeaseService) DeleteExpired(ctx context.Context) (int, error) {
	return s.tokens.DeleteBefore(ctx, s.now().Add(-leaseKeep))
}

// ResolveForProxy admits a presented lease token on the proxy: a malformed, unknown, wrong or revoked
// token and one of a deactivated user are auth.ErrUnauthenticated, ErrLeasePool one whose named pool
// may not be used any more, ErrLeaseLapsed one whose lease ran out. The pool is judged first: a client
// waits for a lapsed lease to be extended, which a closed pool would refuse. The token text never
// appears in an error.
func (s *LeaseService) ResolveForProxy(ctx context.Context, text string) (model.LeaseAccess, error) {
	var none model.LeaseAccess
	id, secret, ok := parseSecret(LeaseTokenPrefix, text)
	if !ok {
		return none, refusedKey("malformed lease token")
	}
	token, err := s.tokens.Get(ctx, id)
	if errors.Is(err, model.ErrNotFound) {
		return none, refusedKey("unknown lease token")
	}
	if err != nil {
		return none, err
	}
	if subtle.ConstantTimeCompare([]byte(secretHash(secret)), []byte(token.SecretHash)) != 1 {
		return none, refusedKey("wrong lease token")
	}
	if token.RevokedAt != nil {
		return none, refusedKey("revoked lease token")
	}
	user, err := s.users.Get(ctx, token.UserID)
	if err != nil {
		return none, err
	}
	if !user.Active {
		return none, refusedKey("user deactivated")
	}
	access := model.LeaseAccess{UserID: token.UserID, TokenID: token.ID, Until: token.LeaseUntil}
	if token.PoolID != "" {
		if access.Pool, err = s.pools.OfLease(ctx, token.PoolID, token.UserID); err != nil {
			return none, err
		}
	}
	if token.Over(s.now()) {
		return none, ErrLeaseLapsed
	}
	return access, nil
}

// LooksLikeLeaseToken reports whether text has a lease token's shape, for the proxy's admission.
func LooksLikeLeaseToken(text string) bool {
	_, _, ok := parseSecret(LeaseTokenPrefix, text)
	return ok
}
