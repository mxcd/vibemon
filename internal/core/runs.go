package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// The run table: which account answers each run (holo's worker), and which runs holo has ended. It
// lives in memory under server.mu, a leaf lock: nothing else is taken while it is held and no file
// or network call happens under it. One goroutine writes runs.json when it changed, at most once a
// second, and once more at shutdown.
//
// ponytail: a crash (not a SIGTERM) loses up to one second of new assignments; a lost one is picked
// again by the same rule. Upgrade path: an append-only journal, as history.jsonl is.

// runIdle is how long after its last request a run stops counting as live: an idle run that comes
// back keeps its account, but it no longer fills one.
const runIdle = 30 * time.Minute

type run struct {
	KeyID      string       `json:"keyId"`
	EndpointID string       `json:"endpointId,omitempty"` // set at the first request; usage goes by it (6.3)
	Expires    int64        `json:"expires"`
	Account    string       `json:"account,omitempty"`
	FirstAt    time.Time    `json:"firstAt"`
	LastAt     time.Time    `json:"lastAt"`
	Seq        int64        `json:"seq"`               // grows with every change of the totals
	Acked      int64        `json:"acked"`             // the seq holo acknowledged (6.3)
	Refused    bool         `json:"refused,omitempty"` // holo refused the worker: nothing is sent again
	UserID     string       `json:"userId,omitempty"`  // an API key's run: the key's user, whose accounts it runs on
	APIKeyID   string       `json:"apiKeyId,omitempty"`
	Usage      []usageTotal `json:"usage,omitempty"`
	inflight   int
}

// usageTotal is a run's total for one model and billing since its first request, per kind of plan
// 6.3 (input, output, cache-read, cache-write): what is reported to holo, never increments.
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
	Runs  map[string]*run       `json:"runs"`
	Ended map[string][]string   `json:"ended,omitempty"` // holo's endpointId -> workers it ended (6.2)
	Spend map[string]monthSpend `json:"spend,omitempty"` // by vault key of a key account
}

func runsPath() string { return filepath.Join(stateDir(), "runs.json") }

// live: not ended, not expired, and its last request less than runIdle ago.
func (s *server) liveLocked(worker string, r *run, now time.Time) bool {
	return !s.ended[r.EndpointID][worker] && now.Unix() < r.Expires && now.Sub(r.LastAt) < runIdle
}

// liveCounts is the live runs per account, without except.
func (s *server) liveCountsLocked(except string, now time.Time) map[string]int {
	n := map[string]int{}
	for w, r := range s.runs {
		if w != except && r.Account != "" && s.liveLocked(w, r, now) {
			n[r.Account]++
		}
	}
	return n
}

// endedLocked reports whether holo ended the worker on the token's endpoint.
func (s *server) endedLocked(tok runToken) bool {
	return s.ended[s.cfg.endpointOf[tok.KeyID]][tok.Worker]
}

