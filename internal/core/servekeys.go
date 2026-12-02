package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"
)

// Users' API keys on serve's proxy (plan D9): a key with the inference scope sends a harness's
// requests like a run token does, on the accounts its user may use. Each key's session is a run of
// its own, keyed by the key and the session id Claude Code names, so a session keeps its account as
// a holo run does; a request without a session id (codex) runs as the key's "default" session.

// KeyAdmission is how serve learns about users' keys; cmd/vibemon wires it to the database.
type KeyAdmission struct {
	// LooksLikeKey reports whether a presented credential is a user's API key (and not a run token).
	LooksLikeKey func(text string) bool
	// Resolve answers the key's user and id, ErrKeyRefused for a key that is unknown, revoked,
	// expired or of a deactivated user, ErrKeyNotForInference for one without the inference scope.
	Resolve func(ctx context.Context, text string) (userID, keyID string, err error)
	// Usable answers the accounts the user may send with; nil for every account (an admin).
	Usable func(ctx context.Context, userID string) (map[string]bool, error)
}

// The refusals of a key.
var (
	ErrKeyRefused         = errors.New("API key refused")
	ErrKeyNotForInference = errors.New("API key without the inference scope")
)

// keyRunIdle is how long a key's run lives after its last request: then it is over and goes like an
// ended holo run.
const keyRunIdle = 24 * time.Hour

// keyRunsMaximum bounds the live runs of one key (review round 1, finding 19): every new session id
// makes a run, and a run fills an account's share of live runs and lives in runs.json.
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
	if !s.enterAs(tok, userID, keyID) {
		s.refuse(w, r, harness, "run-busy", &tok)
		return
	}
	defer s.leave(tok.Worker)
	r.Body = http.MaxBytesReader(w, r.Body, retryBodyMax)
	r.Header.Del("Authorization") // the key never goes upstream: attempt sets the account's credential
	r.Header.Del("X-Api-Key")
	s.backend.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), runTokenKey{}, tok)))
}

// enterAs is enter for a key's run: the run records its user and key, and lives keyRunIdle after
// its last request.
func (s *server) enterAs(tok runToken, userID, keyID string) bool {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runs[tok.Worker]
	// A new run, and one that comes back after it went idle, count against the key's bound (review
	// round 2, I); a live one goes on.
	if r == nil || !s.liveLocked(tok.Worker, r, now) {
		live := 0
		for worker, other := range s.runs {
			if worker != tok.Worker && other.APIKeyID == keyID && s.liveLocked(worker, other, now) {
				live++
			}
		}
		if live >= keyRunsMaximum {
			return false
		}
	}
	if r == nil {
		r = &run{UserID: userID, APIKeyID: keyID, FirstAt: now}
		s.runs[tok.Worker] = r
	}
	if r.inflight >= s.cfg.RunInflight {
		return false
	}
	r.inflight++
	r.Expires, r.LastAt, s.dirty = now.Add(keyRunIdle).Unix(), now, true
	defer tellChangeHooks()
	return true
}

// usableAccounts is a user's usable accounts as Usable last answered them.
type usableAccounts struct {
	every    bool
	accounts map[string]bool
	until    time.Time
}

// placeable is what a run may be placed on: nil (every account) for a holo run or an admin's key,
// the user's usable accounts otherwise. An error when they cannot be read refuses the request rather
// than place it on an account the user may not use.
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
	if cached.every {
		return nil, nil
	}
	return func(key string) bool { return cached.accounts[key] }, nil
}
