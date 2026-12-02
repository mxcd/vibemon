package main

import (
	"encoding/json"
	"errors"
	"fmt"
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
	KeyID      string    `json:"keyId"`
	EndpointID string    `json:"endpointId,omitempty"` // set at the first request; usage goes by it (6.3)
	Expires    int64     `json:"expires"`
	Account    string    `json:"account,omitempty"`
	FirstAt    time.Time `json:"firstAt"`
	LastAt     time.Time `json:"lastAt"`
	inflight   int
}

type runsFile struct {
	Runs  map[string]*run     `json:"runs"`
	Ended map[string][]string `json:"ended,omitempty"` // holo's endpointId -> workers it ended (6.2)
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
func (s *server) pick(worker, kind string, refused map[string]bool) (*Account, error) {
	view, err := s.ranking(kind)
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
		if refused[a.UUID] || now.Before(s.benchedHere[a.UUID]) || sort != nil && (a.APIKey != "") != *sort {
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

func (s *server) ranking(kind string) (rankView, error) {
	s.mu.Lock()
	view, ok := s.rankings[kind]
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
	view.runnable, view.skipped, _ = rank(v, p, &st, pickOptions{Dir: "/", Kind: kind, Ceiling: 100, Server: true})
	s.mu.Lock()
	s.rankings[kind] = view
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
		return fmt.Errorf("%s: %w", runsPath(), err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for w, r := range f.Runs {
		s.runs[w] = r
	}
	for e, workers := range f.Ended {
		s.ended[e] = map[string]bool{}
		for _, w := range workers {
			s.ended[e][w] = true
		}
	}
	return nil
}

// saveRuns writes runs.json when the table changed: copied under the lock, written outside it.
func (s *server) saveRuns() error {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return nil
	}
	f := runsFile{Runs: map[string]*run{}, Ended: map[string][]string{}}
	for w, r := range s.runs {
		c := *r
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
