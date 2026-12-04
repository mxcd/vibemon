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
	// Resolve answers the key's user and id, ErrKeyRefused for a key that is unknown, revoked,
	// expired or of a deactivated user, ErrKeyNotForInference for one without the inference scope.
	Resolve func(ctx context.Context, text string) (userID, keyID string, err error)
	// LooksLikeLease reports whether a presented credential has the form of a lease token.
	LooksLikeLease func(text string) bool
	// ResolveLease answers the token's user, id and lease, ErrKeyRefused for a token that is unknown,
	// revoked or of a deactivated user, ErrLeaseLapsed for one whose lease ran out.
	ResolveLease func(ctx context.Context, text string) (userID, tokenID string, leaseUntil time.Time, err error)
	// Usable answers the accounts the user may send with; nil for every account (an admin).
	Usable func(ctx context.Context, userID string) (map[string]bool, error)
}

// The refusals of a key or a lease token.
var (
	ErrKeyRefused         = errors.New("API key refused")
	ErrKeyNotForInference = errors.New("API key without the inference scope")
	ErrLeaseLapsed        = errors.New("the lease token's lease ran out")
)

// runToken is the run an admitted request belongs to, carried in its context to the proxy: a key's
// session (keyWorker) or a lease token's id, and until when the run counts as live.
type runToken struct {
	Worker  string
	Expires time.Time
}

type runTokenKey struct{}

// keyRunIdle is how long a key's run lives after its last request: then it is over.
const keyRunIdle = 24 * time.Hour

// keyRunsMaximum bounds the live runs of one key (review round 1, finding 19): every new session id
// makes a run, and a run fills an account's share of live runs and lives in runs.json. It bounds how
// many sessions a key keeps, not how much it sends: what a user's keys have in flight together is
// bounded by userInflight (review round 7), and one session's by runInflight.
const keyRunsMaximum = 32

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
	userID, keyID, err := s.keys.Resolve(r.Context(), text)
	switch {
	case errors.Is(err, ErrKeyNotForInference):
		s.refuse(w, r, harness, "key-scope", nil)
		return
	case err != nil:
		s.refuse(w, r, harness, "key", nil)
		return
	}
	session := r.Header.Get("X-Claude-Code-Session-Id")
	tok := runToken{Worker: keyWorker(keyID, session), Expires: s.now().Add(keyRunIdle)}
	s.serveRun(w, r, harness, tok, func() string { return s.enterAs(tok, userID, keyID) })
}

// leaseRefusal is the refusal of what ResolveLease answered: a lapsed lease is a retryable 503, a
// revoked or unknown token a 401, a token that could not be read a 503 to send again.
func leaseRefusal(err error) string {
	switch {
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
// that read (not final) or sees the revocation here and sends nothing.
func (s *server) serveLease(w http.ResponseWriter, r *http.Request, harness, text string) {
	userID, tokenID, leaseUntil, err := s.keys.ResolveLease(r.Context(), text)
	if err != nil {
		if refusal := leaseRefusal(err); refusal == "lease-unread" {
			log.Printf("vibemon serve: %s %s: the lease token could not be read: %v", r.Method, logPath(r), err)
		}
		s.refuse(w, r, harness, leaseRefusal(err), nil)
		return
	}
	tok := runToken{Worker: tokenID, Expires: leaseUntil}
	s.serveRun(w, r, harness, tok, func() string {
		if refusal := s.enterLease(tok, userID); refusal != "" {
			return refusal
		}
		if _, _, _, err := s.keys.ResolveLease(r.Context(), text); err != nil {
			s.leave(tok.Worker)
			return leaseRefusal(err)
		}
		return ""
	})
}

// serveRun is the admission both credentials share once they checked out: the path, the body's
// size, the run's bounds (enter answers a refusal's reason, "" to go on), the accounts the user may
// use; then the request goes on without the credential.
func (s *server) serveRun(w http.ResponseWriter, r *http.Request, harness string, tok runToken, enter func() string) {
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
		s.refuse(w, r, harness, reason, &tok)
		return
	}
	if refusal := enter(); refusal != "" {
		s.refuse(w, r, harness, refusal, &tok)
		return
	}
	defer s.leave(tok.Worker)
	// Before the body (review round 7): a user without an account is answered without reading it.
	placeable, err := s.placeable(r.Context(), tok.Worker)
	if err != nil {
		s.proxyError(w, r, tok, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, retryBodyMax)
	r.Header.Del("Authorization") // the credential never goes upstream: attempt sets the account's
	r.Header.Del("X-Api-Key")
	ctx := context.WithValue(r.Context(), runTokenKey{}, tok)
	s.backend.ServeHTTP(w, r.WithContext(context.WithValue(ctx, placementKey{}, placement{placeable})))
}

// placementKey carries the accounts serveKey found a request may be placed on to RoundTrip, so a
// request asks once (a lookup older than a ForgetUsable is never cached, so a second one would ask
// the database again).
type placementKey struct{}

type placement struct{ placeable func(key string) bool }

// placeableFor is what the request found before its body, else placeable: a request that did not
// come through serveKey still asks.
func (s *server) placeableFor(ctx context.Context, worker string) (func(key string) bool, error) {
	if p, ok := ctx.Value(placementKey{}).(placement); ok {
		return p.placeable, nil
	}
	return s.placeable(ctx, worker)
}

// enterAs is enter for a key's run: the run records its user and key, and lives keyRunIdle after
// its last request. It answers the refusal's reason, "" when the request may go on: user-busy when
// the user's keys have userInflight requests in flight, key-runs above the key's bound of live runs,
// run-busy when the session has runInflight in flight.
func (s *server) enterAs(tok runToken, userID, keyID string) string {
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
		if live >= keyRunsMaximum {
			return "key-runs"
		}
	}
	if r == nil {
		r = &run{UserID: userID, APIKeyID: keyID, FirstAt: now}
		s.runs[tok.Worker] = r
	}
	if r.inflight >= s.cfg.RunInflight {
		return "run-busy"
	}
	r.inflight++
	s.userInflight[userID]++
	r.Expires, r.LastAt, s.dirty = now.Add(keyRunIdle).Unix(), now, true
	defer tellChangeHooks()
	return ""
}

// enterLease is enter for a lease token's run: runInflight requests in flight per token and the
// server's maxInflight bound it, never userInflight (every token of a factory belongs to one user,
// which would cap the whole factory at it) nor keyRunsMaximum (the bound of 256 live tokens per user
// replaces it). It answers run-busy, or "" when the request may go on.
func (s *server) enterLease(tok runToken, userID string) string {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runs[tok.Worker]
	if r == nil {
		r = &run{FirstAt: now}
		s.runs[tok.Worker] = r
	}
	if r.inflight >= s.cfg.RunInflight {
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
func (s *server) placeable(ctx context.Context, worker string) (func(key string) bool, error) {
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
	return func(key string) bool { return cached.accounts[key] }, nil
}
