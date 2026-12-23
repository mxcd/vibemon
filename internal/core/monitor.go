package core

import (
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mxcd/vibemon/internal/state"
)

// The monitor is the app minus its menu bar: the poll loop that keeps usage, fleet.json and the
// history fresh, auto-rotation, and the state the dashboard renders. The menu bar app (gui.go) and
// a headless run on Linux (headless_linux.go) both drive one.

const (
	// A 5-hour and a 7-day window do not move fast enough to justify polling hard, and the usage
	// endpoint rate limits. The countdowns tick locally in the panel between fetches anyway.
	activePollInterval = 3 * time.Minute
	parkedPollInterval = 20 * time.Minute

	// Per-account backoff after a failed fetch, doubling up to the cap.
	backoffBase = 2 * time.Minute
	storeRetry  = 5 * time.Second // after a refresh the store held back
	backoffCap  = 30 * time.Minute

	// The least time between two automatic switches. Each one moves what runs on the active login,
	// requests without a session id and sessions off the proxy, and costs them their prompt cache and
	// the reasoning bound to the account they leave.
	autoSwitchCooldown = 5 * time.Minute

	// Appended to every switch notice: a session on the auth proxy runs on the account it was placed
	// on (sessions.go), a session off it holds its token until it restarts.
	switchHint = "Sessions on the auth proxy run on their own accounts, others follow after a restart."
)

type panelAccount struct {
	UUID    string `json:"uuid"`
	Kind    string `json:"kind"`
	Email   string `json:"email"`
	Label   string `json:"label"`
	OrgName string `json:"orgName,omitempty"`
	Plan    string `json:"plan,omitempty"`
	Active  bool   `json:"active"`
	// Rank is the account's place in the order auto-switch and the auth proxy pick from
	// (switchPick), from 1; 0 for one they would not switch to now.
	Rank        int    `json:"rank,omitempty"`
	NeedsReauth bool   `json:"needsReauth"`
	Usage       *Usage `json:"usage,omitempty"`
	Error       string `json:"error,omitempty"`
	// Fleet view: whether exec can use this account, how busy it has been, and whether a limit
	// benched it. Fed by the ledger exec writes.
	HasToken     bool       `json:"hasToken"`
	HasLogin     bool       `json:"hasLogin"`
	APIKey       bool       `json:"apiKey,omitempty"` // an API key: vibemon serve's alone, never switched to
	Turns        int        `json:"turns"`
	BenchedUntil *time.Time `json:"benchedUntil,omitempty"`
	BenchReason  string     `json:"benchReason,omitempty"`
	// Reserve is the percent kept back from the pool, marked on the bars. ReserveMin is what it runs
	// down to once a window reaches it, InReserve when each running window did (keep).
	Reserve    float64              `json:"reserve,omitempty"`
	ReserveMin float64              `json:"reserveMin,omitempty"`
	InReserve  map[string]time.Time `json:"inReserve,omitempty"`
	// Sessions is how many sessions on the auth proxy the account served in the last hour.
	Sessions int `json:"sessions,omitempty"`
}

// keep is what the account keeps back of its windows, as rank judges it.
func (a panelAccount) keep() keep {
	return keep{reserve: a.Reserve, floor: a.ReserveMin, entered: a.InReserve}
}

type panelState struct {
	Accounts   []panelAccount     `json:"accounts"`
	UpdatedAt  time.Time          `json:"updatedAt"`
	Notice     string             `json:"notice,omitempty"`
	Order      []string           `json:"order"`
	CodexOrder []string           `json:"codexOrder"`
	Projects   []projectPolicy    `json:"projects"`
	Reserve    map[string]float64 `json:"reserve"`
	// AutoOrder is every account, each kind in the order its auto slot tries them, so the settings
	// page can show what the slot holds in any list it is put into.
	AutoOrder []string `json:"autoOrder"`
}

// density controls how much of the usage picture the menu bar itself carries.
type density string

const (
	densityCondensed density = "condensed" // icon only
	densityExtended  density = "extended"  // icon + percentages
	densityFull      density = "full"      // icon + percentages + reset countdowns
)

