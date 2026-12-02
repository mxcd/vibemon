package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Session affinity on the auth proxy: every request of a Claude Code session names the session, and
// the proxy keeps each session on one account for as long as that account can run. A session is
// never moved for balance or after a silence: thinking blocks are bound to the organization that
// produced them, every account is one, and on another account the API drops them without an error,
// so a moved session loses its reasoning, not only its prompt cache. The active account's token
// still comes from the keychain only (rule 3); any other account's comes from the vault.

// sessionHeader is on every /v1/messages request of Claude Code 2.1.334, as seen against a capture
// server; the body's metadata.user_id carries the same id.
const sessionHeader = "X-Claude-Code-Session-Id"

const (
	// sessionLoadWindow is how recently a session must have been seen to count as load on its
	// account: what new sessions are spread by, and what the panel counts.
	sessionLoadWindow = 60 * time.Minute
	// sessionForget is how long an assignment is kept for a session that is not seen again, so one
	// resumed days later lands on its account again.
	sessionForget = 30 * 24 * time.Hour
	// sessionBookCap bounds the book against a client that invents session ids: about 130 bytes and
	// a few microseconds of each write per entry, where a busy month is a few thousand.
	sessionBookCap = 10000
	// sessionSeenWrite is the most a session's last request may be ahead of what is on disk: a
	// request writes the book only when an assignment changes or Seen is this much ahead.
	sessionSeenWrite = 10 * time.Minute
)

func sessionsPath() string { return filepath.Join(stateDir(), "sessions.json") }

// sessionID is the request's session id, or "" when it carries none or one that no session id looks
// like: longer than 128 bytes, or anything but printable ASCII. The header comes from the client and
// is kept in memory and in sessions.json.
func sessionID(req *http.Request) string {
	id := req.Header.Get(sessionHeader)
	if len(id) > 128 {
		return ""
	}
	for i := range len(id) {
		if id[i] < 0x20 || id[i] > 0x7e {
			return ""
		}
	}
	return id
}

// sessionBook is which account each session runs on. It is written to path when an assignment
// changes and when a session's Seen has moved sessionSeenWrite past what was written, never on every
// request, so Seen on disk is at most that far behind.
type sessionBook struct {
	path    string
	mu      sync.Mutex
	entries map[string]sessionEntry
}

type sessionEntry struct {
	Account string    `json:"account"`
	Seen    time.Time `json:"seen"`
	written time.Time // the Seen on disk
}

// loadSessionBook reads the assignments kept at path, without those not seen for sessionForget. Seen
// is trusted as written: a restart neither makes a remembered session live nor forgets one that ran
// right up to it, up to sessionSeenWrite.
func loadSessionBook(path string, now time.Time) *sessionBook {
	b := &sessionBook{path: path, entries: map[string]sessionEntry{}}
	raw, err := os.ReadFile(path)
	if err != nil {
		return b
	}
	var stored map[string]sessionEntry
	if json.Unmarshal(raw, &stored) != nil {
		return b
	}
	for id, e := range stored {
		if now.Sub(e.Seen) < sessionForget {
			b.entries[id] = sessionEntry{Account: e.Account, Seen: e.Seen, written: e.Seen}
		}
	}
	return b
}

// place returns the account session id runs on, out of runnable (the switch pick's ranking without
// an account in use) less exclude, and records it. A session keeps its account for as long as that
// account is runnable, however long it was silent. Only one that cannot run (a limit, a bench, its
// reserve's budget, a dead login) moves the session, which then stays on the account it moved to:
// the reasoning written since belongs there. "" when nothing is left to place it on; its entry then
// stays as it is.
func (b *sessionBook) place(id string, runnable []candidate, exclude []string, now time.Time) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	pool := slices.DeleteFunc(slices.Clone(runnable), func(c candidate) bool { return slices.Contains(exclude, c.Account.UUID) })
	e, known := b.entries[id]
	if known && slices.ContainsFunc(pool, func(c candidate) bool { return c.Account.UUID == e.Account }) {
		e.Seen = now
		b.entries[id] = e
		if now.Sub(e.written) >= sessionSeenWrite {
			b.saveLocked(now)
		}
		return e.Account
	}
	key := assignSession(pool, b.countsLocked(now.Add(-sessionLoadWindow), id))
	if key == "" {
		return ""
	}
	b.entries[id] = sessionEntry{Account: key, Seen: now, written: e.written}
	if !known || key != e.Account || now.Sub(e.written) >= sessionSeenWrite {
		b.saveLocked(now)
	}
	return key
}

// has reports whether session id has an account.
func (b *sessionBook) has(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.entries[id]
	return ok
}

