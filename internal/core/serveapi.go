package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/state"
)

// The surface of vibemon serve that cmd/vibemon wires the dashboard and API to (plan D1): opening
// and running the server, the pool as the dashboard shows it, and the account operations the CLI
// verbs do, run through the same functions so the credential rules hold unchanged. Nothing here
// returns a credential.

// ServeOptions says where serve's configuration is: --config, else VIBEMON_CONFIG, else
// $VIBEMON_STATE/server.json (optional); Listen and Ops, when set, replace the file's listeners.
type ServeOptions struct {
	ConfigPath string
	Listen     string
	Ops        string
	// Shared, when set, is the store several replicas share; nil keeps the files. Such a serve needs no
	// writable directory and takes no serve.lock: it is one replica, and who runs it decides when it
	// loads the state and admits requests (replica.go).
	Shared state.Store
	// Now is the clock of a shared serve, the database's; nil is this computer's.
	Now func() time.Time
}

// Serve is an opened vibemon serve: its configuration read, both listeners bound. With files it holds
// serve.lock and has its state loaded (loadState: a vault that does not read refuses the start, a torn
// runs.json is set aside).
type Serve struct {
	server        *server
	public, ops   net.Listener
	release       func()
	serving       *serving // the listeners of a shared serve, from Listen on
	PublicAddress string
	OpsAddress    string
}

// OpenServe opens serve as cmdServe did: one server per state directory, or one replica of those on a
// shared store.
func OpenServe(options *ServeOptions) (*Serve, error) {
	if options == nil {
		options = &ServeOptions{}
	}
	shared := options.Shared != nil
	if shared { // before anything is loaded
		useSharedStore(options.Shared)
	} else if err := openServeStore(); err != nil {
		return nil, err
	}
	path := serverConfigPath(options.ConfigPath)
	if shared && options.ConfigPath == "" && os.Getenv("VIBEMON_CONFIG") == "" && os.Getenv("VIBEMON_STATE") == "" {
		path = "" // a replica has no state directory: the defaults, unless a file is named
	}
	cfg, err := loadServerConfig(path)
	if err != nil {
		return nil, err
	}
	if options.Listen != "" {
		cfg.Listen = options.Listen
	}
	if options.Ops != "" {
		cfg.Ops = options.Ops
	}
	release := func() {}
	if !shared {
		if release, err = serveLock(); err != nil {
			return nil, err
		}
	}
	public, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		release()
		return nil, err
	}
	ops, err := net.Listen("tcp", cfg.Ops)
	if err != nil {
		public.Close()
		release()
		return nil, err
	}
	s := newServer(cfg)
	s.mon = newServerMonitor()
	s.mon.logNotices()
	if shared {
		s.shared, s.runStore = true, options.Shared
		if options.Now != nil {
			s.now = options.Now
		}
	} else if err := s.loadState(); err != nil {
		public.Close()
		ops.Close()
		release()
		return nil, err
	}
	return &Serve{server: s, public: public, ops: ops, release: release,
		PublicAddress: public.Addr().String(), OpsAddress: ops.Addr().String()}, nil
}

// MountApp serves the dashboard and its API on the public listener: every path but the harnesses'
// (/v1/, /backend-api/, /api/hello) goes to app (plan D10).
func (s *Serve) MountApp(app http.Handler) { s.server.app = app }

// AddReadiness makes /readyz answer 503 while check fails: the app's database.
func (s *Serve) AddReadiness(check func(context.Context) error) {
	before := s.server.ready
	s.server.ready = func(ctx context.Context) error {
		if before != nil {
			if err := before(ctx); err != nil {
				return err
			}
		}
		return check(ctx)
	}
}

// AddMetrics appends more metrics to the ops listener's /metrics, after serve's own.
func (s *Serve) AddMetrics(write func(io.Writer) error) {
	before := s.server.moreMetrics
	s.server.moreMetrics = func(w io.Writer) error {
		if before != nil {
			if err := before(w); err != nil {
				return err
			}
		}
		return write(w)
	}
}

