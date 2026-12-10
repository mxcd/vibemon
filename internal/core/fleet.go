package core

import (
	"cmp"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The fleet ledger is what several concurrent `vibemon exec` processes and the menu bar app share:
// who ran what recently, which accounts a limit has benched, and the last usage numbers the monitor
// polled. It is one JSON file under one flock, because the writers are few and the alternative is a
// daemon. Turns older than a day are dropped on every write.
//
// ponytail: whole-file read-modify-write under flock. Fine for a handful of runners; move to a
// daemon with a socket if exec calls ever number in the hundreds per minute.

type turn struct {
	Account string     `json:"account"`
	Email   string     `json:"email"`
	Model   string     `json:"model,omitempty"`
	At      time.Time  `json:"at"`
	Outcome string     `json:"outcome"`
	Reset   *time.Time `json:"reset,omitempty"`
	Project string     `json:"project,omitempty"`
}

type benchEntry struct {
	Until  time.Time `json:"until"`
	Reason string    `json:"reason"`
}

type fleetState struct {
	Usage map[string]Usage      `json:"usage,omitempty"` // by vault key, written by the monitor
	Turns []turn                `json:"turns,omitempty"`
	Bench map[string]benchEntry `json:"bench,omitempty"`
	Login *loginRecord          `json:"login,omitempty"`
	// InReserve is, by vault key and gauge label, when a window's usage first reached the account's
	// reserve: where its rundown starts (keep). Noted by every poll, dropped after the window's reset.
	InReserve map[string]map[string]reserveEntry `json:"inReserve,omitempty"`
	// WindowStart is, by vault key, when vibemon serve starts the next weekly window of a ChatGPT login
	// on which none runs (spread.go): until then the account is held. Written by serve alone.
	WindowStart map[string]time.Time `json:"windowStart,omitempty"`
	Updated     time.Time            `json:"updated"`
}

// reserveEntry is the moment a window's usage reached the reserve, and which window it was: the one
// that resets at Reset.
type reserveEntry struct {
	At    time.Time `json:"at"`
	Reset time.Time `json:"reset"`
}

// sameWindow: the API reports a reset with sub-second jitter, so two polls of one window may differ
// by a fraction of a second; the next window resets hours later.
func sameWindow(a, b time.Time) bool { return a.Sub(b).Abs() < time.Minute }

// noteReserveEntries notes, for the windows of u that now run at or over the account's reserve,
// the first poll that saw them there. A window without a reset has no rundown.
func (st *fleetState) noteReserveEntries(key string, u Usage, reserve float64, now time.Time) {
	if reserve <= 0 {
		return
	}
	for _, g := range []*Gauge{&u.Session, &u.Weekly, u.Scoped} {
		if g == nil || g.ResetsAt == nil || !g.ResetsAt.After(now) || g.Percent < 100-reserve {
			continue
		}
		if e, ok := st.InReserve[key][g.Label]; ok && sameWindow(e.Reset, *g.ResetsAt) {
			continue
		}
		if st.InReserve == nil {
			st.InReserve = map[string]map[string]reserveEntry{}
		}
		if st.InReserve[key] == nil {
			st.InReserve[key] = map[string]reserveEntry{}
		}
		st.InReserve[key][g.Label] = reserveEntry{At: now, Reset: *g.ResetsAt}
	}
}

// enteredReserve is, by gauge label, when u's running windows reached the reserve.
func (st *fleetState) enteredReserve(key string, u *Usage) map[string]time.Time {
	if u == nil || len(st.InReserve[key]) == 0 {
		return nil
	}
	out := map[string]time.Time{}
	for _, g := range []*Gauge{&u.Session, &u.Weekly, u.Scoped} {
		if g == nil || g.ResetsAt == nil {
			continue
		}
		if e, ok := st.InReserve[key][g.Label]; ok && sameWindow(e.Reset, *g.ResetsAt) {
			out[g.Label] = e.At
		}
	}
	return out
}

// loginRecord is who last made an account Claude Code's login. One made by hand (the panel, the tray,
// vibemon switch, or a login vibemon did not make) holds: auto-switch leaves it while it is usable,
// and the auth proxy lets it run past its reserve to its real limit. Kept here, the hold survives a
// restart and a separate vibemon proxy reads it as the app does.
type loginRecord struct {
	Account string    `json:"account"`
	ByHand  bool      `json:"byHand,omitempty"`
	Since   time.Time `json:"since"`
}

func (st *fleetState) heldByHand(key string) bool {
	return st.Login != nil && st.Login.ByHand && st.Login.Account == key
}

// recordLogin notes that key became Claude Code's login, by hand or not. Callers hold vault.lock
// across the switch and this, as a poll holds it across its read, so a poll never sees the one
// without the other.
func recordLogin(key string, byHand bool) *loginRecord {
	rec := &loginRecord{Account: key, ByHand: byHand, Since: time.Now()}
	if _, err := updateFleet(func(st *fleetState) { st.Login = rec }); err != nil {
		fmt.Fprintln(os.Stderr, "vibemon: could not record the login:", err)
	}
	return rec
}

// releaseHold ends a hold by hand: arming auto-switch hands the choice back to the order.
func releaseHold() {
	if _, err := updateFleet(func(st *fleetState) {
		if st.Login != nil {
			st.Login.ByHand = false
		}
	}); err != nil {
		fmt.Fprintln(os.Stderr, "vibemon: could not release the hold:", err)
	}
}

func fleetPath() string { return filepath.Join(stateDir(), "fleet.json") }

func readFleet() fleetState {
	var st fleetState
	raw, err := os.ReadFile(fleetPath())
	if err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	if st.Usage == nil {
		st.Usage = map[string]Usage{}
	}
	if st.Bench == nil {
		st.Bench = map[string]benchEntry{}
	}
	return st
}

// updateFleet applies fn to the ledger under an exclusive lock and writes it back atomically.
func updateFleet(fn func(*fleetState)) (fleetState, error) {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return fleetState{}, err
	}
	release, err := exclusiveLock(fleetPath() + ".lock")
	if err != nil {
		return fleetState{}, err
	}
	defer release()
	st := readFleet()
	fn(&st)
	cutoff := time.Now().Add(-24 * time.Hour)
	kept := st.Turns[:0]
	for _, t := range st.Turns {
		if t.At.After(cutoff) {
			kept = append(kept, t)
		}
	}
	st.Turns = kept
	for key, windows := range st.InReserve {
		for label, e := range windows {
			if e.Reset.Before(time.Now()) {
				delete(windows, label)
			}
		}
		if len(windows) == 0 {
			delete(st.InReserve, key)
		}
	}
	for k, b := range st.Bench {
		if time.Now().After(b.Until) {
			delete(st.Bench, k)
		}
	}
	st.Updated = time.Now()
	raw, err := json.Marshal(st)
	if err != nil {
		return st, err
	}
	tmp := fleetPath() + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return st, err
	}
	return st, os.Rename(tmp, fleetPath())
}

