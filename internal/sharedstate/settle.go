package sharedstate

import (
	"context"
	"slices"
	"time"
)

// settleEvery is how often what the database did not take is tried again.
const settleEvery = time.Second

// ending is a write that has to reach the database whoever is active: the end of an attempt of this
// process, or what one of its requests used. Writing it twice changes nothing.
type ending struct {
	attempt string // of a refresh; "" for a request
	key     string // the account of the refresh
	pair    bool   // a new pair, which is lost if this process ends first
	run     func(context.Context) error
}

// Unsettled is what has not reached the database yet. A process does not end while Refreshes or Pairs
// is not zero.
type Unsettled struct {
	Refreshes int // calls of Refresh that run
	Pairs     int // new pairs that are not stored
	Attempts  int // attempts that are not closed
	Results   int // used usage of ended requests that is not written
}

// Unsettled counts what is left to do.
func (s *Store) Unsettled() Unsettled {
	counted := Unsettled{Refreshes: int(s.running.Load())}
	s.pending.Lock()
	defer s.pending.Unlock()
	for _, waiting := range s.endings {
		switch {
		case waiting.pair:
			counted.Pairs++
		case waiting.attempt != "":
			counted.Attempts++
		default:
			counted.Results++
		}
	}
	return counted
}

// unstored reports whether a pair of the account waits to be stored.
func (s *Store) unstored(key string) bool {
	s.pending.Lock()
	defer s.pending.Unlock()
	return slices.ContainsFunc(s.endings, func(waiting *ending) bool { return waiting.pair && waiting.key == key })
}

// settle writes the ending now, or leaves it to be tried again.
func (s *Store) settle(waiting *ending) {
	if !s.try(waiting) {
		s.pend(waiting)
	}
}

// pend leaves the ending to be tried again. It takes no lock of the store but its own.
func (s *Store) pend(waiting *ending) {
	s.pending.Lock()
	defer s.pending.Unlock()
	s.endings = append(s.endings, waiting)
}

// try writes the ending and says whether it is done with.
func (s *Store) try(waiting *ending) bool {
	ctx, cancel := call()
	defer cancel()
	err := s.reach(ctx)
	if err == nil {
		err = waiting.run(ctx)
	}
	if err != nil {
		return false
	}
	if waiting.attempt != "" {
		s.mutex.Lock()
		delete(s.attempts, waiting.attempt)
		delete(s.logins, waiting.key) // read what is stored now
		s.mutex.Unlock()
	}
	return true
}

// Settle tries everything that is waiting once more.
func (s *Store) Settle() {
	s.settling.Lock()
	defer s.settling.Unlock()
	s.pending.Lock()
	waiting := slices.Clone(s.endings)
	s.pending.Unlock()
	for _, one := range waiting {
		if s.try(one) {
			s.pending.Lock()
			s.endings = slices.DeleteFunc(s.endings, func(other *ending) bool { return other == one })
			s.pending.Unlock()
		}
	}
}

// keepSettling tries what is waiting until the store is closed.
func (s *Store) keepSettling(ctx context.Context) {
	defer close(s.settled)
	ticker := time.NewTicker(settleEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.Settle()
		}
	}
}
