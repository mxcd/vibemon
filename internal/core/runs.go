package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/state"
)

// The run table: which account answers each run (a lease token, or a session of an API key), and
// what each run used. It lives in memory under server.mu, a leaf lock: nothing else is taken while it is held and no file
// or network call happens under it. One goroutine writes runs.json when it changed, at most once a
// second, and once more at shutdown.
//
// ponytail: a crash (not a SIGTERM) loses up to one second of new assignments; a lost one is picked
// again by the same rule. Upgrade path: an append-only journal, as history.jsonl is.

// runIdle is how long after its last request a run stops counting as live: an idle run that comes
// back keeps its account, but it no longer fills one.
const runIdle = 30 * time.Minute

type run struct {
	Expires   int64        `json:"expires"` // a key's run: its last request plus keyRunIdle; a lease's: its lease as last admitted
	Account   string       `json:"account,omitempty"`
	FirstAt   time.Time    `json:"firstAt"`
	LastAt    time.Time    `json:"lastAt"`
	UserID    string       `json:"userId,omitempty"` // the key's or the token's user, whose accounts it runs on
	APIKeyID  string       `json:"apiKeyId,omitempty"`
	Lease     bool         `json:"lease,omitempty"` // a lease token's run: its id is the token's
	Pool      string       `json:"pool,omitempty"`  // the name of the pool it runs in
	Usage     []usageTotal `json:"usage,omitempty"`
	Unmetered int64        `json:"unmetered,omitempty"` // answers whose usage is not complete (recordUsage)
	// A lease run's usage not yet taken into a batch for the database (TakeLeaseBatch): increments,
	// kept in runs.json until they are.
	Pending          []usageTotal `json:"pending,omitempty"`
	PendingUnmetered int64        `json:"pendingUnmetered,omitempty"`
	// inflight is the requests under way; earlier counts those of them an earlier active process sent
	// (takeEarlier), which hold no bound here.
	inflight, earlier int
}

// usageTotal is a run's total for one model and billing, per kind (input, output, cache-read,
// cache-write).
type usageTotal struct {
	Model        string           `json:"model"`
	Billing      string           `json:"billing"` // list: a subscription answered; billed: an API key
	Unpriced     bool             `json:"unpriced,omitempty"`
	Tokens       map[string]int64 `json:"tokens"`
	CostMicroUSD map[string]int64 `json:"costMicroUsd"`
}

func (u usageTotal) clone() usageTotal {
	u.Tokens, u.CostMicroUSD = maps.Clone(u.Tokens), maps.Clone(u.CostMicroUSD)
	return u
}

// monthSpend is what a key account spent in one UTC month, by the meter's prices.
type monthSpend struct {
	Month    string `json:"month"` // 2006-01
	MicroUSD int64  `json:"microUsd"`
}

type runsFile struct {
	Runs  map[string]*run       `json:"runs,omitempty"`
	Spend map[string]monthSpend `json:"spend,omitempty"` // by vault key of a key account
	// Batches of lease usage taken for the database and not yet acknowledged (TakeLeaseBatch).
	Batches []model.LeaseBatch `json:"batches,omitempty"`
}

func runsPath() string { return filepath.Join(stateDir(), "runs.json") }

// live: not expired, and its last request less than runIdle ago.
func (s *server) liveLocked(r *run, now time.Time) bool {
	return now.Unix() < r.Expires && now.Sub(r.LastAt) < runIdle
}

// liveCounts is the live runs per account, without except.
func (s *server) liveCountsLocked(except string, now time.Time) map[string]int {
	n := map[string]int{}
	for w, r := range s.runs {
		if w != except && r.Account != "" && s.liveLocked(r, now) {
			n[r.Account]++
		}
	}
	return n
}

// noAccountError: no account can answer; until is when the first one passed over comes back.
type noAccountError struct{ until time.Time }

func (e *noAccountError) Error() string {
	if e.until.IsZero() {
		return "no account can answer"
	}
	return "no account can answer; the first one comes back " + e.until.UTC().Format("2006-01-02 15:04 UTC")
}

// pick returns the account that answers worker now, never one in refused (plan 8.2): the run's own
// account while the ranking still offers it, else the first in the order below its bound of live
// runs, else the one with the fewest. An account whose window is held for its start (spread.go)
// answers only when no other is left, however many runs the others carry. The run's account is
// recorded as the one picked.
func (s *server) pick(worker, kind, family string, refused map[string]bool) (*Account, error) {
	return s.pickFor(worker, kind, family, refused, nil)
}