// assign records that session id runs on key from now on: a move place did not make, onto the login
// with nothing else to place it on.
func (b *sessionBook) assign(id, key string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e, known := b.entries[id]
	b.entries[id] = sessionEntry{Account: key, Seen: now, written: e.written}
	if !known || e.Account != key {
		b.saveLocked(now)
	}
}

// counts is how many sessions each account served since then, by account key.
func (b *sessionBook) counts(since time.Time) map[string]int {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.countsLocked(since, "")
}

func (b *sessionBook) countsLocked(since time.Time, except string) map[string]int {
	n := map[string]int{}
	for id, e := range b.entries {
		if id != except && !e.Seen.Before(since) {
			n[e.Account]++
		}
	}
	return n
}

// saveLocked drops the sessions not seen for sessionForget, and beyond sessionBookCap the least
// recently seen, and writes the rest. A failed write costs the assignments of a restart, nothing
// else.
func (b *sessionBook) saveLocked(now time.Time) {
	for id, e := range b.entries {
		if now.Sub(e.Seen) >= sessionForget {
			delete(b.entries, id)
			continue
		}
		e.written = e.Seen
		b.entries[id] = e
	}
	if over := len(b.entries) - sessionBookCap; over > 0 {
		ids := slices.Collect(maps.Keys(b.entries))
		slices.SortFunc(ids, func(x, y string) int { return b.entries[x].Seen.Compare(b.entries[y].Seen) })
		for _, id := range ids[:over] {
			delete(b.entries, id)
		}
	}
	raw, err := json.Marshal(b.entries)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(b.path), 0o700)
	}
	if err == nil {
		err = writeFileAtomic(b.path, raw, 0o600)
	}
	if err != nil {
		log.Printf("vibemon proxy: session assignments not saved: %v", err)
	}
}

// assignSession picks a session's account from pool, the runnable accounts in rank order. An account
// named in the list is taken strictly in list order: one named ahead of the auto slot comes first,
// one named after it only when nothing before it can run. The spread is among the slot's own
// accounts (Pooled): of the leading run whose pace is within switchMargin of the first one's, the
// one with the fewest live sessions (seen within sessionLoadWindow) wins, then rank order, so
// parallel sessions spread before the usage numbers have moved.
func assignSession(pool []candidate, live map[string]int) string {
	if len(pool) == 0 {
		return ""
	}
	first := pool[0]
	if !first.Pooled {
		return first.Account.UUID
	}
	pick := first.Account.UUID
	for _, c := range pool[1:] {
		if !c.Pooled || first.Pace > c.Pace*switchMargin {
			break
		}
		if live[c.Account.UUID] < live[pick] {
			pick = c.Account.UUID
		}
	}
	return pick
}

// poolView is what the session path assigns from: the vault, for a parked account's token, the
// switch pick's runnable and skipped accounts without an account in use, and the prefs and ledger
// they were judged by. model is the request's (forModel); the view as read names none, so every
// per-model window gates.
type poolView struct {
	v                 Vault
	runnable, skipped []candidate
	p                 prefs
	st                fleetState
	model             string
}

// poolReader reads the pool view; a var for tests.
var poolReader = readPoolView

func readPoolView() (poolView, error) {
	v, err := vaultLoader()
	if err != nil {
		return poolView{}, err
	}
	view := poolView{v: v, p: loadPrefs(), st: readFleet()}
	view.runnable, view.skipped, _ = rank(v, view.p, &view.st, switchPick)
	return view, nil
}

// forModel is the view for a request that asks for model: an account whose window for that model is
// spent cannot take it, one whose window for another model is spent can.
func (view poolView) forModel(model string) poolView {
	if model == "" {
		return view
	}
	o := switchPick
	o.Model = model
	view.model = model
	view.runnable, view.skipped, _ = rank(view.v, view.p, &view.st, o)
	return view
}

// loginServes is the login as one more account a session may be placed on when the pool has no place
// for it: not ranked (an order that does not name it, or its reserve's budget reached), yet able to
// serve, runnable by itself under its budget, or held by hand and usable up to its real limit. Placed
// last and named, it is only taken when nothing in the pool can run, and a session placed on it
// stays there while it can serve.
func (view poolView) loginServes(key string) (candidate, bool) {
	a, ok := view.v[key]
	if !ok || slices.ContainsFunc(view.runnable, func(c candidate) bool { return c.Account.UUID == key }) {
		return candidate{}, false
	}
	o := switchPick
	o.Only = a.Email
	o.Model = view.model
	run, _, _ := rank(view.v, view.p, &view.st, o)
	if len(run) == 0 && view.st.heldByHand(key) {
		run, _, _ = rank(view.v, prefs{}, &view.st, o)
	}
	if len(run) == 0 {
		return candidate{}, false
	}
	// Named, not the slot's: it never takes part in the spread of new sessions.
	login := run[0]
	login.Pooled = false
	return login, true
}

