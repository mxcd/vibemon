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
// the one main passes.
type LeaseMeter interface {
	TakeLeaseUsage() []model.LeaseUsage
	ReturnLeaseUsage(taken []model.LeaseUsage)
	HeldLeaseUsage(ids []string) map[string]model.LeaseUsage
}

// LeaseServiceOptions configures the LeaseService; every field but Clock is required.
type LeaseServiceOptions struct {
	LeaseRepository *repository.LeaseRepository
	UserRepository  *repository.UserRepository
	Meter           LeaseMeter
	UnitOfWork      UnitOfWork
	Clock           Clock
}

// LeaseService mints, extends and revokes lease tokens, reads their usage by label, admits them on
// the proxy and writes the proxy's usage to the database (docs/plan/impl/lease-tokens.md). A token
// belongs to the user of the key that minted it, not to the key: any key of the scope lease of that
// user manages it, and revoking the minting key ends no token.
type LeaseService struct {
	tokens     *repository.LeaseRepository
	users      *repository.UserRepository
	meter      LeaseMeter
	unitOfWork UnitOfWork
	now        Clock
	// flushing is held for writing while the meter's usage moves into the database, from the take to
	// the commit, and for reading by a usage read: a read never sees it in neither place.
	flushing sync.RWMutex
}

// NewLeaseService builds the service.
func NewLeaseService(options *LeaseServiceOptions) (*LeaseService, error) {
	if options == nil || options.LeaseRepository == nil || options.UserRepository == nil || options.Meter == nil || options.UnitOfWork == nil {
		return nil, errors.New("service: LeaseServiceOptions needs the LeaseRepository, the UserRepository, the Meter and the UnitOfWork")
	}
	return &LeaseService{tokens: options.LeaseRepository, users: options.UserRepository, meter: options.Meter,
		unitOfWork: options.UnitOfWork, now: clockOr(options.Clock)}, nil
}

// MintedLeaseToken is a minted token and its text, which exists nowhere else and is answered once.
type MintedLeaseToken struct {
	Token model.LeaseToken
	Text  string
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

// Mint mints a token of the acting user with the label: model.ErrConflict when the user holds
// leaseLiveMaximum tokens whose lease runs and that are not revoked.
func (s *LeaseService) Mint(ctx context.Context, label string, leaseSeconds *int) (*MintedLeaseToken, error) {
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
	// ponytail: count, then insert: two mints at once on PostgreSQL can pass the bound by one each.
	// It bounds what a leaked key can hold, not money; a lock on the user's row if it ever matters.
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
	if err := s.tokens.Create(ctx, &token); err != nil {
		return nil, err
	}
	auditnote.Note(ctx, "minted a lease token labelled %s", label)
	return &MintedLeaseToken{Token: token, Text: LeaseTokenPrefix + token.ID + "." + encodedSecret}, nil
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
// is model.ErrConflict.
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
	if err := s.tokens.Extend(ctx, userID, id, until); errors.Is(err, model.ErrNotFound) {
		return nil, model.ErrConflict // revoked meanwhile
	} else if err != nil {
		return nil, err
	}
	token.LeaseUntil = until
	auditnote.Note(ctx, "extended the lease token labelled %s", token.Label)
	return token, nil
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
	s.flushing.RLock()
	defer s.flushing.RUnlock()
	tokens, written, err := s.tokens.OfLabel(ctx, who.UserID, label)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(tokens))
	for _, token := range tokens {
		ids = append(ids, token.ID)
	}
	held := s.meter.HeldLeaseUsage(ids)
	now := s.now()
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
	for _, token := range tokens {
		add(written[token.ID])
		add(held[token.ID].Lines)
		result.Unmetered += token.Unmetered + held[token.ID].Unmetered
		// ponytail: a request admitted just before a revocation enters its run a moment after it;
		// a read in that moment says final once. The bound is the admission's few milliseconds.
		if !token.Over(now) || held[token.ID].InFlight > 0 {
			result.Final = false
		}
	}
	for _, total := range totals {
		result.Lines = append(result.Lines, *total)
	}
	slices.SortFunc(result.Lines, func(a, b model.LeaseUsageLine) int {
		return strings.Compare(a.Model+"\x00"+a.Kind+"\x00"+a.Billing, b.Model+"\x00"+b.Kind+"\x00"+b.Billing)
	})
	return result, nil
}

// Flush writes the usage the proxy holds into the database. The take and the write are one step for
// a usage read (flushing): the lock is taken once the write's transaction holds its connection and
// given back after the commit, so a read waiting for it never keeps the write from a connection. A
// write that fails gives the usage back to the proxy.
func (s *LeaseService) Flush(ctx context.Context) error {
	var taken []model.LeaseUsage
	return s.unitOfWork.InTransaction(ctx, func(ctx context.Context) error {
		s.flushing.Lock() // given back by the commit or the rollback, whichever ends the transaction
		s.unitOfWork.AfterCommit(ctx, s.flushing.Unlock)
		s.unitOfWork.OnRollback(ctx, func() {
			s.meter.ReturnLeaseUsage(taken)
			s.flushing.Unlock()
		})
		taken = s.meter.TakeLeaseUsage()
		if len(taken) == 0 {
			return nil
		}
		return s.tokens.AddUsage(ctx, taken)
	})
}

// DeleteExpired deletes the tokens whose lease ran out leaseKeep ago, with their usage.
func (s *LeaseService) DeleteExpired(ctx context.Context) (int, error) {
	return s.tokens.DeleteBefore(ctx, s.now().Add(-leaseKeep))
}

// ResolveForProxy is the user, id and lease of a presented lease token for the proxy: a malformed,
// unknown, wrong or revoked token and one of a deactivated user are auth.ErrUnauthenticated,
// ErrLeaseLapsed one whose lease ran out. The token text never appears in an error.
func (s *LeaseService) ResolveForProxy(ctx context.Context, text string) (userID, tokenID string, leaseUntil time.Time, err error) {
	id, secret, ok := parseSecret(LeaseTokenPrefix, text)
	if !ok {
		return "", "", time.Time{}, refusedKey("malformed lease token")
	}
	token, err := s.tokens.Get(ctx, id)
	if errors.Is(err, model.ErrNotFound) {
		return "", "", time.Time{}, refusedKey("unknown lease token")
	}
	if err != nil {
		return "", "", time.Time{}, err
	}
	if subtle.ConstantTimeCompare([]byte(secretHash(secret)), []byte(token.SecretHash)) != 1 {
		return "", "", time.Time{}, refusedKey("wrong lease token")
	}
	if token.RevokedAt != nil {
		return "", "", time.Time{}, refusedKey("revoked lease token")
	}
	user, err := s.users.Get(ctx, token.UserID)
	if err != nil {
		return "", "", time.Time{}, err
	}
	if !user.Active {
		return "", "", time.Time{}, refusedKey("user deactivated")
	}
	if token.Over(s.now()) {
		return "", "", time.Time{}, ErrLeaseLapsed
	}
	return token.UserID, token.ID, token.LeaseUntil, nil
}

// LooksLikeLeaseToken reports whether text has a lease token's shape, for the proxy's admission.
func LooksLikeLeaseToken(text string) bool {
	_, _, ok := parseSecret(LeaseTokenPrefix, text)
	return ok
}
