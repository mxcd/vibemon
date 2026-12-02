package main

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"sync"
	"sync/atomic"
	"time"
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
	backoffCap  = 30 * time.Minute

	// The least time between two automatic switches. Each one moves what runs on the active login,
	// requests without a session id and sessions off the proxy, and costs them their prompt cache. A
	// switch away from an account that could go on only balances the usage, and waits longer.
	autoSwitchCooldown = 5 * time.Minute
	balanceDwell       = 15 * time.Minute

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
	Turns        int        `json:"turns"`
	BenchedUntil *time.Time `json:"benchedUntil,omitempty"`
	BenchReason  string     `json:"benchReason,omitempty"`
	// Reserve is the percent kept back from the pool, marked on the bars.
	Reserve float64 `json:"reserve,omitempty"`
	// Sessions is how many sessions on the auth proxy the account served in the last hour.
	Sessions int `json:"sessions,omitempty"`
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
	// lastActive is the account this monitor last saw active or made active. When the next poll
	// finds another one, a switch was made by hand (panel, tray, vibemon switch), and held keeps
	// auto-switch off it until it is no longer usable: an explicit choice outranks the order.
	lastActive string
	held       heldAccount
	// switched wakes the poll loop for a re-poll after the auth proxy moved accounts. nil in a
	// monitor no loop runs for (tests), where the wake-up is dropped.
	switched chan struct{}
	// sessions is the auth proxy's session affinity, which this process serves.
	sessions *sessionBook
	// Per-account "do not call before" state, so one failing account cannot keep hammering the API.
	backoff backoffs
}

type backoffState struct {
	until    time.Time
	failures int
	reason   string
}

// heldAccount is the account switched to by hand. The auth proxy reads it without m.mu, which a poll
// holds across its HTTP calls.
type heldAccount struct{ v atomic.Value }

func (h *heldAccount) get() string {
	s, _ := h.v.Load().(string)
	return s
}

func (h *heldAccount) set(key string) { h.v.Store(key) }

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

// prefs lays the preferences the monitor owns over whatever is on disk right now. The account
// orders and project policies are written by the CLI too (`vibemon codex add` appends to the Codex
// one), so saving an in-memory copy from a tray toggle would quietly undo them.
// Caller must hold m.mu.
func (m *monitor) prefs() prefs {
	p := loadPrefs()
	p.Density, p.AutoSwitch = m.density, m.autoSwitch
	return p
}

func newMonitor() *monitor {
	saved := loadPrefs()
	return &monitor{density: saved.Density, autoSwitch: saved.AutoSwitch, switched: make(chan struct{}, 1),
		sessions: loadSessionBook(sessionsPath(), time.Now())}
}