// reserveOnly reports whether key, listed in the order or not, is kept from running by its reserve
// alone: over its budget, yet usable by hand up to its real limit, both judged for the request's
// model. login is its verdict under the budget.
func (view poolView) reserveOnly(key string) (login candidate, reserved bool) {
	a, ok := view.v[key]
	if !ok {
		return candidate{}, false
	}
	o := switchPick
	o.Only = a.Email
	o.Model = view.model
	if _, skipped, _ := rank(view.v, view.p, &view.st, o); len(skipped) == 1 {
		byHand, _, _ := rank(view.v, prefs{}, &view.st, o)
		return skipped[0], len(byHand) == 1
	}
	return candidate{}, false
}

// sessionCreds returns the credentials of the account session id runs on (place), never one in
// exclude: Claude Code's own token when that account is the active login, the vault's otherwise.
// The login is one more account a session may be placed on when the pool has no place for it
// (loginServes); with nothing to place the session on at all, it goes out as the login, unless the
// reserve forbids that (loginCreds), and that move is recorded, so the session stays there. When the
// keychain or the vault cannot be read, which account is which is unknown: nothing is placed and
// nothing refreshed. A session that has an account then gets the proxy's 503, since going out on
// another one would move it unrecorded; a new one goes out with the client's own credentials, or as
// the login, as a request without a session does.
func (p *authProxy) sessionCreds(id, model string, exclude []string) (proxyCreds, error) {
	exclude = slices.Clone(exclude)
	retried, rereads := false, 0
	for {
		active, err := p.cache.get()
		if err != nil {
			if p.sessions.has(id) {
				return proxyCreds{}, &sessionUnavailableError{err}
			}
			return proxyCreds{}, err
		}
		view, err := p.pool.get()
		if err != nil {
			if p.sessions.has(id) {
				return proxyCreds{}, &sessionUnavailableError{err}
			}
			log.Printf("vibemon proxy: session %s goes out as the active login: %v", shortID(id), err)
			return active, nil
		}
		view = view.forModel(model)
		activeKey, settled := p.activeKey(view.v, active)
		if !settled && rereads < 2 {
			rereads++
			p.cache.invalidate()
			p.pool.invalidate()
			continue
		}
		runnable := view.runnable
		if login, ok := view.loginServes(activeKey); ok {
			runnable = append(slices.Clone(runnable), login)
		}
		key := p.sessions.place(id, runnable, append(slices.Clone(exclude), p.unplaceable(view, activeKey)...), time.Now())
		if key == "" {
			c, err := p.loginCreds(active, activeKey, view)
			if err == nil && activeKey != "" {
				p.sessions.assign(id, activeKey, time.Now())
			}
			return c, err
		}
		if key == activeKey {
			active.uuid = key
			return active, nil
		}
		c, err := p.parkedCreds(view.v[key])
		switch {
		case err == nil:
			if c.token != view.v[key].OAuth.AccessToken {
				p.pool.invalidate()
			}
			return c, nil
		case errors.Is(err, errBecameActive) && !retried:
			retried = true
			p.cache.invalidate()
		default:
			log.Printf("vibemon proxy: not sending as %s: %v", view.v[key].Email, err)
			p.pool.invalidate()
			exclude = append(exclude, key)
		}
	}
}

var errBecameActive = errors.New("became the active login")

// activeKey is the stored account the keychain's token belongs to, active being that token with the
// account ~/.claude.json names. It is not settled while a switch may be half done, and both reads
// are then taken again: a token held by one account while ~/.claude.json names another is a read
// between the keychain write and the ~/.claude.json patch; a token the vault does not hold is
// checked once against a fresh view, since the view may predate the switch's refresh of that token
// (Claude Code's own refresh of the active token looks the same and settles on the second read).
// Unsettled after the rereads, the token decides, as it does in moveOffLimit.
func (p *authProxy) activeKey(v Vault, active proxyCreds) (key string, settled bool) {
	byToken := ""
	for k, a := range v {
		if a.OAuth.AccessToken == active.token {
			byToken = k
		}
	}
	if byToken != "" {
		return byToken, active.uuid == "" || active.uuid == byToken
	}
	p.unknownMu.Lock()
	defer p.unknownMu.Unlock()
	settled = p.unknownToken == active.token
	p.unknownToken = active.token
	if _, ok := v[active.uuid]; !ok {
		return "", settled
	}
	return active.uuid, settled
}

// unplaceable are the parked accounts whose token has expired while a failed refresh holds the next
// one back: nothing could be sent with them before then.
func (p *authProxy) unplaceable(view poolView, activeKey string) []string {
	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()
	var keys []string
	for _, c := range view.runnable {
		if _, wait := p.refreshWait.waiting(c.Account.UUID, time.Now()); wait && c.Account.UUID != activeKey && c.Account.OAuth.expired() {
			keys = append(keys, c.Account.UUID)
		}
	}
	return keys
}