// Run starts the poll and the loopback dashboard (unless VIBEMON_WEB is off) and serves until ctx
// ends (the first SIGTERM), then drains until the streams finish, drainSeconds pass or cut ends (a
// second signal), as cmdServe did.
func (s *Serve) Run(ctx, cut context.Context) error {
	defer s.release()
	go s.server.mon.loop()
	if os.Getenv("VIBEMON_WEB") != "off" {
		go s.server.mon.serveWeb()
	}
	log.Printf("vibemon serve %s: public listener %s, ops %s", version, s.PublicAddress, s.OpsAddress)
	err := s.server.run(ctx, cut, s.public, s.ops)
	log.Printf("vibemon serve: stopped")
	return err
}

// Close gives up an opened serve that never ran, and the history store UseHistory gave it.
func (s *Serve) Close() {
	s.public.Close()
	s.ops.Close()
	s.release()
	historyStore.Store(nil)
	historyVersion.Add(1)
}

// OnChange calls hook after anything the dashboard shows changed: a poll's result, a run starting
// or ending a request. It must return at once.
func OnChange(hook func()) {
	changeHooks.Lock()
	defer changeHooks.Unlock()
	changeHooks.list = append(changeHooks.list, hook)
}

// Accounts is every account as the last poll published it, by kind and email: no vault read, so the
// dashboard's live reads cost no keychain or file access.
func (s *Serve) Accounts() []model.PoolAccount {
	state := s.server.mon.shown()
	now := s.server.now()
	s.server.mu.Lock()
	live := s.server.liveCountsLocked("", now)
	s.server.mu.Unlock()
	accounts := make([]model.PoolAccount, 0, len(state.Accounts))
	for _, a := range state.Accounts {
		accounts = append(accounts, model.PoolAccount{Key: a.UUID, Kind: a.Kind, Email: a.Email, Label: a.Label, Plan: a.Plan,
			Organization: a.OrgName, APIKey: a.APIKey, HasLogin: a.HasLogin, HasToken: a.HasToken, NeedsReauth: a.NeedsReauth,
			Error: a.Error, BenchedUntil: a.BenchedUntil, BenchReason: a.BenchReason, Reserve: a.Reserve, ReserveMin: a.ReserveMin,
			Rank: a.Rank, Usage: modelUsage(a.Usage, a.keep(), state.UpdatedAt), LiveRuns: live[a.UUID]})
	}
	slices.SortStableFunc(accounts, func(a, b model.PoolAccount) int {
		if a.Kind != b.Kind {
			return strings.Compare(a.Kind, b.Kind)
		}
		return strings.Compare(strings.ToLower(a.Email), strings.ToLower(b.Email))
	})
	return accounts
}

// Runs is every run serve knows, the latest first.
func (s *Serve) Runs() []model.PoolRun {
	now := s.server.now()
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	runs := make([]model.PoolRun, 0, len(s.server.runs))
	for id, r := range s.server.runs {
		run := model.PoolRun{ID: id, Account: r.Account, UserID: r.UserID, APIKeyID: r.APIKeyID, Pool: r.Pool,
			FirstAt: r.FirstAt, LastAt: r.LastAt, InFlight: r.inflight, Live: s.server.liveLocked(r, now)}
		for _, u := range r.Usage {
			c := u.clone()
			run.Usage = append(run.Usage, model.RunUsage{Model: c.Model, Billing: c.Billing, Unpriced: c.Unpriced, Tokens: c.Tokens, CostMicroUSD: c.CostMicroUSD})
		}
		runs = append(runs, run)
	}
	slices.SortFunc(runs, func(a, b model.PoolRun) int { return b.LastAt.Compare(a.LastAt) })
	return runs
}

// Filings is every account the vault holds now under its filing id, which is what a named pool
// holds, and whether it can take a run.
func (s *Serve) Filings() ([]model.PoolFiling, error) {
	v, err := loadVault()
	if err != nil {
		return nil, err
	}
	rows := s.server.readinessNow()
	filings := make([]model.PoolFiling, 0, len(v))
	for _, a := range v.sorted() {
		filings = append(filings, model.PoolFiling{ID: a.ID, Key: a.UUID, Kind: a.kind(), Name: a.Email, Ready: rows[a.UUID].ready})
	}
	return filings, nil
}

