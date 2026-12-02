package main

import (
	"net/http"
	"slices"
	"sync"
	"time"
)

// sessionWatch is what the dashboard shows of the auth proxy's traffic in this process: per session
// id, the requests in flight and the status of the last answer. The book (sessions.go) says which
// account a session runs on; this only says what is passing right now.
type sessionWatch struct {
	mu       sync.Mutex
	sessions map[string]*sessionTraffic // "" holds the requests without a session id
	onChange func()
	pruned   time.Time // when the last prune was started
}

// watchPruneEvery is how often a request starts a prune, which then runs beside it: the request
// path only compares a time.
const watchPruneEvery = time.Minute

type sessionTraffic struct {
	InFlight int
	Status   int
	At       time.Time // the last arrival or answer
}

func newSessionWatch(onChange func()) *sessionWatch {
	return &sessionWatch{sessions: map[string]*sessionTraffic{}, onChange: onChange}
}

// wrap counts a request as in flight from its arrival until next returns, which for the
// ReverseProxy is after the last byte of a streamed answer. A nil watch wraps nothing.
func (w *sessionWatch) wrap(next http.Handler) http.Handler {
	if w == nil {
		return next
	}
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		id := sessionID(r)
		w.begin(id)
		rec := &statusRecorder{ResponseWriter: rw, seen: func(status int) { w.answered(id, status) }}
		defer w.end(id)
		next.ServeHTTP(rec, r)
	})
}

func (w *sessionWatch) change(id string, f func(*sessionTraffic)) {
	w.mu.Lock()
	t := w.sessions[id]
	if t == nil {
		t = &sessionTraffic{}
		w.sessions[id] = t
	}
	f(t)
	now := time.Now()
	t.At = now // t is shared with the session's other requests: read it under the lock only
	prune := now.Sub(w.pruned) >= watchPruneEvery
	if prune {
		w.pruned = now
	}
	w.mu.Unlock()
	if prune {
		go w.prune(now)
	}
	if w.onChange != nil {
		w.onChange()
	}
}

func (w *sessionWatch) begin(id string) { w.change(id, func(t *sessionTraffic) { t.InFlight++ }) }

func (w *sessionWatch) answered(id string, status int) {
	w.change(id, func(t *sessionTraffic) { t.Status = status })
}

func (w *sessionWatch) end(id string) { w.change(id, func(t *sessionTraffic) { t.InFlight-- }) }

// prune forgets the sessions idle past restingAfter, whose status the dashboard no longer lists,
// and beyond sessionBookCap the longest idle ones, so ids a client invents cannot grow the map
// for longer than watchPruneEvery.
func (w *sessionWatch) prune(now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var idle []string
	for k, t := range w.sessions {
		switch {
		case t.InFlight > 0:
		case now.Sub(t.At) >= restingAfter:
			delete(w.sessions, k)
		default:
			idle = append(idle, k)
		}
	}
	if over := len(w.sessions) - sessionBookCap; over > 0 {
		slices.SortFunc(idle, func(a, b string) int { return w.sessions[a].At.Compare(w.sessions[b].At) })
		for _, k := range idle[:min(over, len(idle))] {
			delete(w.sessions, k)
		}
	}
}

// snapshot copies the traffic by session id. A nil watch has none.
func (w *sessionWatch) snapshot() map[string]sessionTraffic {
	out := map[string]sessionTraffic{}
	if w == nil {
		return out
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for k, t := range w.sessions {
		out[k] = *t
	}
	return out
}

// statusRecorder reports the status of an answer once, when its header is written. Unwrap keeps
// the ReverseProxy's flushes (SSE) and hijacks reaching the real writer.
type statusRecorder struct {
	http.ResponseWriter
	seen  func(int)
	wrote bool
}

func (s *statusRecorder) WriteHeader(status int) {
	if !s.wrote && status >= 200 {
		s.wrote = true
		s.seen(status)
	}
	s.ResponseWriter.WriteHeader(status)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if !s.wrote {
		s.WriteHeader(http.StatusOK)
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// entriesSince copies the book's sessions seen at or after since, by session id. A nil book has none.
func (b *sessionBook) entriesSince(since time.Time) map[string]sessionEntry {
	out := map[string]sessionEntry{}
	if b == nil {
		return out
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, e := range b.entries {
		if !e.Seen.Before(since) {
			out[id] = e
		}
	}
	return out
}
