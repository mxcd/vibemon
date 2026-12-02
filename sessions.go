package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// Session affinity on the auth proxy: every request of a Claude Code session names the session, and
// the proxy keeps each session on one account for as long as it can, so a switch of the active login
// no longer costs every running session its prompt cache at once. The active account's token still
// comes from the keychain only (rule 3); any other account's comes from the vault.

// sessionHeader is on every /v1/messages request of Claude Code 2.1.334, as seen against a capture
// server; the body's metadata.user_id carries the same id.
const sessionHeader = "X-Claude-Code-Session-Id"

const (
	// sessionIdleRepick: a session silent this long has lost its prompt cache (the extended TTL is
	// one hour), so its next request may go to another account for balance.
	sessionIdleRepick = 60 * time.Minute
	// sessionForget is how long an assignment is kept for a session that is not seen again.
	sessionForget = 24 * time.Hour
)

func sessionsPath() string { return filepath.Join(stateDir(), "sessions.json") }

// sessionBook is which account each session runs on. It is written to path when an assignment
// changes, never per request, so Seen on disk is when that happened.
type sessionBook struct {
	path    string
	mu      sync.Mutex
	entries map[string]sessionEntry
}

type sessionEntry struct {
	Account string    `json:"account"`
	Seen    time.Time `json:"seen"`
}

// loadSessionBook reads the assignments kept at path, without those not seen for sessionForget. The
// rest count as seen now: a restart says nothing about how long a session has been silent.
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
			b.entries[id] = sessionEntry{Account: e.Account, Seen: now}
		}
	}
	return b
}

// place returns the account session id runs on, out of runnable (the switch pick's ranking without
// an account in use) less exclude, and records it. A session keeps its account while that account
// stays runnable and the session comes back within sessionIdleRepick; otherwise it is assigned
// afresh (assignSession), after an idle gap with the margin in favour of the account it had. ""
// when nothing is left to place it on; its entry then stays as it is.
func (b *sessionBook) place(id string, runnable []candidate, exclude []string, now time.Time) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	pool := slices.DeleteFunc(slices.Clone(runnable), func(c candidate) bool { return slices.Contains(exclude, c.Account.UUID) })
	e, known := b.entries[id]
	inPool := known && slices.ContainsFunc(pool, func(c candidate) bool { return c.Account.UUID == e.Account })
	if inPool && now.Sub(e.Seen) < sessionIdleRepick {
		b.entries[id] = sessionEntry{Account: e.Account, Seen: now}
		return e.Account
	}
	old := ""
	if inPool {
		old = e.Account
	}
	key := assignSession(pool, b.countsLocked(now.Add(-sessionIdleRepick), id), old)
	if key == "" {
		return ""
	}
	b.entries[id] = sessionEntry{Account: key, Seen: now}
	if !known || key != e.Account {
		b.saveLocked(now)
	}
	return key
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

// saveLocked drops the sessions not seen for sessionForget and writes the rest. A failed write
// costs the assignments of a restart, nothing else.
func (b *sessionBook) saveLocked(now time.Time) {
	for id, e := range b.entries {
		if now.Sub(e.Seen) >= sessionForget {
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
// one with the fewest live sessions wins, then rank order, so parallel sessions spread before the
// usage numbers have moved. old, the account an idle session ran on, stays while it is one of the
// slot's and the first account's pace does not beat its own by more than switchMargin.
func assignSession(pool []candidate, live map[string]int, old string) string {
	if len(pool) == 0 {
		return ""
	}
	first := pool[0]
	if !first.Pooled {
		return first.Account.UUID
	}
	if i := slices.IndexFunc(pool, func(c candidate) bool { return c.Account.UUID == old }); i >= 0 && pool[i].Pooled && first.Pace <= pool[i].Pace*switchMargin {
		return old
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
// switch pick's runnable and skipped accounts without an account in use, and of the skipped ones
// those only their reserve holds back (usable by hand up to their real limit).
type poolView struct {
	v                 Vault
	runnable, skipped []candidate
	reserved          map[string]bool
}

func readPoolView() (poolView, error) {
	v, err := vaultLoader()
	if err != nil {
		return poolView{}, err
	}
	p, st := loadPrefs(), readFleet()
	view := poolView{v: v, reserved: map[string]bool{}}
	view.runnable, view.skipped, _ = rank(v, p, &st, switchPick)
	for _, c := range view.skipped {
		if usableByHand(v, &st, c.Account.UUID) {
			view.reserved[c.Account.UUID] = true
		}
	}
	return view, nil
}

// sessionCreds returns the credentials of the account session id runs on (place), never one in
// exclude: Claude Code's own token when that account is the active login, the vault's otherwise.
// With nothing to place the session on, it goes out as the active login, as a request without a
// session does, unless the reserve forbids that (loginFallback). When the keychain cannot be read,
// which account is active is unknown, so nothing is placed and nothing refreshed: the client's own
// credentials go out.
func (p *authProxy) sessionCreds(id string, exclude []string) (proxyCreds, error) {
	exclude = slices.Clone(exclude)
	retried := false
	for {
		active, err := p.cache.get()
		if err != nil {
			return proxyCreds{}, err
		}
		view, err := p.pool.get()
		if err != nil {
			log.Printf("vibemon proxy: session %s goes out as the active login: %v", shortID(id), err)
			return active, nil
		}
		activeKey := holder(view.v, active)
		key := p.sessions.place(id, view.runnable, exclude, time.Now())
		if key == "" {
			return p.loginFallback(active, activeKey, view)
		}
		if key == activeKey {
			active.uuid = key
			return active, nil
		}
		c, err := parkedCreds(view.v[key])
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

// parkedCreds is a parked account's token from the vault. One about to expire is refreshed first,
// under vault.lock and only while the account is still parked there (rule 3), the way takeOver
// readies an account before a switch. A refresh that fails for any other reason than a dead login
// (a throttle, the network) leaves a token that has not expired yet usable as it is.
func parkedCreds(a *Account) (proxyCreds, error) {
	o := a.OAuth
	if o.expiresSoon() {
		unlock := lockVault()
		defer unlock()
		v, err := loadVault()
		if err != nil {
			return proxyCreds{}, err
		}
		if _, err := ccOAuth(); err != nil {
			return proxyCreds{}, err // which account is active is unknown: refresh nothing
		}
		fresh, ok := v[a.UUID]
		switch {
		case !ok:
			return proxyCreds{}, fmt.Errorf("%s left the vault", a.Email)
		case activeUUID(v) == a.UUID:
			return proxyCreds{}, errBecameActive
		}
		if err := refreshParked(v, fresh); err != nil && (errors.Is(err, errNeedsReauth) || fresh.OAuth.expired()) {
			return proxyCreds{}, err
		}
		o = fresh.OAuth
	}
	return proxyCreds{token: o.AccessToken, email: a.Email, uuid: a.UUID, parked: true}, nil
}

// shortID keeps log lines readable; a session id is no secret.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