// TakeLeaseBatch answers the lease usage to move into the database as one batch: the oldest batch
// not yet acknowledged (a write that failed, or one made before a restart), else a new one of every
// lease run's pending usage, which leaves the runs. A batch, new or old, is in runs.json before it is
// answered, so a crash after the database's commit replays it under its id, which the database
// skips; an empty batch (no ID) when there is nothing to move, or once the exit wrote runs.json.
func (s *Serve) TakeLeaseBatch() (model.LeaseBatch, error) {
	s.server.mu.Lock()
	if s.server.stopped {
		s.server.mu.Unlock()
		return model.LeaseBatch{}, nil
	}
	if len(s.server.leaseBatches) > 0 {
		// It is in runs.json only if a save since it was made succeeded: saveRuns writes when the
		// table is behind (a failed save leaves it so) and is a no-op when the last save has it.
		batch := s.server.leaseBatches[0]
		s.server.mu.Unlock()
		if err := s.server.saveRuns(); err != nil {
			return model.LeaseBatch{}, fmt.Errorf("the batch of lease usage is not in %s yet: %w", runsPath(), err)
		}
		return batch, nil
	}
	batch := s.server.takePendingLocked()
	s.server.mu.Unlock()
	if len(batch.Usage) == 0 {
		return model.LeaseBatch{}, nil
	}
	if err := s.server.saveRuns(); err != nil {
		return model.LeaseBatch{}, fmt.Errorf("the batch of lease usage is not in %s yet: %w", runsPath(), err)
	}
	return batch, nil
}

// takePendingLocked moves the lease runs' pending usage into a new batch for the next save; a batch
// without usage is none.
func (s *server) takePendingLocked() model.LeaseBatch {
	var batch model.LeaseBatch
	for id, r := range s.runs {
		if !r.Lease || len(r.Pending) == 0 && r.PendingUnmetered == 0 {
			continue
		}
		batch.Usage = append(batch.Usage, model.LeaseUsage{TokenID: id, Lines: usageLines(r.Pending), Unmetered: r.PendingUnmetered})
		r.Pending, r.PendingUnmetered = nil, 0
	}
	if len(batch.Usage) == 0 {
		return batch
	}
	id := make([]byte, 16)
	rand.Read(id)
	batch.ID = hex.EncodeToString(id)
	s.leaseBatches = append(s.leaseBatches, batch)
	s.dirty = true
	return batch
}

// AckLeaseBatch forgets a batch the database committed.
func (s *Serve) AckLeaseBatch(id string) {
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	s.server.leaseBatches = slices.DeleteFunc(s.server.leaseBatches, func(b model.LeaseBatch) bool { return b.ID == id })
	s.server.dirty = true
}

// Active says whether this process is still the one that serves (state.Store.Active).
func (s *Serve) Active() bool { return store.Active() }

// HeldLeaseUsage is what the process holds of the lease tokens with the ids: the pending usage and
// the requests in flight (a token it holds nothing of is absent), and every batch not yet
// acknowledged, whole: the caller asks the database which of them it holds already.
func (s *Serve) HeldLeaseUsage(ids []string) (map[string]model.LeaseUsage, []model.LeaseBatch) {
	s.server.mu.Lock()
	defer s.server.mu.Unlock()
	held := map[string]model.LeaseUsage{}
	for _, id := range ids {
		if r := s.server.runs[id]; r != nil && r.Lease {
			held[id] = model.LeaseUsage{TokenID: id, Lines: usageLines(r.Pending), Unmetered: r.PendingUnmetered, InFlight: r.inflight}
		}
	}
	return held, slices.Clone(s.server.leaseBatches)
}

// usageLines is totals as one line per model, billing and kind, in a fixed order.
func usageLines(totals []usageTotal) []model.LeaseUsageLine {
	var lines []model.LeaseUsageLine
	for _, t := range totals {
		for _, kind := range slices.Sorted(maps.Keys(t.Tokens)) {
			lines = append(lines, model.LeaseUsageLine{Model: t.Model, Kind: kind, Billing: t.Billing, Tokens: t.Tokens[kind],
				CostMicroUSD: t.CostMicroUSD[kind], Unpriced: t.Unpriced})
		}
	}
	return lines
}

// Refresh polls every account now, in the background.
func (s *Serve) Refresh() { go s.server.mon.poll(true) }

// The account operations of the dashboard run the CLI's functions with an admission: check runs
// under vault.lock before anything is written (Admit). A refusal of the check comes back as it is,
// a store that did not answer and a handover as model.ErrBusy, any other failure as model.Invalid with
// core's own words: the credential was not one vibemon takes (core's messages never quote a
// credential).