// pickFor is pick among the accounts placeable allows; nil allows every one.
func (s *server) pickFor(worker, kind, family string, refused map[string]bool, placeable func(a *Account) bool) (*Account, error) {
	view, err := s.ranking(kind, family)
	if err != nil {
		return nil, err
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runs[worker]
	if r == nil {
		return nil, errors.New("no run " + worker)
	}
	var sort *bool // a codex run on an account stays on its sort: login or key (8.2)
	// The sort comes only from a codex account that may still be used: a pool that has the other sort
	// alone left would otherwise answer nothing for good, as would a run whose last request was Claude's
	// (both harnesses without a session id share the key's "default" run).
	if cur := view.v[r.Account]; kind == kindCodex && cur != nil && cur.kind() == kindCodex && (placeable == nil || placeable(cur)) {
		isKey := cur.APIKey != ""
		sort = &isKey
	}
	var order, held []*Account
	for _, c := range view.runnable {
		a := c.Account
		if refused[a.UUID] || now.Before(s.benchedHere[a.UUID]) || sort != nil && (a.APIKey != "") != *sort ||
			s.overBudgetLocked(a, now) || placeable != nil && !placeable(a) {
			continue
		}
		if a.UUID == r.Account {
			return a, nil
		}
		if c.Held {
			held = append(held, a)
		} else {
			order = append(order, a)
		}
	}
	if len(order) == 0 {
		order = held
	}
	live := s.liveCountsLocked(worker, now)
	choose := func(a *Account) (*Account, error) {
		if r.Account != "" && view.v[r.Account] == nil {
			s.metrics.inc("vibemon_account_moves_total", "harness", kind, "reason", "removed")
		}
		r.Account, s.dirty = a.UUID, true
		return a, nil
	}
	for _, a := range order {
		if a.APIKey != "" || s.cfg.RunsPerAccount == 0 || live[a.UUID] < s.cfg.RunsPerAccount {
			return choose(a)
		}
	}
	if len(order) > 0 {
		best := order[0]
		for _, a := range order[1:] {
			if live[a.UUID] < live[best.UUID] {
				best = a
			}
		}
		return choose(best)
	}
	// The time a refusal names is of an account this request may use.
	mayUse := func(a *Account) bool { return placeable == nil || a != nil && placeable(a) }
	until, _ := earliestReturn(slices.DeleteFunc(slices.Clone(view.skipped), func(c candidate) bool { return !mayUse(c.Account) }))
	for _, c := range view.runnable {
		if mayUse(c.Account) && s.overBudgetLocked(c.Account, now) {
			y, m, _ := now.UTC().Date()
			if next := time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC); until.IsZero() || next.Before(until) {
				until = next
			}
		}
	}
	for k, t := range s.benchedHere {
		if refused[k] || !now.Before(t) || !mayUse(view.v[k]) {
			continue
		}
		if until.IsZero() || t.Before(until) {
			until = t
		}
	}
	return nil, &noAccountError{until: until}
}

// rankView is one kind's ranking with the vault it was made from, cached for proxyTokenTTL and
// dropped by every bench and refresh.
type rankView struct {
	at                time.Time
	v                 Vault
	runnable, skipped []candidate
}

// ranking is the server's ranking for kind, judged for the model family a request asks for (as the
// desktop proxy judges since 88a15ae): an account full on one model's window still serves the others.
// "" judges every per-model window.
func (s *server) ranking(kind, family string) (rankView, error) {
	key := kind + "/" + family
	s.mu.Lock()
	view, ok := s.rankings[key]
	s.mu.Unlock()
	if ok && s.now().Sub(view.at) < proxyTokenTTL {
		return view, nil
	}
	v, err := loadVault()
	if err != nil {
		return rankView{}, err
	}
	p, err := storedPrefs()
	if err != nil {
		return rankView{}, err
	}
	st, err := loadFleet()
	if err != nil {
		return rankView{}, err
	}
	if kind == kindClaude && !slices.ContainsFunc(p.Order, func(k string) bool { return v[k] != nil && v[k].kind() == kindClaude }) {
		p.Order = []string{autoSlot} // V13: an order that names no Claude account reads as auto
	}
	view = rankView{at: s.now(), v: v}
	o := serverPick(kind)
	o.Model = family
	view.runnable, view.skipped, _ = rank(v, p, &st, o)
	s.mu.Lock()
	s.rankings[key] = view
	s.mu.Unlock()
	return view, nil
}