// monitor owns the vault. Every mutation goes through its lock: the poll loop writes refreshed
// tokens while tray and panel handlers, or the dashboard's refresh, can act at any moment.
type monitor struct {
	// onPublish shows the state wherever else it is shown: the menu bar app repaints the tray and the
	// panel, a headless run logs each new notice.
	onPublish func()

	mu             sync.Mutex
	vault          Vault
	state          panelState
	lastParkedPoll time.Time
	density        density
	autoSwitch     bool
	lastAutoSwitch time.Time
	// switched wakes the poll loop for a re-poll after the auth proxy moved accounts. nil in a
	// monitor no loop runs for (tests), where the wake-up is dropped.
	switched chan struct{}
	// sessions is the auth proxy's session affinity, which this process serves. proxyElsewhere: its own
	// proxy did not start or stopped, so a separate `vibemon proxy` may hold the port, and its book on
	// disk is read instead.
	sessions       *sessionBook
	proxyElsewhere atomic.Bool
	// watch is the traffic of the auth proxy in this process, published the state publish showed last:
	// the dashboard renders from both, so it never waits for a poll to release mu.
	watch     *sessionWatch
	published atomic.Pointer[panelState]
	// Per-account "do not call before" state, so one failing account cannot keep hammering the API.
	backoff backoffs
	// server is vibemon serve's monitor: no account is active (Claude Code's login is never read), the
	// vault is taken with vaultLock, nothing auto-switches, and the ranking is the server's.
	server bool
	// stopping ends the loop before its next tick and a poll after its current account (stop).
	stopping atomic.Bool
}

// newServerMonitor is the monitor vibemon serve runs: the poll keeps usage and every login fresh.
func newServerMonitor() *monitor {
	return &monitor{server: true, switched: make(chan struct{}, 1), sessions: &sessionBook{}}
}

// stop makes the loop start no further tick and a poll in progress end after its current account, so
// a SIGTERM's drain is not held up by a tick that started late.
func (m *monitor) stop() { m.stopping.Store(true) }

// logNotices sends each new notice to the log, once while it repeats: a process without a panel
// (a bare vibemon on Linux, vibemon serve) has nowhere else to show it.
func (m *monitor) logNotices() {
	last := ""
	m.onPublish = func() {
		if n := m.state.Notice; n != "" && n != last {
			log.Printf("vibemon: %s", n)
			last = n
		}
	}
}

type backoffState struct {
	until    time.Time
	failures int
	reason   string
}

// penalise records a failed fetch and returns how long that account is now benched. The server's
// own Retry-After wins over our guess whenever it sends one.
func (m *monitor) penalise(uuid string, err error) time.Duration {
	return m.backoff.penalise(uuid, err, time.Now())
}

// benched reports whether an account is still serving a backoff, and for how much longer.
func (m *monitor) benched(uuid string) (backoffState, bool) {
	return m.backoff.waiting(uuid, time.Now())
}

// backoffs is per-account "do not call before" after failed calls: doubling from backoffBase up to
// backoffCap, and the server's own Retry-After whenever it sends one. The monitor keeps one for usage
// polls, the auth proxy one for parked-token refreshes. Not safe for concurrent use.
type backoffs map[string]backoffState

func (b *backoffs) penalise(key string, err error, now time.Time) time.Duration {
	if *b == nil {
		*b = backoffs{}
	}
	s := (*b)[key]
	// The store holds a refresh back before anything is sent: no provider to spare and no failure of
	// the account. It is asked again as often as the row is read; the store keeps a longer wait itself.
	if errors.Is(err, state.ErrAttemptOpen) || errors.Is(err, state.ErrWaiting) {
		// A wait that runs already, of a failure at the provider, is not shortened.
		if until := now.Add(storeRetry); until.After(s.until) {
			s.reason, s.until = truncate(err.Error(), 90), until
		}
		(*b)[key] = s
		return s.until.Sub(now)
	}
	s.failures++

	wait := backoffBase << min(s.failures-1, 8)
	var rl *rateLimitError
	if errors.As(err, &rl) {
		s.reason = "rate limited"
		if rl.RetryAfter > 0 {
			wait = rl.RetryAfter
		}
	} else {
		s.reason = truncate(err.Error(), 90)
	}
	wait = min(wait, backoffCap)

	s.until = now.Add(wait)
	(*b)[key] = s
	return wait
}

func (b backoffs) waiting(key string, now time.Time) (backoffState, bool) {
	s, ok := b[key]
	if !ok || now.After(s.until) {
		return backoffState{}, false
	}
	return s, true
}

func newMonitor() *monitor {
	saved := loadPrefs()
	return &monitor{density: saved.Density, autoSwitch: saved.AutoSwitch, switched: make(chan struct{}, 1),
		sessions: loadSessionBook(sessionsPath(), time.Now()), watch: newSessionWatch(webWake)}
}