// admission wraps a dashboard's check: it tells the check's own refusal from core's, and keeps what
// the vault held under every key the write reaches, read under vault.lock (which the operation holds
// while it admits) before anything is written, so that a write whose transaction does not commit can
// be put back (review round 5, finding 2).
type admission struct {
	check Admit
	own   error
	vault Vault    // the vault as it was before the write
	keys  []string // every key the write reaches, the account's and every entry it merges
}

func (a *admission) admit(key string, exists bool) error {
	if err := a.check(key, exists); err != nil {
		a.own = err
		return err
	}
	if a.vault == nil {
		v, err := loadVault()
		if err != nil {
			return err
		}
		a.vault = v
	}
	if !slices.Contains(a.keys, key) {
		a.keys = append(a.keys, key)
	}
	return nil
}

// refusal is the check's own refusal and a store that did not answer as they are, a process that stood
// down as model.ErrBusy (it calls no provider any more, which says nothing about the login), and any
// other failure as model.Invalid with core's words.
func (a *admission) refusal(err error) error {
	if errors.Is(err, model.ErrBusy) || a.own != nil && errors.Is(err, a.own) {
		return err
	}
	if errors.Is(err, state.ErrNotActive) {
		return fmt.Errorf("%w: %w", model.ErrBusy, err)
	}
	return model.Invalid(err.Error())
}

// errChangedSince: the vault no longer holds what the write brought; an undo keeps what is there.
var errChangedSince = errors.New("changed since the add wrote it: kept as it is")

// undo puts back what the admitted write replaced, under vault.lock: only while ours says the vault
// still holds what the write brought, so a login the server refreshed since (or anything else that
// changed it) stays. A key the write created goes; a key it merged away gets its entry back. The
// account's own key, when it existed, gets back only what the write set (fields: a setup-token, an
// API key and its budget), so a login the poll refreshed meanwhile in the same entry stays (review
// round 6, finding 1); without fields (a login, a ChatGPT login's entry) the write set the whole entry
// and it goes back whole. home, for a ChatGPT login, is compared and put back under the home's refresh
// lock as well. What the write moved in prefs (an order or reserve of a merged key) stays.
func (s *Serve) undo(a *admission, account string, ours func(v Vault) bool, fields func(before, now *Account), home *homeFiling) func() error {
	return func() error {
		unlock, err := vaultLock(true)
		if err != nil {
			return fmt.Errorf("vault.lock: %w", err)
		}
		defer unlock()
		v, err := loadVault()
		if err != nil {
			return err
		}
		if !ours(v) {
			return errChangedSince
		}
		if home != nil {
			if err := home.putBack(); err != nil {
				return err
			}
		}
		for _, key := range a.keys {
			held := a.vault[key]
			// A Claude login goes back, or goes, with its entry.
			if now := v[key]; fields == nil && (held == nil || held.kind() == kindClaude) && (now == nil || now.kind() == kindClaude) {
				var before OAuth
				if held != nil {
					before = held.OAuth
				}
				if _, codex := codexEmailOfKey(key); !codex {
					if err := fileClaudeLogin(key, before); err != nil {
						return err
					}
				}
			}
			switch {
			case held == nil:
				delete(v, key)
			case key == account && fields != nil && v[key] != nil:
				fields(held, v[key])
			default:
				v[key] = held
			}
		}
		if len(v) == 0 {
			err = dropVault()
		} else {
			err = saveVault(v)
		}
		if err != nil {
			return err
		}
		s.changedVault()
		return nil
	}
}

// homeFiling is a ChatGPT login's auth.json as a write found it (nil: none) and as it wrote it.
type homeFiling struct {
	home          string
	before, after []byte
}

// putBack restores the home's auth.json under its refresh lock, unless a refresh changed it since.
func (h *homeFiling) putBack() error {
	if isOwnCodexHome(h.home) {
		return fmt.Errorf("%s is the interactive login (~/.codex) and is never written by vibemon", h.home)
	}
	release, err := lockLogin(h.home)
	if err != nil {
		return err
	}
	defer release()
	if held, err := readCodexLogin(h.home); err != nil || !bytes.Equal(held, h.after) {
		return errChangedSince
	}
	if h.before == nil {
		return removeCodexLogin(h.home)
	}
	return writeCodexLogin(h.home, h.before)
}