// run is everything the app does besides showing itself: the dashboard, both auth proxies and the
// poll loop, which never returns. A taken port (a foreground `vibemon proxy`, say) only costs that
// one server, not the app.
func (m *monitor) run() {
	go m.serveWeb()
	hooks := proxyHooks{moveOn: m.moveOnLimit, held: func(key string) bool { return m.held.get() == key },
		notify: func(msg string) { go m.notify(msg) }}
	claude := func() error { return serveProxy(hooks, m.sessions) }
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
	for {
		select {
		case <-tick.C:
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
// the auto-switch toggle says: a refused account is of no use to anyone until its reset.
//
// m.mu is held across the move, so the next poll cannot mistake the switch for one made by hand.
func (m *monitor) moveOnLimit(limited proxyCreds, earlier []proxyCreds, until time.Time, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock() // a panic in here must not leave every poll and every later limit waiting
	to, notice, err := moveOffLimit(limited, earlier, until, reason)
	if notice != "" {
		m.state.Notice = notice
		m.publish()
	}
	if to != nil {
		m.lastAutoSwitch, m.lastActive = time.Now(), to.UUID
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
	unlock := lockVault() // a CLI add-token during this tick's HTTP calls must not be clobbered by the save below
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
		m.state = panelState{Notice: "No accounts yet: log in with Claude Code, then Capture (vibemon capture).", UpdatedAt: time.Now()}
		m.publish()
		return false
	}

	if includeParked || time.Since(m.lastParkedPoll) >= parkedPollInterval {
		m.lastParkedPoll = time.Now()
		includeParked = true
	}

	active := activeUUID(v)
	previous := map[string]*Usage{}
	for _, a := range m.state.Accounts {
		previous[a.UUID] = a.Usage
	}
	fleet := readFleet()
	polled := map[string]Usage{}
	serving := m.sessions.counts(time.Now().Add(-activePollInterval))
	sessions := m.sessions.counts(time.Now().Add(-sessionIdleRepick))

	accounts := make([]panelAccount, 0, len(v))
	for _, a := range v.sorted() {
		isActive := a.UUID == active
		pa := panelAccount{
			UUID: a.UUID, Kind: a.kind(), Email: a.Email, Label: a.Label, OrgName: a.OrgName,
			Plan: a.planLabel(), Active: isActive, NeedsReauth: a.NeedsReauth,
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
		switch state, waiting := m.benched(a.UUID); {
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
			if err != nil {
				wait := m.penalise(a.UUID, err)
				pa.Usage = previous[a.UUID] // keep the last good numbers on screen
				pa.Error = fmt.Sprintf("%s, retrying in %s",
					truncate(err.Error(), 90), wait.Round(time.Second))
			} else {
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
	}
	o := switchPick
	o.Current = active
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
	usable := func(uuid string) bool { return usableByHand(v, &fleet, uuid) }
	switched = m.autoRotate(active, ranked, usable)
	m.publish()
	return switched
}

// usableByHand judges an account switched to by hand as the switch pick would, listed in the order
// or not, but against its real limit rather than its budget: working on a reserve account by hand is
// what the reserve is kept for.
func usableByHand(v Vault, st *fleetState, uuid string) bool {
	a, ok := v[uuid]
	if !ok {
		return false
	}
	o := switchPick
	o.Only = a.Email
	run, _, _ := rank(v, prefs{}, st, o)
	return len(run) == 1
}

// autoRotate keeps Claude Code on the first account the order ranks usable (ranked, a switchPick with
// the active account as Current) while auto-switch is armed. That covers the active account running
// out, being benched or reaching its reserve, one listed ahead of it coming back, and another in the
// auto slot falling clearly further behind its schedule (stayPut), which is what balances the
// accounts. Leaving an account that cannot go on waits autoSwitchCooldown after the last switch, a
// balance switch balanceDwell. A switch made by hand holds until that account is no longer usable
// (usable: usableByHand, up to its real limit, its reserve included). Caller must hold m.mu.
//
// Requests without a session id follow at once and sessions off the proxy when they restart;
// sessions on the proxy keep their own accounts.
//
// ponytail: "made by hand" is every switch this monitor did not make, so a switch by a separate
// `vibemon proxy` (only when the app's own proxy could not take the port) is held too. Upgrade path:
// record each switch's origin in fleet.json.
func (m *monitor) autoRotate(active string, ranked []candidate, usable func(uuid string) bool) bool {
	if m.lastActive != "" && active != m.lastActive {
		m.held.set(active)
	}
	m.lastActive = active
	// An account vibemon has not captured is never switched away from: its login exists nowhere else.
	if !m.autoSwitch || active == "" {
		return false
	}
	wait := autoSwitchCooldown
	if slices.ContainsFunc(ranked, func(c candidate) bool { return c.Account.UUID == active }) {
		wait = balanceDwell
	}
	if time.Since(m.lastAutoSwitch) < wait {
		return false
	}
	if m.held.get() == active && usable(active) {
		return false
	}
	m.held.set("")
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
	m.lastAutoSwitch, m.lastActive = time.Now(), to.UUID
	m.state.Notice = fmt.Sprintf("Auto-switched to %s, first in the order. %s", to.Email, switchHint)
	return true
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
	webWake()
}