// run is everything the app does besides showing itself: the dashboard, both auth proxies and the
// poll loop, which never returns. A taken port (a foreground `vibemon proxy`, say) only costs that
// one server, not the app.
func (m *monitor) run() {
	go m.serveWeb()
	hooks := proxyHooks{moveOn: m.moveOnLimit, notify: func(msg string) { go m.notify(msg) }, watch: m.watch}
	claude := func() error {
		err := serveProxy(hooks, m.sessions)
		m.proxyElsewhere.Store(true)
		return err
	}
	for _, serve := range []func() error{claude, serveCodexProxy} {
		go func() {
			if err := serve(); err != nil {
				log.Printf("vibemon: %v", err)
			}
		}()
	}
	m.loop()
}

func (m *monitor) loop() {
	m.poll(true)
	tick := time.NewTicker(activePollInterval)
	defer tick.Stop()
	for !m.stopping.Load() {
		select {
		case <-tick.C:
			if m.stopping.Load() {
				return
			}
			m.poll(false)
		case <-m.switched:
			m.repoll()
		}
	}
}

// poll refreshes usage and, when auto-rotation is armed, may swap the active account. A switch
// invalidates everything just gathered (the active flags above all), so it re-polls once.
func (m *monitor) poll(includeParked bool) {
	if m.pollOnce(includeParked) {
		m.repoll()
	}
}

// repoll polls everything again after a switch, keeping the switch's notice, which a poll rebuilds
// the state without.
func (m *monitor) repoll() {
	m.mu.Lock()
	notice := m.state.Notice
	m.mu.Unlock()

	m.pollOnce(true)

	m.mu.Lock()
	m.state.Notice = notice
	m.publish()
	m.mu.Unlock()
}

// moveOnLimit is what the auth proxy in this process does about a usage limit: moveOffLimit, with
// the notice in the panel (or the journal) at once and a re-poll after a switch. It runs whatever
// the auto-switch toggle says: a refused account is of no use to anyone until its reset. m.mu is
// held across the move, so the poll's notice and the switch's do not cross.
func (m *monitor) moveOnLimit(limited proxyCreds, earlier []proxyCreds, until time.Time, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock() // a panic in here must not leave every poll and every later limit waiting
	to, notice, err := moveOffLimit(limited, earlier, until, reason)
	if notice != "" {
		m.state.Notice = notice
		m.publish()
	}
	if to != nil {
		m.lastAutoSwitch = time.Now()
		select {
		case m.switched <- struct{}{}: // the loop re-polls
		default:
		}
	}
	return err
}