// dropRankings makes the next pick rank afresh: an account was benched or its login changed.
func (s *server) dropRankings() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.rankings)
}

func (s *server) loadRuns() error {
	f, taken, earlier, err := s.storedRuns()
	var torn *tornState
	if errors.As(err, &torn) && inFiles() {
		return s.resetRuns(torn.cause)
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	for w, r := range f.Runs {
		s.runs[w] = r
	}
	for k, sp := range f.Spend {
		s.spend[k] = sp
	}
	s.leaseBatches = slices.DeleteFunc(f.Batches, func(b model.LeaseBatch) bool { return b.ID == "" }) // null, written by hand
	s.mu.Unlock()
	s.saveMu.Lock()
	maps.Copy(s.savedRuns, taken)
	s.saveMu.Unlock()
	s.takeEarlier(earlier)
	return nil
}

// storedRuns is the run table as the store holds it, its bytes by id, and the requests of earlier active processes;
// a tornState error when it does not parse.
func (s *server) storedRuns() (runsFile, map[string][]byte, []state.Request, error) {
	f := runsFile{Runs: map[string]*run{}}
	runs, meter, earlier, err := s.runStore.Runs()
	if err != nil {
		return f, nil, nil, err
	}
	for id, body := range runs {
		var r *run
		if err := json.Unmarshal(body, &r); err != nil {
			return f, nil, nil, &tornState{err}
		}
		// null, written by hand, is no run. It stays among what the store holds, so the next save removes it.
		if r != nil {
			f.Runs[id] = r
		}
	}
	if meter != nil {
		if err := json.Unmarshal(meter, &f); err != nil {
			return f, nil, nil, &tornState{err}
		}
	}
	return f, runs, earlier, nil
}

// dispatch writes the request down before it goes to a, with its run; an unsentError says that it
// must not go out.
func (s *server) dispatch(tok runToken, a *Account) error {
	// A save that failed may have been taken all the same: savedRuns is then older than the store,
	// whose rows are struck already, and its totals would be written back. So it is done again first.
	s.saveMu.RLock()
	for s.saveFailed {
		s.saveMu.RUnlock()
		if err := s.saveRuns(); err != nil {
			return &unsentError{err}
		}
		s.saveMu.RLock()
	}
	defer s.saveMu.RUnlock()
	s.mu.Lock()
	var held run
	if r := s.runs[tok.Worker]; r != nil {
		held = *r
	}
	s.mu.Unlock()
	held.Account = a.UUID
	// What is counted goes into the store with the save that strikes its requests, in one step: here the
	// run keeps the totals the store took last. Otherwise a process that loses its turn before that save
	// leaves them in the run and in the requests' rows, and the next one counts them twice.
	var taken run
	var err error
	if body := s.savedRuns[tok.Worker]; body != nil {
		err = json.Unmarshal(body, &taken)
	}
	held.Usage, held.Unmetered, held.Pending, held.PendingUnmetered = taken.Usage, taken.Unmetered, taken.Pending, taken.PendingUnmetered
	var body []byte
	if err == nil {
		body, err = json.Marshal(held)
	}
	if err == nil {
		err = s.runStore.Dispatch(state.Request{ID: tok.ID, RunID: tok.Worker, UserID: held.UserID, AccountKey: a.UUID}, body)
	}
	if err != nil {
		s.struckUnsent(tok)
		return &unsentError{err}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent[tok.ID] = true
	s.dispatched[tok.Worker], s.dirty = true, true
	return nil
}

// struckUnsent ends a request whose dispatch failed: the store may have taken it all the same, so
// its row is struck with the next save, as of a request that used nothing. One that was written down
// before, for another account, ends with its request. The run counts as dispatched either way.
func (s *server) struckUnsent(tok runToken) {
	s.mu.Lock()
	var late map[string]requestResult
	s.dispatched[tok.Worker], s.dirty = true, true
	if !s.sent[tok.ID] {
		s.sent[tok.ID] = true
		late = s.endLocked(tok.ID, requestResult{})
	}
	s.mu.Unlock()
	s.finish(late)
}

// unsentError: the store did not take the request, or the process has stood down: it does not go out.
type unsentError struct{ err error }

func (e *unsentError) Error() string { return "not sent: " + e.err.Error() }
func (e *unsentError) Unwrap() error { return e.err }

// resetRuns sets a runs.json that does not parse aside and starts with an empty table, so a crash
// that left it torn does not keep serve from starting (and kubectl exec from reaching it). What is
// lost: assignments (picked again by the same rule), the lease usage not yet written to the database
// (at most 30 seconds of it, and a batch whose write was not acknowledged) and this month's spend of every key account, whose budget then counts
// from 0.
func (s *server) resetRuns(cause error) error {
	aside := fmt.Sprintf("%s.corrupt-%d", runsPath(), s.now().Unix())
	if err := os.Rename(runsPath(), aside); err != nil {
		return fmt.Errorf("%s does not parse (%v) and cannot be set aside: %w", runsPath(), cause, err)
	}
	// The store reads again and finds nothing, so it forgets what it read: the next save would write
	// that back, and every start would lose the runs and the month's spend again.
	if _, _, _, err := s.runStore.Runs(); err != nil {
		return err
	}
	var keys []string
	if v, err := loadVault(); err == nil {
		for _, a := range v {
			if a.APIKey != "" {
				keys = append(keys, a.Email)
			}
		}
	}
	slices.Sort(keys)
	s.metrics.inc("vibemon_state_reset_total", "file", "runs.json")
	log.Printf("vibemon serve: %s does not parse (%v): moved to %s, starting with an empty run table; this month's spend restarts at 0 for the key accounts %v",
		runsPath(), cause, aside, keys)
	return nil
}

// saveRuns writes runs.json when the table changed: copied under the lock, written outside it. One
// save at a time (saveMu), so the file is always the newest copy: TakeLeaseBatch relies on its own
// save not being overwritten by an older one.
func (s *server) saveRuns() error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	f := runsFile{Runs: map[string]*run{}, Spend: maps.Clone(s.spend), Batches: slices.Clone(s.leaseBatches)}
	ended := slices.Clone(s.ended)
	for w, r := range s.runs {
		c := *r
		c.Usage, c.Pending = cloneTotals(r.Usage), cloneTotals(r.Pending)
		f.Runs[w] = &c
	}
	s.dirty = false
	s.mu.Unlock()
	err := s.storeRuns(f, ended)
	_, files := s.runStore.(*fileStore) // a file is written whole or not at all, and dispatch writes none
	s.saveFailed = err != nil && !files
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.dirty = true
		return err
	}
	clear(s.dispatched) // no dispatch came in meanwhile: saveMu is held
	s.struckLocked(ended)
	return nil
}

