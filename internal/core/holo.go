package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// The two calls to holo (plan 6.2, 6.3; holo's phase 2 C7.6, C8): every 10 s the ended workers of
// each endpoint (vibemonGrants), every 60 s the usage totals that moved (reportVibemonUsage), and
// with the usage pass the retention of run records. holo calls nothing; both go with the endpoint's
// own API key.

// vars, not constants: a test runs the loops at a millisecond.
var (
	grantsEvery = 10 * time.Second
	usageEvery  = 60 * time.Second
)

const (
	usageBatchMax = 500              // entries per call (holo's ReportVibemonUsageRequest)
	ackedKeep     = 10 * time.Minute // an acknowledged ended run's record after its last request
	holoTimeout   = 20 * time.Second
)

var holoClient = &http.Client{Timeout: holoTimeout}

// usageEntry is holo's VibemonUsageEntry: a worker's total for one model, kind and billing, never an
// increment, so a report sent twice changes nothing.
type usageEntry struct {
	WorkerID     string `json:"workerId"`
	Model        string `json:"model"`
	Kind         string `json:"kind"`
	Billing      string `json:"billing"`
	Tokens       int64  `json:"tokens"`
	CostMicroUSD int64  `json:"costMicroUsd"`
	// Unpriced: the price table has no price for the model, so the cost is an upper bound (holo's
	// ask H3, accepted from its release 2b, the release that brings the usage route).
	Unpriced bool `json:"unpriced,omitempty"`
}

// holoLoops runs both calls until ctx ends, each on its own goroutine: a usage pass (several calls
// of up to 20 s) must not hold back the grants read, whose 10 s is the replay window of 6.2.
func (s *server) holoLoops(ctx context.Context) {
	if len(s.cfg.holos) == 0 {
		return
	}
	// The intervals are read once, here: a goroutine never reads the vars a test sets.
	grantsIn, usageIn := grantsEvery, usageEvery
	every := func(d time.Duration, pass func()) {
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pass()
			}
		}
	}
	var grants sync.WaitGroup
	grants.Go(func() { // the first read ran before the listener admitted (firstGrants)
		every(grantsIn, func() { s.readGrants(ctx) })
	})
	every(usageIn, func() {
		s.reportUsage(ctx)
		s.retain()
	})
	grants.Wait() // returns only when both loops have ended
}

// firstGrants reads every endpoint's ended workers once before the public listener admits, so a
// token of a run holo ended is refused from the first request even when runs.json was lost. Bounded
// by within: a holo that does not answer is logged and admission starts with the list runs.json kept.
func (s *server) firstGrants(within time.Duration) {
	if len(s.cfg.holos) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	s.readGrants(ctx)
	s.mu.Lock()
	var missing []string
	for _, h := range s.cfg.holos {
		if !s.grantsOK[h.EndpointID] {
			missing = append(missing, h.EndpointID)
		}
	}
	s.mu.Unlock()
	if len(missing) > 0 {
		log.Printf("vibemon serve: no grants read for endpoint(s) %v before start; admitting with the last stored list", missing)
	}
}

// holoCall sends one request with the endpoint's key and reads the answer (at most 1 MiB).
func holoCall(ctx context.Context, h *holoConfig, method, url string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := holoClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, err
}

// outcomeOf sorts an answer into the counter's outcomes (6.2): a 401, 403 or 404 is a configuration
// error (refused), a timeout, a refused connection or any other status is holo unreachable (failed).
func outcomeOf(status int, err error) string {
	switch {
	case err != nil:
		return "failed"
	case status >= 200 && status < 300:
		return "ok"
	case status == 400 || status == 401 || status == 403 || status == 404:
		return "refused"
	}
	return "failed"
}

// tell counts a call and logs its outcome once per change of it, per call and endpoint.
func (s *server) tell(call string, h *holoConfig, outcome, line string) {
	s.metrics.inc("vibemon_holo_calls_total", "call", call, "outcome", outcome)
	key := call + "/" + h.EndpointID
	s.mu.Lock()
	changed := s.holoOutcome[key] != line
	s.holoOutcome[key] = line
	s.mu.Unlock()
	if changed && line != "" {
		log.Printf("vibemon serve: holo %s for endpoint %s: %s", call, h.EndpointID, line)
	}
}