func (st *fleetState) turnsLastHour(key string) int {
	n := 0
	for _, t := range st.Turns {
		if t.Account == key && time.Since(t.At) < time.Hour {
			n++
		}
	}
	return n
}

func (st *fleetState) benched(key string) (benchEntry, bool) {
	b, ok := st.Bench[key]
	if !ok || time.Now().After(b.Until) {
		return benchEntry{}, false
	}
	return b, true
}

// --- locks -------------------------------------------------------------------

// acquireLock serialises headless turns on one session id or one worktree. flock rather than a pid
// file: a crashed holder's lock evaporates with its file descriptor, so there is nothing to reclaim.
func acquireLock(name string) (release func(), err error) {
	dir := filepath.Join(stateDir(), "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return lockFile(filepath.Join(dir, name))
}

// lockFile takes an exclusive flock on path, waiting for the holder, and records our pid in it.
func lockFile(path string) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		holder, _ := os.ReadFile(f.Name())
		fmt.Fprintf(os.Stderr, "vibemon: queued behind pid %s on %s\n", strings.TrimSpace(string(holder)), path)
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			f.Close()
			return nil, err
		}
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(fmt.Sprint(os.Getpid())), 0)
	return func() { f.Close() }, nil
}

func worktreeLockName(dir string) string {
	sum := sha1.Sum([]byte(cleanPath(dir)))
	return "wt-" + hex.EncodeToString(sum[:8])
}

// sessionLockName hashes the id: it is caller-supplied and must never become a path component.
func sessionLockName(sid string) string {
	sum := sha1.Sum([]byte(sid))
	return "s-" + hex.EncodeToString(sum[:8])
}

