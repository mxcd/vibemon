package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The two credentials of serve's proxy, both its users': an API key with the inference scope (plan
// D9) and a lease token a client minted for a unit of work (docs/plan/impl/lease-tokens.md). Each
// sends a harness's requests on the accounts its user may use. Each key's session is a run of its
// own, keyed by the key and the session id Claude Code names, so a session keeps its account; a
// request without a session id (codex) runs as the key's "default" session. A lease token is one run:
// the run's id is the token's.

// KeyAdmission is how serve learns about users' keys and lease tokens; cmd/vibemon wires it to the
// database.
type KeyAdmission struct {
	// LooksLikeKey reports whether a presented credential has the form of a user's API key.
	LooksLikeKey func(text string) bool
	// Resolve answers what the key grants, ErrKeyRefused for a key that is unknown, revoked, expired
	// or of a deactivated user, ErrKeyNotForInference for one without the inference scope.
	Resolve func(ctx context.Context, text string) (KeyGrant, error)
	// LooksLikeLease reports whether a presented credential has the form of a lease token.
	LooksLikeLease func(text string) bool
	// ResolveLease answers what the token grants, ErrKeyRefused for a token that is unknown, revoked
	// or of a deactivated user, ErrLeasePool for one whose pool it may not use any more, ErrLeaseLapsed
	// for one whose lease ran out.
	ResolveLease func(ctx context.Context, text string) (LeaseGrant, error)
	// Usable answers the accounts the user may send with; nil for every account (an admin).
	Usable func(ctx context.Context, userID string) (map[string]bool, error)
	// KeyPoolAccounts answers the filing ids (Account.ID) of a pool's accounts if the key may use it now,
	// credential and authorization asked in the same read; LeasePoolAccounts the same for the lease with
	// the id. An empty pool is an empty map, never nil; may not is ErrPoolClosed or ErrLeasePool.
	KeyPoolAccounts   func(ctx context.Context, poolID, keyID string) (map[string]bool, error)
	LeasePoolAccounts func(ctx context.Context, poolID, leaseID string) (map[string]bool, error)
}

// PoolRef is a named pool of accounts: ID decides, Name is for people.
type PoolRef struct{ ID, Name string }

// KeyGrant is what a key resolves to. A pooled key reaches the accounts of its pools and no others:
// without any, nothing.
type KeyGrant struct {
	UserID, KeyID string
	Pooled        bool
	Pools         []PoolRef // sorted by name
}

// LeaseGrant is what a lease token resolves to.
type LeaseGrant struct {
	UserID, TokenID string
	Until           time.Time
	Pool            *PoolRef // nil: a lease without a pool
}

// The refusals of a key or a lease token.
var (
	ErrKeyRefused         = errors.New("API key refused")
	ErrKeyNotForInference = errors.New("API key without the inference scope")
	ErrLeaseLapsed        = errors.New("the lease token's lease ran out")
	ErrLeasePool          = errors.New("the lease's pool may not be used any more")
	ErrPoolClosed         = errors.New("the key may not use the pool any more")
)

// poolHeader names the pool of a request; it never goes upstream.
const poolHeader = "X-Vibemon-Pool"

// namedPool is the pool the request names, "" for none; ok is false for more than one header.
func namedPool(header http.Header) (name string, ok bool) {
	switch values := header.Values(poolHeader); len(values) {
	case 0:
		return "", true
	case 1:
		return values[0], true
	}
	return "", false
}

const poolHeaderTwice = "send one " + poolHeader + " header"

// poolOfKey is the pool a request with a key runs in, nil for a key without pools, else the reason
// and message of the refusal.
func poolOfKey(grant KeyGrant, named string) (pool *PoolRef, reason, message string) {
	if !grant.Pooled {
		grant.Pools = nil
	}
	switch {
	case named != "":
		for _, p := range grant.Pools {
			if p.Name == named {
				return &p, "", ""
			}
		}
	case !grant.Pooled:
		return nil, "", ""
	case len(grant.Pools) == 1:
		return &grant.Pools[0], "", ""
	case len(grant.Pools) > 1:
		names := make([]string, len(grant.Pools))
		for i, p := range grant.Pools {
			names[i] = p.Name
		}
		return nil, "pool-unnamed", refusals["pool-unnamed"].message + ": " + strings.Join(names, ", ")
	}
	return nil, "pool", refusals["pool"].message
}

// runToken is the run an admitted request belongs to, carried in its context to the proxy: a key's
// session (keyWorker) or a lease token's id, and until when the run counts as live.
type runToken struct {
	Worker  string
	Expires time.Time
	Pool    *PoolRef // the pool the request runs in, nil for none
	ID      string   // of this one request, under which the store is told of it
	// What must still be allowed to use Pool when its accounts are read: a key, or a lease.
	KeyID, LeaseID string
}

type runTokenKey struct{}

// keyRunIdle is how long a key's run lives after its last request: then it is over.
const keyRunIdle = 24 * time.Hour

// usableFor caches a user's usable accounts briefly: pick runs per request and per move, and a share
// taken back reaches the next request at most this late.
const usableFor = 5 * time.Second

// AdmitKeys lets users' API keys through the public listener.
func (s *Serve) AdmitKeys(admission *KeyAdmission) { s.server.keys = admission }

// ForgetUsable drops every cached list of usable accounts: a share, an owner or a role changed, and
// the next request of every key asks again (review round 1, finding 20).
func (s *Serve) ForgetUsable() {
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	clear(s.server.usable)
	s.server.usableGeneration++
}

// presentedCredential is what a request authenticates with: a bearer, else x-api-key.
func presentedCredential(header http.Header) string {
	if bearer, ok := strings.CutPrefix(header.Get("Authorization"), "Bearer "); ok && bearer != "" {
		return strings.TrimSpace(bearer)
	}
	return strings.TrimSpace(header.Get("X-Api-Key"))
}

// keyWorker is the run id of a key's session: the session id hashed, since a client chose it and it
// becomes a map key and a log field.
func keyWorker(keyID, session string) string {
	if session == "" {
		session = "default"
	}
	sum := sha256.Sum256([]byte(session))
	return "key:" + keyID + ":" + hex.EncodeToString(sum[:8])
}

// serveKey admits a request that came with a user's key, then sends it on as a run's.
func (s *server) serveKey(w http.ResponseWriter, r *http.Request, harness, text string) {
	grant, err := s.keys.Resolve(r.Context(), text)
	switch {
	case errors.Is(err, ErrKeyNotForInference):
		s.refuse(w, r, harness, "key-scope", nil)
		return
	case errors.Is(err, ErrKeyRefused):
		s.refuse(w, r, harness, "key", nil)
		return
	case err != nil:
		log.Printf("vibemon serve: a key could not be read: %v", err)
		s.refuse(w, r, harness, "key-unread", nil)
		return
	}
	tok := &runToken{Worker: keyWorker(grant.KeyID, r.Header.Get("X-Claude-Code-Session-Id")), Expires: s.now().Add(keyRunIdle), ID: uuid.NewString()}
	named, once := namedPool(r.Header)
	if !once {
		s.refuseWith(w, r, harness, "pool-unnamed", tok, 0, poolHeaderTwice)
		return
	}
	pool, reason, message := poolOfKey(grant, named)
	if reason != "" {
		s.refuseWith(w, r, harness, reason, tok, 0, message)
		return
	}
	if pool != nil {
		// A run of its own per pool: all codex sessions of a key share "default" and would otherwise
		// move back and forth between two pools.
		tok.Pool, tok.Worker, tok.KeyID = pool, tok.Worker+":"+pool.ID, grant.KeyID
	}
	s.serveRun(w, r, harness, tok, func() string { return s.enterAs(tok, grant.UserID, grant.KeyID) })
}

// leaseRefusal is the refusal of what ResolveLease answered: a lapsed lease is a retryable 503, a
// revoked or unknown token and a pool that is closed to it a 401, a token that could not be read a
// 503 to send again.
func leaseRefusal(err error) string {
	switch {
	case errors.Is(err, ErrLeasePool):
		return "lease-pool"
	case errors.Is(err, ErrLeaseLapsed):
		return "lapsed"
	case errors.Is(err, ErrKeyRefused):
		return "token"
	}
	return "lease-unread"
}

// serveLease admits a request that came with a lease token, then sends it on as the token's run,
// refusing it before anything goes upstream when the token does not check out. The token is checked
// again once the request counts as in flight: a usage read takes the tokens from the database first
// and what is in flight second, so a request admitted before a revocation is either in flight for
// that read (not final) or sees the revocation here and sends nothing. The pool of that second answer
// is the request's.
func (s *server) serveLease(w http.ResponseWriter, r *http.Request, harness, text string) {
	grant, err := s.keys.ResolveLease(r.Context(), text)
	if err != nil {
		if refusal := leaseRefusal(err); refusal == "lease-unread" {
			log.Printf("vibemon serve: a lease token could not be read: %v", err)
		}
		s.refuse(w, r, harness, leaseRefusal(err), nil)
		return
	}
	tok := &runToken{Worker: grant.TokenID, Expires: grant.Until, ID: uuid.NewString()}
	named, once := namedPool(r.Header)
	if !once {
		s.refuseWith(w, r, harness, "pool-unnamed", tok, 0, poolHeaderTwice)
		return
	}
	s.serveRun(w, r, harness, tok, func() string {
		if refusal := s.enterLease(tok, grant.UserID); refusal != "" {
			return refusal
		}
		again, err := s.keys.ResolveLease(r.Context(), text)
		refusal := ""
		switch {
		case err != nil:
			refusal = leaseRefusal(err)
		case named != "" && (again.Pool == nil || again.Pool.Name != named):
			refusal = "pool"
		}
		if refusal != "" {
			s.leave(tok)
			return refusal
		}
		tok.Pool, tok.LeaseID = again.Pool, grant.TokenID
		s.notePool(tok)
		return ""
	})
}

// notePool records on the run which pool it is in, for the dashboard.
func (s *server) notePool(tok *runToken) {
	if tok.Pool == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.runs[tok.Worker]; r != nil {
		r.Pool, s.dirty = tok.Pool.Name, true
	}
}

// serveRun is the admission both credentials share once they checked out: the path, the body's
// size, the run's bounds (enter answers a refusal's reason, "" to go on), the accounts the request
// may use; then the request goes on without the credential and the pool's name.
func (s *server) serveRun(w http.ResponseWriter, r *http.Request, harness string, tok *runToken, enter func() string) {
	reason := ""
	switch {
	case harness == kindCodex && r.Header.Get("Upgrade") != "":
		reason = "websocket"
	case !allowed[harness][r.Method+" "+r.URL.EscapedPath()]:
		reason = "path"
	case r.ContentLength > retryBodyMax:
		reason = "body"
	}
	if reason != "" {
		s.refuse(w, r, harness, reason, tok)
		return
	}
	if refusal := enter(); refusal != "" {
		s.refuse(w, r, harness, refusal, tok)
		return
	}
	defer s.leave(tok)
	// Before the body (review round 7): a user without an account is answered without reading it.
	placeable, err := s.placeableFor(r.Context(), *tok)
	if err != nil {
		var none *noAccountError
		switch {
		case errors.Is(err, ErrPoolClosed):
			s.refuse(w, r, harness, "pool", tok)
		case errors.Is(err, ErrLeasePool):
			s.refuse(w, r, harness, "lease-pool", tok)
		case tok.Pool != nil && !errors.As(err, &none):
			log.Printf("vibemon serve: %s %s: the accounts of pool %s could not be read: %v", r.Method, logPath(r), tok.Pool.Name, err)
			s.refuse(w, r, harness, "key-unread", tok)
		default:
			s.proxyError(w, r, *tok, err)
		}
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, retryBodyMax)
	r.Header.Del("Authorization") // the credential never goes upstream: attempt sets the account's
	r.Header.Del("X-Api-Key")
	r.Header.Del(poolHeader)
	ctx := context.WithValue(r.Context(), runTokenKey{}, *tok)
	s.backend.ServeHTTP(w, r.WithContext(context.WithValue(ctx, placementKey{}, placement{placeable})))
}

// placementKey carries the accounts serveKey found a request may be placed on to RoundTrip, so a
// request asks once (a lookup older than a ForgetUsable is never cached, so a second one would ask
// the database again).
type placementKey struct{}

type placement struct{ placeable func(a *Account) bool }

// placeableFor is what the request found before its body, else the accounts of its pool, else the
// user's: a request that did not come through serveKey still asks.
func (s *server) placeableFor(ctx context.Context, tok runToken) (func(a *Account) bool, error) {
	if p, ok := ctx.Value(placementKey{}).(placement); ok {
		return p.placeable, nil
	}
	if tok.Pool != nil {
		return s.poolPlaceable(ctx, tok)
	}
	return s.placeable(ctx, tok.Worker)
}

// poolPlaceable is what a run in a pool may be placed on: the filings the pool holds, whoever owns
// them, if the key or lease may still use the pool. Read for every request, never cached, so a change
// holds from the next request on.
func (s *server) poolPlaceable(ctx context.Context, tok runToken) (func(a *Account) bool, error) {
	var members map[string]bool
	var err error
	if tok.LeaseID != "" {
		members, err = s.keys.LeasePoolAccounts(ctx, tok.Pool.ID, tok.LeaseID)
	} else {
		members, err = s.keys.KeyPoolAccounts(ctx, tok.Pool.ID, tok.KeyID)
	}
	switch {
	case err != nil:
		return nil, err
	case members == nil:
		return nil, errors.New("no answer for the pool's accounts")
	case len(members) == 0:
		return nil, &noAccountError{}
	}
	return func(a *Account) bool { return a.ID != "" && members[a.ID] }, nil
}

// enterAs is enter for a key's run: the run records its user and key, and lives keyRunIdle after
// its last request. It answers the refusal's reason, "" when the request may go on: user-busy when
// the user's keys have userInflight requests in flight, key-runs above the key's bound of live runs
// (keyRuns),
// run-busy when the session has runInflight in flight.
func (s *server) enterAs(tok *runToken, userID, keyID string) string {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	// First, so a refused request makes no run: one user's keys never take more than their share of
	// the server's maxInflight, whatever their bodies or answers take (review round 7).
	if s.userInflight[userID] >= s.cfg.UserInflight {
		return "user-busy"
	}
	r := s.runs[tok.Worker]
	// A new run, and one that comes back after it went idle, count against the key's bound (review
	// round 2, I); a live one goes on.
	if r == nil || !s.liveLocked(r, now) {
		live := 0
		for worker, other := range s.runs {
			if worker != tok.Worker && other.APIKeyID == keyID && s.liveLocked(other, now) {
				live++
			}
		}
		if live >= s.cfg.KeyRuns {
			return "key-runs"
		}
	}
	if r == nil {
		r = &run{UserID: userID, APIKeyID: keyID, FirstAt: now}
		s.runs[tok.Worker] = r
	}
	if r.inflight-r.earlier >= s.cfg.RunInflight {
		return "run-busy"
	}
	r.inflight++
	s.userInflight[userID]++
	if tok.Pool != nil {
		r.Pool = tok.Pool.Name
	}
	r.Expires, r.LastAt, s.dirty = now.Add(keyRunIdle).Unix(), now, true
	defer tellChangeHooks()
	return ""
}

// enterLease is enter for a lease token's run: runInflight requests in flight per token and the
// server's maxInflight bound it, never userInflight (every token of a factory belongs to one user,
// which would cap the whole factory at it) nor keyRuns (the bound of 256 live tokens per user
// replaces it). It answers run-busy, or "" when the request may go on.
func (s *server) enterLease(tok *runToken, userID string) string {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runs[tok.Worker]
	if r == nil {
		r = &run{FirstAt: now}
		s.runs[tok.Worker] = r
	}
	if r.inflight-r.earlier >= s.cfg.RunInflight {
		return "run-busy"
	}
	r.inflight++
	r.UserID, r.Lease = userID, true // also on a record left without them
	r.Expires, r.LastAt, s.dirty = tok.Expires.Unix(), now, true
	defer tellChangeHooks()
	return ""
}

// usableAccounts is a user's usable accounts as Usable last answered them.
type usableAccounts struct {
	every    bool
	accounts map[string]bool
	until    time.Time
}

// placeable is what a run may be placed on: nil (every account) for an admin's key or token, the
// user's usable accounts otherwise. An error when they cannot be read refuses the request rather
// than place it on an account the user may not use; a user without any is a noAccountError.
func (s *server) placeable(ctx context.Context, worker string) (func(a *Account) bool, error) {
	s.mu.Lock()
	userID := ""
	if r := s.runs[worker]; r != nil {
		userID = r.UserID
	}
	cached, ok := s.usable[userID]
	generation := s.usableGeneration
	s.mu.Unlock()
	if userID == "" || s.keys == nil {
		return nil, nil
	}
	if !ok || !s.now().Before(cached.until) {
		accounts, err := s.keys.Usable(ctx, userID)
		if err != nil {
			return nil, err
		}
		cached = usableAccounts{every: accounts == nil, accounts: accounts, until: s.now().Add(usableFor)}
		s.mu.Lock()
		// A lookup that began before a ForgetUsable is used for this request and never cached: the next
		// request asks again (review round 2, I).
		if s.usableGeneration == generation {
			s.usable[userID] = cached
		}
		s.mu.Unlock()
	}
	switch {
	case cached.every:
		return nil, nil
	case len(cached.accounts) == 0:
		return nil, &noAccountError{}
	}
	return func(a *Account) bool { return cached.accounts[a.UUID] }, nil
}