// readGrants reads every endpoint's ended workers once. An answer replaces the list; a failed read
// keeps the last one, and tokens are then admitted by MAC and expiry alone.
func (s *server) readGrants(ctx context.Context) {
	for _, h := range s.cfg.holos {
		status, raw, err := holoCall(ctx, h, http.MethodGet, h.grantsURL(), nil)
		var answer []string
		if err == nil && status == http.StatusOK {
			err = readWorkers(raw, &answer)
		}
		outcome := outcomeOf(status, err)
		s.mu.Lock()
		s.grantsOK[h.EndpointID] = outcome == "ok"
		if outcome == "ok" {
			s.grantsAt[h.EndpointID] = s.now()
		}
		s.mu.Unlock()
		switch {
		case outcome == "ok":
			workers := answer[:0]
			for _, w := range answer {
				if w = strings.ToLower(w); uuidRE.MatchString(w) {
					workers = append(workers, w)
				}
			}
			s.setEnded(h.EndpointID, workers)
			s.tell("grants", h, outcome, "")
		case outcome == "refused":
			s.tell("grants", h, outcome, fmt.Sprintf("%d: check holo.endpointId and holo.keyFile; the last list of ended runs is kept", status))
		case err != nil:
			s.tell("grants", h, outcome, fmt.Sprintf("holo unreachable (%v); the last list of ended runs is kept", err))
		default:
			s.tell("grants", h, outcome, fmt.Sprintf("holo unreachable (%d); the last list of ended runs is kept", status))
		}
	}
}

// readWorkers reads a grants answer. One without a "workers" key (a maintenance page or an auth
// proxy answering 200) is unreadable, so it cannot empty the list and re-admit every ended run;
// "workers": null is an empty list.
func readWorkers(raw []byte, workers *[]string) error {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("answer unreadable: %w", err)
	}
	list, ok := doc["workers"]
	if !ok {
		return errors.New("answer unreadable: no workers")
	}
	if err := json.Unmarshal(list, workers); err != nil {
		return fmt.Errorf("answer unreadable: %w", err)
	}
	return nil
}

// pending is one run's entries as a pass sent them, and the seq they stand for.
type pending struct {
	worker  string
	seq     int64
	entries []usageEntry
}

// moved returns the runs of an endpoint whose totals holo has not acknowledged, in worker order.
func (s *server) movedLocked(endpoint string) []pending {
	var out []pending
	for w, r := range s.runs {
		if r.EndpointID != endpoint || r.Refused || r.Seq <= r.Acked {
			continue
		}
		p := pending{worker: w, seq: r.Seq}
		for _, u := range r.Usage {
			for _, k := range []string{"input", "output", "cache-read", "cache-write"} {
				if u.Tokens[k] == 0 && u.CostMicroUSD[k] == 0 {
					continue
				}
				p.entries = append(p.entries, usageEntry{WorkerID: w, Model: u.Model, Kind: k, Billing: u.Billing,
					Tokens: u.Tokens[k], CostMicroUSD: u.CostMicroUSD[k], Unpriced: u.Unpriced})
			}
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b pending) int { return strings.Compare(a.worker, b.worker) })
	return out
}

// batches packs runs into calls of at most usageBatchMax entries; a run above it alone spans calls.
// An isolated run goes in calls of its own.
func batches(runs []pending, isolate map[string]bool) [][]pending {
	var out [][]pending
	var cur []pending
	n := 0
	// split sends every full usageBatchMax of a run in a call of its own and returns the rest.
	split := func(p pending) pending {
		for len(p.entries) > usageBatchMax {
			out = append(out, []pending{{worker: p.worker, seq: p.seq, entries: p.entries[:usageBatchMax]}})
			p.entries = p.entries[usageBatchMax:]
		}
		return p
	}
	flush := func() {
		if len(cur) > 0 {
			out = append(out, cur)
		}
		cur, n = nil, 0
	}
	for _, p := range runs {
		if isolate[p.worker] {
			continue
		}
		if n+len(p.entries) > usageBatchMax {
			flush()
		}
		p = split(p)
		cur, n = append(cur, p), n+len(p.entries)
	}
	flush()
	for _, p := range runs {
		if isolate[p.worker] {
			out = append(out, []pending{split(p)})
		}
	}
	return out
}

// reportUsage sends every endpoint's moved totals once (6.3). A run is acknowledged when every call
// that held its entries answered 200 without refusing it; anything else sends the same totals again
// next pass, except the cases the plan names: a refusal and a run whose own call answers 400 are not
// sent again, and a 404 while the endpoint's grants read answered 200 is holo before its release 2b.
func (s *server) reportUsage(ctx context.Context) {
	for _, h := range s.cfg.holos {
		s.mu.Lock()
		runs := s.movedLocked(h.EndpointID)
		isolate := map[string]bool{}
		for _, p := range runs {
			if s.isolate[p.worker] {
				isolate[p.worker] = true
			}
		}
		s.mu.Unlock()

		refused, again := map[string]string{}, map[string]bool{}
		for _, call := range batches(runs, isolate) {
			var entries []usageEntry
			for _, p := range call {
				entries = append(entries, p.entries...)
			}
			if len(entries) > 0 { // holo takes no empty call; a run without a count is acknowledged
				s.sendUsage(ctx, h, call, entries, isolate, refused, again)
			}
		}

		s.mu.Lock()
		for _, p := range runs {
			r := s.runs[p.worker]
			switch {
			case r == nil:
			case refused[p.worker] != "":
				r.Refused, s.dirty = true, true
				delete(s.isolate, p.worker)
			case again[p.worker]: // sent again next pass, alone when its batch answered 400
			default:
				r.Acked, s.dirty = max(r.Acked, p.seq), true
				delete(s.isolate, p.worker)
			}
		}
		s.mu.Unlock()
		for w, reason := range refused {
			log.Printf("vibemon serve: holo refused the usage of worker %s (%s): not sent again", w, reason)
		}
	}
}