// pollOnce refreshes usage for the active account every tick and for parked accounts far less
// often: each parked poll may burn a token refresh, and their numbers barely move while unused.
// It reports whether it auto-switched accounts.
func (m *monitor) pollOnce(includeParked bool) (switched bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopping.Load() {
		return false
	}
	// A CLI add-token during this tick's HTTP calls must not be clobbered by the save below. The server
	// refreshes logins here and so fails closed: without the lock it refreshes nothing.
	var unlock func()
	if m.server {
		var err error
		if unlock, err = vaultLock(true); err != nil {
			m.state.Notice = "poll skipped: " + err.Error()
			m.publish()
			return false
		}
	} else {
		unlock = lockVault()
	}
	defer unlock()

	v, err := loadVault()
	if err != nil {
		m.state = panelState{Notice: err.Error(), UpdatedAt: time.Now()}
		m.publish()
		return false
	}
	m.vault = v
	// The CLI writes the orders and reserves while the app runs; they are read on every tick.
	saved := loadPrefs()
	if len(v) == 0 {
		notice := "No accounts yet: log in with Claude Code, then Capture (vibemon capture)."
		if m.server {
			notice = serverNoAccounts
		}
		m.state = panelState{Notice: notice, UpdatedAt: time.Now()}
		m.publish()
		return false
	}

	if includeParked || time.Since(m.lastParkedPoll) >= parkedPollInterval {
		m.lastParkedPoll = time.Now()
		includeParked = true
	}

	active := ""
	if !m.server {
		active = activeUUID(v) // a server reads no Claude Code login: none of its accounts is active
	}
	previous := map[string]*Usage{}
	for _, a := range m.state.Accounts {
		previous[a.UUID] = a.Usage
	}
	fleet := readFleet()
	polled := map[string]Usage{}
	book, recent := m.sessions, activePollInterval
	if m.proxyElsewhere.Load() {
		book, recent = loadSessionBook(sessionsPath(), time.Now()), activePollInterval+sessionSeenWrite // Seen on disk lags
	}
	serving := book.counts(time.Now().Add(-recent))
	sessions := book.counts(time.Now().Add(-sessionLoadWindow))

	accounts := make([]panelAccount, 0, len(v))
	for _, a := range v.sorted() {
		isActive := a.UUID == active
		pa := panelAccount{
			UUID: a.UUID, Kind: a.kind(), Email: a.Email, Label: a.Label, OrgName: a.OrgName,
			Plan: a.planLabel(), Active: isActive, NeedsReauth: a.NeedsReauth, APIKey: a.APIKey != "",
			HasToken: a.HeadlessToken != "", HasLogin: a.OAuth.AccessToken != "",
			Turns: fleet.turnsLastHour(a.UUID), Reserve: saved.reserve(a.UUID), Sessions: sessions[a.UUID],
		}
		if a.kind() == kindCodex {
			// A Codex account has one thing instead of a login and a token: its home.
			pa.HasLogin = codexLoggedIn(codexHome(a.Email))
			pa.HasToken = pa.HasLogin
		}
		if b, ok := fleet.benched(a.UUID); ok {
			until := b.Until
			pa.BenchedUntil, pa.BenchReason = &until, b.Reason
		}
		if m.server && a.kind() == kindCodex && pa.HasLogin && !m.stopping.Load() {
			// No codex runs in a server's pooled homes: the poll refreshes a stale token itself, under
			// the vault lock it holds (lock order: vault.lock, then the home's lock).
			home := codexHome(a.Email)
			if auth, err := readCodexAuth(home); err == nil && auth.due(time.Now()) {
				if _, err := refreshCodexAuth(home, auth.Tokens.AccessToken, time.Now()); err != nil {
					log.Printf("vibemon: refresh of %s failed: %v", a.Email, err)
				}
			}
		}
		switch state, waiting := m.benched(a.UUID); {
		case m.stopping.Load():
			pa.Usage = previous[a.UUID] // stopping: the poll ends after the account it was at
		case a.Interrupted:
			pa.Error = "a refresh was interrupted: sign in again"
		case pa.APIKey && m.server:
			// An API key has no windows; nothing to show and nothing wrong.
		case pa.APIKey:
			pa.Error = "API key: used by vibemon serve only"
		case m.server && !pa.HasLogin && a.kind() == kindClaude:
			// A token-only account: what the answers' headers said, as cached in fleet.json.
			if u, ok := fleet.Usage[a.UUID]; ok {
				pa.Usage = &u
			}
		case !pa.HasLogin && a.kind() == kindCodex:
			pa.Error = "not logged in: vibemon codex add " + a.Email
		case !pa.HasLogin:
			pa.Error = "headless token only, no usage"
		case waiting:
			// Still serving a backoff: show the last good numbers rather than hammering the API.
			pa.Usage = previous[a.UUID]
			pa.Error = fmt.Sprintf("%s, retrying in %s", state.reason,
				time.Until(state.until).Round(time.Second))
		// A Codex poll is a plain GET that refreshes nothing, and these numbers drive the rotation
		// of every headless review, so they are refreshed on every tick rather than the parked one.
		// So are an account's that served a session on the auth proxy since the last tick: its
		// numbers move, and they decide where the next session goes and when a running one leaves.
		case isActive || includeParked || a.kind() == kindCodex || serving[a.UUID] > 0:
			u, err := usageFor(v, a, isActive)
			switch {
			case errors.Is(err, errLoginTokenExpired):
				// Nothing was asked: no backoff, so the first tick after Claude Code's refresh polls.
				pa.Usage = previous[a.UUID]
				pa.Error = err.Error()
			case err != nil:
				wait := m.penalise(a.UUID, err)
				pa.Usage = previous[a.UUID] // keep the last good numbers on screen
				pa.Error = fmt.Sprintf("%s, retrying in %s",
					truncate(err.Error(), 90), wait.Round(time.Second))
			default:
				delete(m.backoff, a.UUID)
				pa.Usage = &u
				polled[a.UUID] = u
			}
		default:
			pa.Usage = previous[a.UUID]
		}
		pa.NeedsReauth = a.NeedsReauth
		accounts = append(accounts, pa)
	}
	cacheUsage(polled)
	for k, u := range polled {
		fleet.Usage[k] = u
		fleet.noteReserveEntries(k, u, saved.reserve(k), time.Now())
	}
	for j := range accounts {
		key := accounts[j].UUID
		accounts[j].ReserveMin, accounts[j].InReserve = saved.reserveMin(key), fleet.enteredReserve(key, accounts[j].Usage)
	}
	o := switchPick
	o.Server = m.server
	ranked, _, _ := rank(v, saved, &fleet, o)
	for i, c := range ranked {
		for j := range accounts {
			if accounts[j].UUID == c.Account.UUID {
				accounts[j].Rank = i + 1
			}
		}
	}

	var autoOrder []string
	for _, pick := range []pickOptions{switchPick, codexPick} {
		keys, _ := prefs{}.accountOrder(v, "/", pick.Kind, judgeAll(v, saved, &fleet, pick, time.Now()), "")
		autoOrder = append(autoOrder, keys...)
	}
	m.state = panelState{Accounts: accounts, UpdatedAt: time.Now(), Order: saved.Order,
		CodexOrder: saved.CodexOrder, Projects: saved.Projects, Reserve: saved.Reserve, AutoOrder: autoOrder}
	if err := saveVault(v); err != nil {
		m.state.Notice = "vault save failed: " + err.Error()
	}
	if !m.server {
		goesOn := func(uuid string) bool { return runsAlone(v, saved, &fleet, uuid) }
		usable := func(uuid string) bool { return usableByHand(v, &fleet, uuid) }
		switched = m.autoRotate(active, noteLogin(active, fleet.Login), ranked, goesOn, usable)
	}
	m.publish()
	return switched
}