// setEnded replaces an endpoint's list of ended workers (holo's grants answer).
func (s *server) setEnded(endpoint string, workers []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := map[string]bool{}
	for _, w := range workers {
		set[w] = true
	}
	s.ended[endpoint] = set
	s.dirty = true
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
// runs, else the one with the fewest. The run's account is recorded as the one picked.
func (s *server) pick(worker, kind, family string, refused map[string]bool) (*Account, error) {
	return s.pickFor(worker, kind, family, refused, nil)
}

// pickFor is pick among the accounts placeable allows; nil allows every one.
func (s *server) pickFor(worker, kind, family string, refused map[string]bool, placeable func(key string) bool) (*Account, error) {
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
	if cur := view.v[r.Account]; kind == kindCodex && cur != nil {
		isKey := cur.APIKey != ""
		sort = &isKey
	}
	var order []*Account
	for _, c := range view.runnable {
		a := c.Account
		if refused[a.UUID] || now.Before(s.benchedHere[a.UUID]) || sort != nil && (a.APIKey != "") != *sort ||
			s.overBudgetLocked(a, now) || placeable != nil && !placeable(a.UUID) {
			continue
		}
		if a.UUID == r.Account {
			return a, nil
		}
		order = append(order, a)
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
	until, _ := earliestReturn(view.skipped)
	for _, c := range view.runnable {
		if s.overBudgetLocked(c.Account, now) {
			y, m, _ := now.UTC().Date()
			if next := time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC); until.IsZero() || next.Before(until) {
				until = next
			}
		}
	}
	for k, t := range s.benchedHere {
		if refused[k] || !now.Before(t) {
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
	p, st := loadPrefs(), readFleet()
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
	raw, err := os.ReadFile(runsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var f runsFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return s.resetRuns(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for w, r := range f.Runs {
		s.runs[w] = r
	}
	for k, sp := range f.Spend {
		s.spend[k] = sp
	}
	for e, workers := range f.Ended {
		s.ended[e] = map[string]bool{}
		for _, w := range workers {
			s.ended[e][w] = true
		}
	}
	return nil
}

// resetRuns sets a runs.json that does not parse aside and starts with an empty table, so a crash
// that left it torn does not keep serve from starting (and kubectl exec from reaching it). What is
// lost: assignments (picked again by the same rule), unreported totals (holo has every total up to the
// last acknowledged report), the ended lists (read again from holo before the first request) and this
// month's spend of every key account, whose budget then counts from 0.
func (s *server) resetRuns(cause error) error {
	aside := fmt.Sprintf("%s.corrupt-%d", runsPath(), s.now().Unix())
	if err := os.Rename(runsPath(), aside); err != nil {
		return fmt.Errorf("%s does not parse (%v) and cannot be set aside: %w", runsPath(), cause, err)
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

// saveRuns writes runs.json when the table changed: copied under the lock, written outside it.
func (s *server) saveRuns() error {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	f := runsFile{Runs: map[string]*run{}, Ended: map[string][]string{}, Spend: maps.Clone(s.spend)}
	for w, r := range s.runs {
		c := *r
		c.Usage = nil
		for _, u := range r.Usage {
			c.Usage = append(c.Usage, u.clone())
		}
		f.Runs[w] = &c
	}
	for e, set := range s.ended {
		for w := range set {
			f.Ended[e] = append(f.Ended[e], w)
		}
		slices.Sort(f.Ended[e])
	}
	s.dirty = false
	s.mu.Unlock()
	raw, err := json.Marshal(f)
	if err == nil {
		err = os.MkdirAll(stateDir(), 0o700)
	}
	if err == nil {
		err = writeFileAtomic(runsPath(), raw, 0o600)
	}
	if err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
	}
	return err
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
// prices and marked unpriced, so a budget closes early rather than never.
func (s *server) recordUsage(worker, kind string, a *Account, u usage, ok bool) {
	if !ok {
		s.metrics.inc("vibemon_usage_unreadable_total", "harness", kind)
		return
	}
	p, row, unpriced := s.cfg.prices.priceOf(kind, u.Model)
	tokens, cost := u.tokens(), costMicroUSD(p, u)
	billing := "list"
	if a.APIKey != "" {
		billing = "billed"
	}
	var total int64
	for _, c := range cost {
		total += c
	}
	label := row
	if label == "" {
		label = "other" // a model the table does not name is no label value of its own
	}
	now := s.now()
	s.mu.Lock()
	if r := s.runs[worker]; r != nil {
		i := slices.IndexFunc(r.Usage, func(t usageTotal) bool { return t.Model == u.Model && t.Billing == billing })
		if i < 0 {
			r.Usage = append(r.Usage, usageTotal{Model: u.Model, Billing: billing, Tokens: map[string]int64{}, CostMicroUSD: map[string]int64{}})
			i = len(r.Usage) - 1
		}
		t := &r.Usage[i]
		for k, n := range tokens {
			t.Tokens[k] += n
			t.CostMicroUSD[k] += cost[k]
		}
		t.Unpriced = t.Unpriced || unpriced
		r.Seq++
	}
	if a.APIKey != "" {
		sp := s.spend[a.UUID]
		if sp.Month != month(now) {
			sp = monthSpend{Month: month(now)}
		}
		sp.MicroUSD += total
		s.spend[a.UUID] = sp
	}
	firstUnpriced := unpriced && !s.unpricedSeen[kind+"/"+u.Model]
	if firstUnpriced {
		s.unpricedSeen[kind+"/"+u.Model] = true
	}
	s.dirty = true
	s.mu.Unlock()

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