// storeRuns hands the store the runs that differ from what it took last and those that are gone,
// with the meter's document. What a dispatch wrote is not what the store took last: it is written
// again, or struck when the run is gone meanwhile. saveMu is held.
func (s *server) storeRuns(f runsFile, ended []string) error {
	current, changed := make(map[string][]byte, len(f.Runs)), map[string][]byte{}
	for id, r := range f.Runs {
		body, err := json.Marshal(r)
		if err != nil {
			return err
		}
		current[id] = body
		if s.dispatched[id] || !bytes.Equal(body, s.savedRuns[id]) {
			changed[id] = body
		}
	}
	var gone []string
	for id := range s.savedRuns {
		if _, ok := current[id]; !ok {
			gone = append(gone, id)
		}
	}
	for id := range s.dispatched {
		_, saved := s.savedRuns[id]
		if _, ok := current[id]; !ok && !saved {
			gone = append(gone, id)
		}
	}
	meter, err := json.Marshal(runsFile{Spend: f.Spend, Batches: f.Batches})
	if err != nil {
		return err
	}
	if err := s.runStore.SaveRuns(changed, gone, meter, ended); err != nil {
		return err
	}
	s.savedRuns = current
	return nil
}

func month(t time.Time) string { return t.UTC().Format("2006-01") }

// overBudgetLocked: a key account whose spend this UTC month reached its ceiling (V8), until the
// first of the next month. Requests in flight can overshoot it by what they cost.
func (s *server) overBudgetLocked(a *Account, now time.Time) bool {
	if a.APIKey == "" || a.BudgetUSD <= 0 {
		return false
	}
	sp := s.spend[a.UUID]
	return sp.Month == month(now) && float64(sp.MicroUSD) >= a.BudgetUSD*1e6
}