// AddClaudeLogin stores the login of a .credentials.json, as capture --stdin does.
func (s *Serve) AddClaudeLogin(raw []byte, check Admit) (*model.Filing, error) {
	admitted := &admission{check: check}
	a, err := captureFromAs(raw, admitted.admit)
	if err != nil {
		return nil, admitted.refusal(err)
	}
	sent := a.OAuth // the server's path refreshes nothing: what it filed is what came in
	s.changedVault()
	return &model.Filing{Key: a.UUID, Undo: s.undo(admitted, a.UUID, func(v Vault) bool {
		held := v[a.UUID]
		return held != nil && held.OAuth.AccessToken == sent.AccessToken && held.OAuth.RefreshToken == sent.RefreshToken
	}, nil, nil)}, nil
}

// AddClaudeToken stores a claude setup-token for the email, as add-token does.
func (s *Serve) AddClaudeToken(email, token string, check Admit) (*model.Filing, error) {
	unlock, err := vaultLock(true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return nil, err
	}
	admitted := &admission{check: check}
	a, err := addHeadlessTokenAs(v, email, strings.TrimSpace(token), admitted.admit)
	if err != nil {
		return nil, admitted.refusal(err)
	}
	sent := a.HeadlessToken
	s.changedVault()
	return &model.Filing{Key: a.UUID, Undo: s.undo(admitted, a.UUID, func(v Vault) bool {
		return v[a.UUID] != nil && v[a.UUID].HeadlessToken == sent
	}, func(before, now *Account) { now.HeadlessToken = before.HeadlessToken }, nil)}, nil
}

// AddAPIKey stores an API key as an account of its own, as add-key does; a negative budget keeps the
// stored one.
func (s *Serve) AddAPIKey(kind, name, key string, budget float64, check Admit) (*model.Filing, error) {
	if kind != kindClaude && kind != kindCodex {
		return nil, model.Invalid(fmt.Sprintf("unknown kind %q: claude or codex", kind))
	}
	unlock, err := vaultLock(true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return nil, err
	}
	admitted := &admission{check: check}
	a, err := addKeyAs(v, kind, name, key, budget, admitted.admit)
	if err != nil {
		return nil, admitted.refusal(err)
	}
	sent := a.APIKey
	s.changedVault()
	return &model.Filing{Key: a.UUID, Undo: s.undo(admitted, a.UUID, func(v Vault) bool {
		return v[a.UUID] != nil && v[a.UUID].APIKey == sent
	}, func(before, now *Account) { now.APIKey, now.BudgetUSD = before.APIKey, before.BudgetUSD }, nil)}, nil
}

// AddCodexLogin stores the ChatGPT login of an auth.json, as codex add --auth-stdin does; email, when
// set, must be the login's.
func (s *Serve) AddCodexLogin(raw []byte, email string, check Admit) (*model.Filing, error) {
	admitted := &admission{check: check}
	filed := &homeFiling{after: raw}
	// what the home held, read under its refresh lock right before the write (review round 6)
	home, err := adoptCodexAuthAs(raw, email, admitted.admit, func(home string, held []byte) { filed.home, filed.before = home, held })
	if err != nil {
		return nil, admitted.refusal(err)
	}
	key := codexKey(codexEmailOfHome(home))
	s.changedVault()
	return &model.Filing{Key: key, Undo: s.undo(admitted, key, func(v Vault) bool { return v[key] != nil }, nil, filed)}, nil
}

// Remove forgets the account, as remove does; a Codex home stays on disk. An account the vault does not
// hold is gone already, and no error.
func (s *Serve) Remove(key string) error {
	unlock, err := vaultLock(true)
	if err != nil {
		return fmt.Errorf("vault.lock: %w", err)
	}
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return err
	}
	a := v[key]
	if a == nil {
		return nil
	}
	// On the server nobody else uses a pooled ChatGPT login: its auth.json goes with the account, so
	// no later filing can find it in the home and revive it (review round 2, A). The CLI keeps the
	// home, where deleting it is the user's logout. It goes before the entry: after a failure the entry is
	// still there, and a second removal does the whole work.
	if a.kind() == kindCodex && a.APIKey == "" {
		if err := dropCodexLogin(a.Email); err != nil {
			return err
		}
	}
	if err := forget(v, key); err != nil {
		return err
	}
	s.changedVault()
	return nil
}

