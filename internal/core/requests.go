package core

import (
	"encoding/json"
	"log"
	"slices"
	"time"

	"github.com/mxcd/vibemon/internal/state"
)

// The requests written down before they are sent (dispatch), and who counts what they used. The
// active process counts in memory and strikes the row in the save that holds the usage, one step. A
// process that is not active any more cannot save: it writes the usage into the row (Finish), and the
// next active one takes it in (takeEarlier, collectEarlier). A row that is struck takes nothing, so
// nothing is counted twice.

// requestResult is what an ended request used.
type requestResult struct {
	Account string       `json:"account,omitempty"` // the vault key of a key account, whose spend it is
	Month   string       `json:"month,omitempty"`   // of that spend, 2006-01 in UTC
	Lines   []usageTotal `json:"lines,omitempty"`
	// Unmetered: the usage is not complete.
	Unmetered bool `json:"unmetered,omitempty"`
}

const (
	// earlierEvery is how often the rows of earlier active processes are read again.
	earlierEvery = 5 * time.Second
	// earlierGrace is how long past the drain an earlier process has to write a request's usage.
	earlierGrace = time.Minute
)

// countLocked adds a result to its run and, for a key account's spend of this month, to the meter.
func (s *server) countLocked(worker string, result requestResult) {
	var spent int64
	for _, line := range result.Lines {
		for _, c := range line.CostMicroUSD {
			spent += c
		}
	}
	if r := s.runs[worker]; r != nil {
		for _, line := range result.Lines {
			r.Usage = addUsage(r.Usage, line.Model, line.Billing, line.Tokens, line.CostMicroUSD, line.Unpriced)
			if r.Lease {
				r.Pending = addUsage(r.Pending, line.Model, line.Billing, line.Tokens, line.CostMicroUSD, line.Unpriced)
			}
		}
		if result.Unmetered {
			r.Unmetered++
			if r.Lease {
				r.PendingUnmetered++
			}
		}
	}
	if result.Account != "" && result.Month == month(s.now()) {
		sp := s.spend[result.Account]
		if sp.Month != result.Month {
			sp = monthSpend{Month: result.Month}
		}
		sp.MicroUSD += spent
		s.spend[result.Account] = sp
	}
	s.dirty = true
}

// endLocked notes that a request which was written down is over, in the same hold of mu as its usage
// is counted, so the save that holds the usage strikes the row. It answers what is to be written into
// the row instead, by a process that is not active any more: finish it once mu is free.
func (s *server) endLocked(id string, result requestResult) map[string]requestResult {
	if !s.sent[id] {
		return nil
	}
	delete(s.sent, id)
	s.ended, s.dirty = append(s.ended, id), true
	s.unstruck[id] = result
	if !s.passive {
		return nil
	}
	return map[string]requestResult{id: result}
}

// relinquish is called once this process is not the active one: what it has counted and not saved,
// and what still ends here, goes into the rows.
func (s *server) relinquish() {
	s.mu.Lock()
	s.passive = true
	late := make(map[string]requestResult, len(s.unstruck))
	for id, result := range s.unstruck {
		late[id] = result
	}
	s.mu.Unlock()
	s.finish(late)
}

func (s *server) finish(results map[string]requestResult) {
	for id, result := range results {
		body, err := json.Marshal(result)
		if err == nil {
			err = s.runStore.Finish(id, body)
		}
		if err != nil {
			log.Printf("vibemon serve: the usage of an ended request is not written: %v", err)
		}
	}
}

// takeEarlier counts the requests earlier active processes sent and nobody has taken in as in flight:
// they keep their run, and a lease's usage from being final. They hold neither their run's nor their
// user's bound: those share this process out, and a request whose process was killed stays open for a
// drain's time and more, in which its client could send nothing. So across a change a user can have up
// to the bound on each of the two.
func (s *server) takeEarlier(earlier []state.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, request := range earlier {
		r := s.runs[request.RunID]
		if r == nil {
			r = &run{UserID: request.UserID, FirstAt: request.StartedAt, LastAt: request.StartedAt, Expires: request.StartedAt.Add(keyRunIdle).Unix()}
			s.runs[request.RunID] = r
		}
		r.inflight++
		r.earlier++
		s.earlier[request.ID] = request
	}
	s.earlierDeadline = s.now().Add(time.Duration(s.cfg.DrainSeconds)*time.Second + earlierGrace)
}

// collectEarlier takes in the usage the earlier requests ended with. One still open at the deadline
// counts as unmetered.
func (s *server) collectEarlier() error {
	s.mu.Lock()
	waiting := len(s.earlier)
	s.mu.Unlock()
	if waiting == 0 {
		return nil
	}
	_, _, rows, err := s.runStore.Runs()
	if err != nil {
		return err
	}
	results := make(map[string][]byte, len(rows))
	for _, row := range rows {
		results[row.ID] = row.Result
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	late := s.now().After(s.earlierDeadline)
	for id, request := range s.earlier {
		body, stored := results[id]
		var result requestResult
		switch {
		case !stored: // struck already
		case body != nil:
			if json.Unmarshal(body, &result) != nil {
				result = requestResult{Unmetered: true}
			}
		case late:
			result = requestResult{Unmetered: true}
		default:
			continue
		}
		s.countLocked(request.RunID, result)
		if stored {
			s.ended = append(s.ended, id)
		}
		if r := s.runs[request.RunID]; r != nil {
			r.inflight--
			r.earlier--
		}
		delete(s.earlier, id)
	}
	tellChangeHooks()
	return nil
}

// releaseLocked gives up one request's place in its run's and its user's bounds.
func (s *server) releaseLocked(worker string) {
	r := s.runs[worker]
	if r == nil {
		return
	}
	r.inflight--
	if r.UserID != "" && !r.Lease { // a lease token's requests do not count against its user's (enterLease)
		if s.userInflight[r.UserID]--; s.userInflight[r.UserID] <= 0 {
			delete(s.userInflight, r.UserID)
		}
	}
}

// struckLocked forgets the results of the rows a save has struck.
func (s *server) struckLocked(ids []string) {
	for _, id := range ids {
		delete(s.unstruck, id)
	}
	s.ended = slices.Delete(s.ended, 0, len(ids))
}