// recordUsage adds one metered answer of worker's run, answered by a, to the run's totals, a key
// account's spend and the counters. A model without a price is counted at its vendor's highest
// prices and marked unpriced, so a budget closes early rather than never. An answer whose usage
// could not be read (ok false), or was read without its terminal event (u.partial: its first counts
// are kept), counts in the run's unmetered. The request id is struck by the save that holds what is
// counted here (endLocked).
func (s *server) recordUsage(worker, id, kind string, a *Account, u usage, ok bool) {
	result := requestResult{Unmetered: !ok || u.partial}
	var tokens, cost map[string]int64
	var unpriced bool
	billing, label := "list", ""
	if a.APIKey != "" {
		billing = "billed"
	}
	if ok {
		p, row, without := s.cfg.prices.priceOf(kind, u.Model)
		tokens, cost, unpriced, label = u.tokens(), costMicroUSD(p, u), without, row
		if label == "" {
			label = "other" // a model the table does not name is no label value of its own
		}
		result.Lines = []usageTotal{{Model: u.Model, Billing: billing, Tokens: tokens, CostMicroUSD: cost, Unpriced: unpriced}}
		if a.APIKey != "" {
			result.Account, result.Month = a.UUID, month(s.now())
		}
	}
	s.mu.Lock()
	s.countLocked(worker, result)
	late := s.endLocked(id, result)
	firstUnpriced := unpriced && !s.unpricedSeen[kind+"/"+u.Model]
	if firstUnpriced {
		s.unpricedSeen[kind+"/"+u.Model] = true
	}
	s.mu.Unlock()
	s.finish(late)
	if !ok {
		s.metrics.inc("vibemon_usage_unreadable_total", "harness", kind)
		return
	}

	var total int64
	for _, c := range cost {
		total += c
	}
	for k, n := range tokens {
		s.metrics.add("vibemon_usage_tokens_total", float64(n), "harness", kind, "account", a.Email, "model", label, "kind", k)
	}
	s.metrics.add("vibemon_usage_cost_usd_total", float64(total)/1e6, "harness", kind, "account", a.Email, "model", label, "billing", billing)
	if unpriced {
		var n int64
		for _, t := range tokens {
			n += t
		}
		s.metrics.add("vibemon_usage_unpriced_tokens_total", float64(n), "harness", kind)
	}
	if firstUnpriced {
		log.Printf("vibemon serve: %s has no price in the table (asOf %s): counted at the highest %s prices, unpriced", u.Model, s.cfg.prices.AsOf, kind)
	}
}

// addUsage adds one answer's tokens and cost to the totals' line of its model and billing.
func addUsage(totals []usageTotal, model, billing string, tokens, cost map[string]int64, unpriced bool) []usageTotal {
	i := slices.IndexFunc(totals, func(t usageTotal) bool { return t.Model == model && t.Billing == billing })
	if i < 0 {
		totals = append(totals, usageTotal{Model: model, Billing: billing, Tokens: map[string]int64{}, CostMicroUSD: map[string]int64{}})
		i = len(totals) - 1
	}
	t := &totals[i]
	for k, n := range tokens {
		t.Tokens[k] += n
		t.CostMicroUSD[k] += cost[k]
	}
	t.Unpriced = t.Unpriced || unpriced
	return totals
}

func cloneTotals(totals []usageTotal) []usageTotal {
	var c []usageTotal
	for _, u := range totals {
		c = append(c, u.clone())
	}
	return c
}

// leaseRunKeep is how long a lease run stays in the table after its lease as last admitted ran out:
// a token revived within it keeps its account (thinking is bound to the account's organization).
const leaseRunKeep = 24 * time.Hour

// retain deletes the run records that are over, so runs.json does not grow for ever: a run with
// nothing in flight whose expiry passed, a lease run only once its usage was taken for the database
// and leaseRunKeep after its lease. A lease run that comes back afterwards starts afresh: its usage is
// the database's, which adds what it sends from then on.
func (s *server) retain() {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for w, r := range s.runs {
		expiry := time.Unix(r.Expires, 0)
		if r.Lease {
			expiry = expiry.Add(leaseRunKeep)
		}
		if r.inflight > 0 || now.Before(expiry) || len(r.Pending) > 0 || r.PendingUnmetered > 0 {
			continue
		}
		delete(s.runs, w)
		s.dirty = true
	}
}