// dropCodexLogin deletes a pooled home's auth.json under the home's refresh lock.
func dropCodexLogin(email string) error {
	home := codexHome(email)
	if isOwnCodexHome(home) {
		return fmt.Errorf("%s is the interactive login (~/.codex) and is never written by vibemon", home)
	}
	// Only "there is none" is no login: a store that did not answer may hold one.
	if _, err := readCodexLogin(home); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	release, err := lockLogin(home)
	if err != nil {
		return err
	}
	defer release()
	return removeCodexLogin(home)
}

// ErrNoAccount: the vault holds no account of that key.
var ErrNoAccount = errors.New("no such account")

// Order is the kind's order list as stored: vault keys and the auto slot.
func (s *Serve) Order(kind string) []string {
	p := loadPrefs()
	if kind == kindCodex {
		return slices.Clone(p.CodexOrder)
	}
	return slices.Clone(p.Order)
}

// SetOrder stores the kind's order, as order does: every entry an account of the kind or, for
// Claude, the auto slot, none twice.
func (s *Serve) SetOrder(kind string, keys []string) error {
	if kind != kindClaude && kind != kindCodex {
		return fmt.Errorf("unknown kind %q: claude or codex", kind)
	}
	v, err := loadVault()
	if err != nil {
		return err
	}
	for i, key := range keys {
		switch {
		case key == autoSlot && kind == kindCodex:
			return errors.New("auto is for Claude accounts: name every ChatGPT account and key")
		case key != autoSlot && (v[key] == nil || v[key].kind() != kind):
			return fmt.Errorf("%q is no %s account", key, kind)
		case slices.Contains(keys[:i], key):
			return fmt.Errorf("%q is named twice", key)
		}
	}
	err = updatePrefs(func(p *prefs) error {
		if kind == kindCodex {
			p.CodexOrder = slices.Clone(keys)
		} else {
			p.Order = slices.Clone(keys)
		}
		return nil
	})
	if err == nil {
		s.changedVault()
	}
	return err
}

// SetReserve keeps percent of every window of the account back from the pool, as reserve does, and
// lets it run down to floor when floor is given (reserve --min); 0
// removes it.
func (s *Serve) SetReserve(key string, percent float64, floor *float64) error {
	v, err := loadVault()
	if err != nil {
		return err
	}
	if v[key] == nil {
		return ErrNoAccount
	}
	err = updatePrefs(func(p *prefs) error {
		if err := p.setReserve(v, key, percent); err != nil || floor == nil {
			return err
		}
		return p.setReserveMin(key, *floor)
	})
	if err == nil {
		s.changedVault()
	}
	return err
}

// changedVault drops the cached rankings and polls, so the dashboard shows the change.
func (s *Serve) changedVault() {
	s.server.dropRankings()
	s.Refresh()
}

// codexEmailOfHome is the email a Codex home is named after.
func codexEmailOfHome(home string) string {
	parts := strings.Split(strings.TrimRight(home, string(os.PathSeparator)), string(os.PathSeparator))
	return parts[len(parts)-1]
}

// Rundown is the rundown of the accounts uses lets the viewer see, over the range
// (model.ChartRanges; another reads as the default): a chart per account and gauge (session, weekly,
// model), drawn as the loopback dashboard draws it, and the pool chart per kind and window. The
// history is read on ctx, the request's.
func (s *Serve) Rundown(ctx context.Context, rangeID string, gauges []string, uses func(key string) bool) (*model.Rundown, error) {
	state := s.server.mon.shown()
	keyOf := map[string]string{}
	for _, a := range state.Accounts {
		keyOf[a.Kind+"/"+strings.ToLower(a.Email)] = a.UUID
	}
	r, now := rangeOf(rangeID), s.server.now()
	rows, err := cachedCharts(ctx, state, known(chartGauges, gauges), r, now, true)
	if err != nil {
		return nil, err
	}
	pools, err := cachedPools(ctx, state, r, now, true, uses)
	if err != nil {
		return nil, err
	}
	out := &model.Rundown{}
	for _, row := range rows {
		key := keyOf[row.Kind+"/"+strings.ToLower(row.Email)]
		if !uses(key) {
			continue
		}
		converted := model.ChartRow{AccountKey: key, Email: row.Email, Kind: row.Kind}
		for _, c := range row.Charts {
			converted.Charts = append(converted.Charts, modelChart(c))
		}
		out.Rows = append(out.Rows, converted)
	}
	for _, p := range pools {
		out.Pools = append(out.Pools, modelPool(p))
	}
	return out, nil
}