// sendUsage sends one call and records what its answer means for each run in it.
func (s *server) sendUsage(ctx context.Context, h *holoConfig, call []pending, entries []usageEntry,
	isolate map[string]bool, refused map[string]string, again map[string]bool) {
	body, _ := json.Marshal(map[string]any{"entries": entries})
	status, raw, err := holoCall(ctx, h, http.MethodPost, h.URL+"/api/v1/vibemon/usage", body)
	outcome := outcomeOf(status, err)
	retry := func() {
		for _, p := range call {
			again[p.worker] = true
		}
	}
	switch {
	case outcome == "ok":
		var answer struct {
			Refused []struct {
				WorkerID string `json:"workerId"`
				Reason   string `json:"reason"`
			} `json:"refused"`
		}
		if json.Unmarshal(raw, &answer) != nil {
			retry()
			s.tell("usage", h, "failed", fmt.Sprintf("answer %d unreadable; sent again", status))
			return
		}
		for _, r := range answer.Refused {
			if r.Reason == "" {
				r.Reason = "no reason given"
			}
			refused[strings.ToLower(r.WorkerID)] = r.Reason
		}
		s.tell("usage", h, outcome, "")
	case status == http.StatusNotFound:
		s.mu.Lock()
		before2b := s.grantsOK[h.EndpointID]
		s.mu.Unlock()
		if before2b { // holo is there, its usage route is not: nothing piles up
			s.tell("usage", h, outcome, "holo has no usage route: before its release 2b")
			return
		}
		retry() // the ingress during a rollout of holo
		s.tell("usage", h, outcome, "404 while holo's grants read fails too; sent again")
	case status == http.StatusBadRequest:
		var e struct {
			Code   string            `json:"code"`
			Fields map[string]string `json:"fields"`
		}
		_ = json.Unmarshal(raw, &e)
		fields := slices.Sorted(func(yield func(string) bool) {
			for k := range e.Fields {
				if !yield(k) {
					return
				}
			}
		})
		if len(call) == 1 && isolate[call[0].worker] {
			refused[call[0].worker] = fmt.Sprintf("400 %s %s", e.Code, strings.Join(fields, ","))
			s.tell("usage", h, outcome, "")
			return
		}
		retry()
		s.mu.Lock()
		for _, p := range call {
			s.isolate[p.worker] = true
		}
		s.mu.Unlock()
		s.tell("usage", h, outcome, fmt.Sprintf("400 %s (fields %s): the call's runs go one per call next pass", e.Code, strings.Join(fields, ",")))
	case outcome == "refused":
		retry()
		s.tell("usage", h, outcome, fmt.Sprintf("%d: check holo.endpointId and holo.keyFile; sent again", status))
	case err != nil:
		retry()
		s.tell("usage", h, outcome, fmt.Sprintf("holo unreachable (%v); sent again", err))
	default:
		retry()
		s.tell("usage", h, outcome, fmt.Sprintf("holo unreachable (%d); sent again", status))
	}
}

// retain deletes the run records 6.3 lets go: an ended or expired run with nothing in flight 10
// minutes after its last request once holo acknowledged or refused its totals, and after
// usageKeepDays when it never did (logged, counted); a run whose endpoint left server.json at once.
func (s *server) retain() {
	now := s.now()
	configured := map[string]bool{"": true}
	for _, h := range s.cfg.holos {
		configured[h.EndpointID] = true
	}
	keep := time.Duration(s.cfg.UsageKeepDays) * 24 * time.Hour
	var dropped []string
	s.mu.Lock()
	for w, r := range s.runs {
		acked := r.Refused || r.Seq <= r.Acked || r.EndpointID == ""
		over := s.ended[r.EndpointID][w] || now.Unix() >= r.Expires
		switch {
		case r.inflight > 0:
			continue
		case !configured[r.EndpointID]:
		case !over:
			continue
		case acked && now.Sub(r.LastAt) >= ackedKeep:
		case !acked && now.Sub(r.LastAt) >= keep:
		default:
			continue
		}
		if !acked {
			raw, _ := json.Marshal(r.Usage)
			dropped = append(dropped, fmt.Sprintf("worker %s of endpoint %s, totals %s", w, r.EndpointID, raw))
		}
		delete(s.runs, w)
		delete(s.isolate, w)
		s.dirty = true
	}
	s.mu.Unlock()
	for _, d := range dropped {
		s.metrics.inc("vibemon_usage_dropped_runs_total")
		log.Printf("vibemon serve: usage never acknowledged by holo, dropped: %s", d)
	}
}