// parkedCreds is a parked account's token from the vault. One about to expire is refreshed first
// (refreshForSession). A refresh that fails for any other reason than a dead login (a throttle, a
// server fault, the network) is not asked again before refreshWait says, honouring Retry-After as
// the monitor's polls do; until then a token that has not expired is sent as it is, and an expired
// one is no use. A dead login is flagged NeedsReauth by refreshParked, a throttle never is (rule 4).
func (p *authProxy) parkedCreds(a *Account) (proxyCreds, error) {
	o := a.OAuth
	if o.expiresSoon() && !p.refreshHeld(a.UUID) {
		fresh, err := p.refreshForSession(a, "")
		switch {
		case err == nil:
			o = fresh
		case errors.Is(err, errBecameActive), errors.Is(err, errNeedsReauth):
			return proxyCreds{}, err
		case fresh.AccessToken != "":
			o = fresh
		}
	}
	if o.expired() {
		return proxyCreds{}, fmt.Errorf("%s: token expired and not refreshed", a.Email)
	}
	return proxyCreds{token: o.AccessToken, email: a.Email, uuid: a.UUID, parked: true}, nil
}

func (p *authProxy) refreshHeld(key string) bool {
	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()
	_, held := p.refreshWait.waiting(key, time.Now())
	return held
}

// refreshForSession refreshes a parked account's token under vault.lock, the way takeOver readies an
// account before a switch, and only while the account is still parked there (rule 3). It returns
// the token the vault holds afterwards, refreshed or not. The backoff is checked again and the
// result recorded while the lock is held, so a burst of requests on one account asks the token
// endpoint once: the first refreshes, the rest find the token fresh or the backoff its failure set.
// A refresh that works clears the backoff. rejected, when set, is a token upstream has just answered
// 401 to: it is refreshed although it has not expired yet, unless the vault holds another one by now.
func (p *authProxy) refreshForSession(a *Account, rejected string) (o OAuth, err error) {
	unlock := lockVault()
	defer unlock()
	held := false
	defer func() {
		p.refreshMu.Lock()
		defer p.refreshMu.Unlock()
		switch {
		case held, errors.Is(err, errBecameActive), errors.Is(err, errNeedsReauth):
		case err == nil:
			delete(p.refreshWait, a.UUID)
		default:
			wait := p.refreshWait.penalise(a.UUID, err, time.Now())
			log.Printf("vibemon proxy: refresh of %s failed, next try in %s: %v", a.Email, wait.Round(time.Second), err)
		}
	}()
	v, err := loadVault()
	if err != nil {
		return OAuth{}, err
	}
	cc, err := ccOAuth()
	if err != nil {
		return OAuth{}, err // which account is active is unknown: refresh nothing
	}
	fresh, ok := v[a.UUID]
	switch active := activeKeyOf(v, cc); {
	case !ok:
		return OAuth{}, fmt.Errorf("%s left the vault", a.Email)
	case active == a.UUID:
		return OAuth{}, errBecameActive
	case active == "":
		return OAuth{}, errors.New("Claude Code's login is not one the vault holds, so it cannot be told from this account: nothing refreshed")
	}
	if rejected != "" && fresh.OAuth.AccessToken != rejected {
		return fresh.OAuth, nil // refreshed meanwhile, by a poll or another request
	}
	if held = p.refreshHeld(a.UUID); held {
		return fresh.OAuth, nil
	}
	if rejected != "" {
		err = refreshLogin(v, fresh)
	} else {
		err = refreshParked(v, fresh)
	}
	return fresh.OAuth, err
}

// renewRejected is what to send again with on c's account after upstream answered 401 to c's token:
// the token the vault holds by now, or one refreshed under vault.lock with the refresh backoff
// (refreshForSession), and when neither comes of it (the refresh held back or failed for a passing
// reason) the same token once more, since a 401 can pass too. ok is false only for a login the
// refresh found dead (refreshParked flags it): then the session has to move.
func (p *authProxy) renewRejected(c proxyCreds) (next proxyCreds, ok bool) {
	view, err := p.pool.get()
	if err != nil {
		return c, true
	}
	a, found := view.v[c.uuid]
	if !found {
		return proxyCreds{}, false
	}
	o, err := p.refreshForSession(a, c.token)
	switch {
	case errors.Is(err, errNeedsReauth):
		return proxyCreds{}, false
	case o.AccessToken == "" || o.AccessToken == c.token || o.expired():
		return c, true
	}
	return proxyCreds{token: o.AccessToken, email: c.email, uuid: c.uuid, parked: true}, true
}

// shortID keeps log lines readable; a session id is no secret.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