func modelPool(p poolChart) model.PoolChart {
	converted := model.PoolChart{ID: p.ID, Kind: p.Kind, Window: p.Window, Title: p.Title, Available: p.Available,
		Budget: p.Budget, BudgetLine: p.BudgetLine, NowX: p.NowX, Since: p.Since, AsOf: p.AsOf, Until: p.Until}
	for _, b := range p.Bands {
		converted.Bands = append(converted.Bands, model.PoolBand{AccountKey: b.Key, Email: b.Email, Plan: b.Plan,
			Weight: b.Weight, Available: b.Available, Points: b.Points})
	}
	for _, t := range p.Ticks {
		converted.Ticks = append(converted.Ticks, model.ChartTick{X: t.X, Label: t.Label})
	}
	for _, r := range p.Resets {
		converted.Resets = append(converted.Resets, model.PoolReset{X: r.X, At: r.At, AccountKey: r.Key, Email: r.Email,
			Window: r.Window, Ahead: r.Ahead, Frees: r.Frees})
	}
	for _, c := range p.Columns {
		converted.Columns = append(converted.Columns, model.PoolColumn{X: c.X, At: c.At, Values: slices.Clone(c.Values)})
	}
	return converted
}

func modelChart(c chart) model.Chart {
	converted := model.Chart{ID: c.ID, Title: c.Title, Class: c.Class, Percent: c.Percent,
		Lines: slices.Clone(c.Lines), EndX: c.EndX, EndY: c.EndY, Reserve: c.Reserve, KeepY: c.KeepY,
		KeepLabelY: c.KeepLabelY, RunsDown: c.RunsDown, RunsDownTo: c.RunsDownTo, KeepLine: c.KeepLine, KeptArea: c.KeptArea, Stop: c.Stop, StopY: c.StopY, StopLabelY: c.StopLabelY, Pace: c.Pace.Text,
		PaceWord: c.Pace.Word, ResetsAt: c.ResetsAt, Since: c.Since, AsOf: c.AsOf}
	for _, t := range c.Ticks {
		converted.Ticks = append(converted.Ticks, model.ChartTick{X: t.X, Label: t.Label})
	}
	if c.Schedule != nil {
		converted.Schedule = &model.ChartSegment{X1: c.Schedule.X1, Y1: c.Schedule.Y1, X2: c.Schedule.X2, Y2: c.Schedule.Y2}
	}
	if c.Below(80) {
		y := yOf(80)
		converted.WarnY = &y
	}
	if c.Below(95) {
		y := yOf(95)
		converted.CriticalY = &y
	}
	return converted
}

// modelUsage converts u, each gating window with what k keeps of it as of the poll at asOf.
func modelUsage(u *Usage, k keep, asOf time.Time) *model.Usage {
	if u == nil {
		return nil
	}
	converted := &model.Usage{Session: modelGauge(u.Session, k, asOf), Weekly: modelGauge(u.Weekly, k, asOf), FetchedAt: u.FetchedAt}
	if u.Scoped != nil {
		scoped := modelGauge(*u.Scoped, k, asOf)
		converted.Scoped = &scoped
	}
	// Codex's per-model limits never gate: nothing is kept of them.
	for _, g := range u.Extra {
		converted.Extra = append(converted.Extra, modelGauge(g, keep{}, asOf))
	}
	return converted
}

func modelGauge(g Gauge, k keep, asOf time.Time) model.Gauge {
	return model.Gauge{Label: g.Label, Percent: g.Percent, Severity: g.Severity, ResetsAt: g.ResetsAt, WindowSeconds: g.WindowSeconds,
		Keep: k.of(&g, asOf)}
}

// StateDir is vibemon's state directory: VIBEMON_STATE, else the platform's config directory.
func StateDir() string { return stateDir() }