// runsAlone judges one account as the switch pick would, listed in the order or not, under p's
// reserves.
func runsAlone(v Vault, p prefs, st *fleetState, uuid string) bool {
	a, ok := v[uuid]
	if !ok {
		return false
	}
	o := switchPick
	o.Only = a.Email
	run, _, _ := rank(v, p, st, o)
	return len(run) == 1
}

// usableByHand is runsAlone against the account's real limit rather than its budget: working on a
// reserve account by hand is what the reserve is kept for.
func usableByHand(v Vault, st *fleetState, uuid string) bool {
	return runsAlone(v, prefs{}, st, uuid)
}

// autoRotate moves Claude Code off its login, while auto-switch is armed, only when the login cannot
// go on (goesOn, judged by itself, listed in the order or not): a limit, a bench, a dead login, or
// its reserve's budget unless it was chosen by hand. It then goes to the first account the order
// ranks usable (ranked, a switchPick), at most once per autoSwitchCooldown. A login that can go on is never left for balance, whatever the paces say:
// sessions off the auth proxy and requests without a session id follow the login, and a switch
// costs them their reasoning, which is bound to the account's organization. A login made by hand
// (login, the record in fleet.json) holds until that account is no longer usable even past its
// reserve (usable: usableByHand). Caller must hold m.mu.
//
// Requests without a session id follow at once and sessions off the proxy when they restart;
// sessions on the proxy keep their own accounts.
func (m *monitor) autoRotate(active string, login *loginRecord, ranked []candidate, goesOn, usable func(uuid string) bool) bool {
	// An account vibemon has not captured is never switched away from: its login exists nowhere else.
	if !m.autoSwitch || active == "" || goesOn(active) {
		return false
	}
	if time.Since(m.lastAutoSwitch) < autoSwitchCooldown {
		return false
	}
	if held := login != nil && login.ByHand && login.Account == active; held {
		if usable(active) {
			return false
		}
		releaseHold()
	}
	if len(ranked) == 0 {
		m.state.Notice = "No Claude account is usable: each one is benched, spent or needs a login."
		return false
	}
	to, err := takeOver(m.vault, active, ranked)
	if err != nil {
		m.state.Notice = "auto-switch failed: " + err.Error()
		return false
	}
	if to == nil {
		return false
	}
	m.lastAutoSwitch = time.Now()
	m.state.Notice = fmt.Sprintf("Auto-switched to %s, first in the order. %s", to.Email, switchHint)
	return true
}

// noteLogin keeps the login record current. A login no vibemon switch recorded was made outside it
// (claude auth login) and counts as made by hand; the first one ever seen holds nothing. Caller holds
// vault.lock, as every switch that records itself does.
func noteLogin(active string, login *loginRecord) *loginRecord {
	if active == "" || login != nil && login.Account == active {
		return login
	}
	return recordLogin(active, login != nil)
}

// notify shows msg in the panel (the journal on Linux) until the next poll.
func (m *monitor) notify(msg string) {
	m.mu.Lock()
	m.state.Notice = msg
	m.mu.Unlock()
	m.emit()
}

// emit re-sends the current state without re-polling: the panel opened or a notice changed.
func (m *monitor) emit() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.publish()
}

// publish shows the current state everywhere it is shown. Caller must hold m.mu.
func (m *monitor) publish() {
	if m.onPublish != nil {
		m.onPublish()
	}
	shown := m.state
	m.published.Store(&shown)
	webWake()
}