// lockVault serialises vault read-modify-write cycles across processes: the menu bar app polls
// and saves while a CLI command may be adding a token. Callers hold it around load and save.
func lockVault() func() {
	_ = os.MkdirAll(stateDir(), 0o700)
	release, err := exclusiveLock(filepath.Join(stateDir(), "vault.lock"))
	if err != nil {
		return func() {}
	}
	return release
}

// errVaultBusy: vaultLock(false) found vault.lock held.
var errVaultBusy = errors.New("vault.lock is held")

// vaultLock is lockVault that fails closed, for the server, whose invariant is one refresh per
// refresh token: an error when the file cannot be opened or locked, errVaultBusy when wait is false
// and another holder has it. Its caller refreshes nothing without the lock.
func vaultLock(wait bool) (unlock func(), err error) {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(stateDir(), "vault.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errVaultBusy
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}

// exclusiveLock takes an exclusive flock on path, created when missing, waiting for its holder.
func exclusiveLock(path string) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// --- picking ----------------------------------------------------------------

type candidate struct {
	Account *Account
	Usage   *Usage
	Reason  string    // why it was passed over, empty when runnable
	Until   time.Time // when a passed-over account comes back, zero if unknown
	window  string    // the API's name for the window Until ends (five_hour, seven_day); "" for a bench
	Pooled  bool      // placed by the auto slot rather than named in the list
	// Held: serve holds the account's next weekly window for its planned start (spread.go), so it
	// goes behind every account that is not held and answers only when none of them can. Only an
	// account the auto slot placed is held: a list that names an account is its user's word.
	Held     bool
	standing // under its budget: what the auto slot orders it by
}

// kindAll asks pick for both kinds at once; rank itself always runs one kind.
const kindAll = "all"

type pickOptions struct {
	Dir     string
	Kind    string // kindClaude (default) or kindCodex; rank handles exactly one
	Model   string
	Only    string   // force one account by email
	Exclude []string // emails
	Ceiling float64  // usage percent at which an account counts as spent, lowered by its reserve (budget)
	// Login: a Claude account runs on its own login (the auth proxy and auto-switch make it Claude
	// Code's), not on a headless token, so that login must be there and not need re-auth.
	Login bool
	// Current is the account in use, which the auto slot keeps first while it can (stayPut): the
	// Codex proxy's sticky account after an idle gap. The Claude login is not balanced at all
	// (autoRotate); exec and pick name none and take the highest pace.
	Current string
	// Server is vibemon serve's ranking: an account is usable when the server can send with it
	// (unsendable), API-key accounts included, and key accounts the list does not name go last.
	// Everything else ranks without it and never uses a key account.
	Server bool
}

// switchPick is how the active Claude account is chosen, by the auth proxy on a limit and by
// auto-switch: the global order ("/" is a directory no project names, and there is one login for
// all of them), on the account's own login, and drained to its limit rather than stopped at exec's
// ceiling, because what is left at a reset is lost and a refused request moves on by itself. Only
// the account's reserve stops it sooner.
var switchPick = pickOptions{Dir: "/", Kind: kindClaude, Ceiling: 100, Login: true}

// codexPick is how the Codex proxy chooses: it serves every project at once, so only the global
// Codex order applies, at exec's ceiling.
var codexPick = pickOptions{Dir: "/", Kind: kindCodex, Ceiling: defaultCeiling}

// serverPick is how vibemon serve ranks an account of kind for a run: either kind up to its real
// limit.
func serverPick(kind string) pickOptions {
	return pickOptions{Dir: "/", Kind: kind, Ceiling: 100, Server: true}
}

// poolPick is how the pool an account of kind belongs to judges it: vibemon serve's ranking on a
// server, otherwise the auth proxy's and auto-switch's for Claude and the Codex proxy's for Codex.
func poolPick(kind string, server bool) pickOptions {
	switch {
	case server:
		return serverPick(kind)
	case kind == kindCodex:
		return codexPick
	}
	return switchPick
}

// rank walks the priority list for dir and returns every account with its verdict, runnable ones
// first in priority order. The first runnable entry is what exec uses. A forced --account is
// ranked on its own, whether or not the policy lists it.
func rank(v Vault, p prefs, st *fleetState, o pickOptions) (runnable, skipped []candidate, project *projectPolicy) {
	if o.Kind == "" {
		o.Kind = kindClaude
	}
	now := time.Now()
	cands := judgeAll(v, p, st, o, now)
	listed, project := p.orderSource(v, o.Dir, o.Kind)
	keys := rankAccounts(listed, keysOfKind(v, o.Kind), cands, o.Current)
	if slices.Contains(listed, autoSlot) {
		for _, k := range keys {
			if c := cands[k]; !slices.Contains(listed, k) {
				c.Pooled = true
				c.Held = o.Server && st.windowHeld(k, c.Usage, now)
				cands[k] = c
			}
		}
	}
	if o.Server {
		// The auto slot would place a key by its reset (it has none) and key, ahead of a token-only
		// account that has no reset before its first answer either: a key the list does not name
		// goes behind every other account instead, and a held account behind those that are not,
		// each group in its order.
		behind := func(k string) int {
			switch {
			case v[k] != nil && v[k].APIKey != "" && !slices.Contains(listed, k):
				return 2
			case cands[k].Held:
				return 1
			}
			return 0
		}
		slices.SortStableFunc(keys, func(a, b string) int { return cmp.Compare(behind(a), behind(b)) })
	}
	if o.Only != "" {
		keys = nil
		if a, err := findByEmail(v, o.Kind, o.Only); err == nil {
			keys = []string{a.UUID}
		}
	}
	for _, key := range keys {
		if c := cands[key]; c.Reason == "" {
			runnable = append(runnable, c)
		} else {
			skipped = append(skipped, c)
		}
	}
	return runnable, skipped, project
}

// judgeAll gives every account of o.Kind its verdict and standing, by vault key. A verdict does not
// depend on the order, and the order's auto slot depends on the standings.
func judgeAll(v Vault, p prefs, st *fleetState, o pickOptions, now time.Time) map[string]candidate {
	cands := map[string]candidate{}
	for key, a := range v {
		if a.kind() != o.Kind {
			continue
		}
		c := candidate{Account: a}
		if u, ok := st.Usage[key]; ok {
			c.Usage = &u
		}
		k := p.keepOf(st, key, c.Usage)
		c.standing = standingOf(c.Usage, o.Model, o.Ceiling, k, now)
		judged := func() {
			if b, ok := st.benched(key); ok {
				c.Reason, c.Until = b.Reason, b.Until
			} else if c.Usage != nil {
				if reason, gauge := spentGauge(c.Usage, o.Model, o.Ceiling, k, now); gauge != nil {
					c.Reason, c.window = reason, "seven_day"
					if gauge == &c.Usage.Session {
						c.window = "five_hour"
					}
					if gauge.ResetsAt != nil {
						c.Until = *gauge.ResetsAt
					}
				}
			}
		}
		switch {
		case containsFold(o.Exclude, a.Email):
			c.Reason = "excluded"
		case a.APIKey != "" && !o.Server:
			c.Reason = "API key: used by vibemon serve only"
		case o.Server:
			if c.Reason = a.unsendable(); c.Reason == "" {
				judged()
			}
		case a.kind() == kindCodex && !codexLoggedIn(codexHome(a.Email)):
			c.Reason = "not logged in (vibemon codex add " + a.Email + ")"
		case a.kind() == kindClaude && o.Login && a.OAuth.AccessToken == "":
			c.Reason = "no login captured (claude auth login, then vibemon capture)"
		case a.kind() == kindClaude && o.Login && a.NeedsReauth:
			c.Reason = "needs a new login (claude auth login, then vibemon capture)"
		case a.kind() == kindClaude && !o.Login && a.HeadlessToken == "":
			c.Reason = "no headless token (vibemon add-token)"
		default:
			judged()
		}
		cands[key] = c
	}
	return cands
}

func earliestReturn(skipped []candidate) (time.Time, bool) {
	var best time.Time
	for _, c := range skipped {
		if !c.Until.IsZero() && (best.IsZero() || c.Until.Before(best)) {
			best = c.Until
		}
	}
	return best, !best.IsZero()
}

func containsFold(list []string, s string) bool {
	for _, x := range list {
		if strings.EqualFold(x, s) {
			return true
		}
	}
	return false
}
