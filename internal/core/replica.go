package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"

	"github.com/mxcd/vibemon/internal/state"
)

// A shared serve is one replica of several on one store. Whoever runs it (internal/replica) takes it
// through its steps: Listen, which passes every request on; then, once it is the active one, Load,
// Work and Admit; and at the end Retire, Save or Relinquish, and Drain.

// noLogin is a replica's secret store: there is no login of Claude Code for it, and its vault is in
// the shared store.
type noLogin struct{}

func (noLogin) read(string) (string, error) {
	return "", fmt.Errorf("a replica has no login of Claude Code: %w", fs.ErrNotExist)
}

func (noLogin) write(string, string) error {
	return errors.New("a replica writes no secret of its own")
}

func (noLogin) remove(string) error { return errors.New("a replica removes no secret of its own") }

// useSharedStore puts shared in place of the files, for the life of the process.
func useSharedStore(shared state.Store) {
	claimServer()
	secrets = noLogin{}
	store = splitLogins{shared}
}

// Listen starts serving both listeners; every request of the public one goes to pass until Admit. The
// channel carries the failure of a listener.
func (s *Serve) Listen(pass http.Handler) <-chan error {
	s.server.pass = pass
	s.serving = s.server.listen(s.public, s.ops)
	return s.serving.failed
}

// Local serves the requests another replica passed on: they are answered here and never passed on
// again. While this process does not admit, unavailable answers them.
func (s *Serve) Local(unavailable http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.server.admitting.Load() {
			unavailable.ServeHTTP(w, r)
			return
		}
		s.server.serveHere(w, r)
	})
}

// Load reads the state the replica serves from.
func (s *Serve) Load() error { return s.server.loadState() }

// Admit makes this process answer the requests itself.
func (s *Serve) Admit() { s.server.admitting.Store(true) }

// Retire admits nothing more: requests are passed on again, the poll ends after its current account.
func (s *Serve) Retire() {
	s.server.admitting.Store(false)
	s.server.mon.stop()
}

// Work runs the poll, the window spread and the writer of the run table until stop, which returns once
// a write under way has finished.
func (s *Serve) Work(ctx context.Context) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	go s.server.mon.loop()
	written := s.server.work(ctx)
	return func() {
		cancel()
		s.server.mon.stop()
		written()
	}
}

// Save writes the run table for the last time, while this process is still the active one.
func (s *Serve) Save() error { return s.server.saveLast() }

// Relinquish writes into the requests' rows what this process counted and could not save, and from now
// on what ends here: it is not the active one any more.
func (s *Serve) Relinquish() { s.server.relinquish() }

// Drain lets the requests in flight finish for drainSeconds at most, or until cut ends, and closes the
// listeners.
func (s *Serve) Drain(cut context.Context) { s.server.drain(s.serving, cut) }
