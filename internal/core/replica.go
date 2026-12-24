package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/mxcd/vibemon/internal/peer"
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
		r, sent := s.server.arrive(r)
		defer sent()
		taken := s.server.takesPassed.Load()
		// After the look: what arrive does not count, a request of the app, is taken or not while the
		// connection still counts.
		peer.Counted(r.Context())
		if !taken {
			sent()
			unavailable.ServeHTTP(w, r)
			return
		}
		s.server.serveHere(w, r)
	})
}

// Parse reads everything that is stored, as it comes from the store: the documents, the meter's among
// them, the logins by account key and the runs by id. It changes nothing; a replica that cannot read
// all of it must not become the active one.
func (s *Serve) Parse(documents, logins, runs map[string][]byte) error {
	read := func(what string, body []byte, into any) error {
		if err := json.Unmarshal(body, into); err != nil {
			return fmt.Errorf("%s does not parse: %w", what, err)
		}
		return nil
	}
	shapes := map[string]func() any{
		state.DocumentVault:       func() any { return &Vault{} },
		state.DocumentFleet:       func() any { return &fleetState{} },
		state.DocumentPreferences: func() any { return &prefs{} },
		"meter":                   func() any { return &runsFile{} },
	}
	for name, body := range documents {
		shape, known := shapes[name]
		if !known || name == state.DocumentVault && len(bytes.TrimSpace(body)) == 0 {
			continue
		}
		if err := read("the document "+name, body, shape()); err != nil {
			return err
		}
	}
	for key, body := range logins {
		into := any(&OAuth{})
		if keyKind(key) == kindCodex {
			into = &codexAuth{}
		}
		if err := read("the login of "+key, body, into); err != nil {
			return err
		}
	}
	for id, body := range runs {
		if err := read("the run "+id, body, &run{}); err != nil {
			return err
		}
	}
	return nil
}

// BodyDeadline gives the body of a request that is passed on as long as the proxy's own ones have,
// so that a client that stops in the middle of it does not keep its slot.
func (s *Serve) BodyDeadline(w http.ResponseWriter, r *http.Request) {
	s.server.bodyDeadline(w, r)
}

// Load reads the state the replica serves from.
func (s *Serve) Load() error { return s.server.loadState() }

// Admit makes this process answer the requests itself.
func (s *Serve) Admit() {
	s.server.takesPassed.Store(true)
	s.server.admitting.Store(true)
}

// holdAtMost bounds HoldBack: for a body that arrives slowly, and a proven connection that says nothing.
const holdAtMost = 2 * time.Second

// Arriving counts a connection of the peer port as arriving: from before its proof until counted is
// called, by its request once that counts itself or by its end.
func (s *Serve) Arriving() (counted func()) {
	s.server.arriving.Add(1)
	return sync.OnceFunc(func() { s.server.arriving.Add(-1) })
}

// HoldBack passes every new request of the public listener on again and returns once those admitted
// here, and those of connections proven on the peer port, have been sent for the first time (past the
// last check of the time as the active one) or have ended. The count only falls from here on, apart
// from requests passed on and connections refused at once, so the first zero is final. It waits no longer for a process whose time
// as the active one is over: nothing is sent by it any more.
func (s *Serve) HoldBack() {
	s.server.admitting.Store(false)
	began := time.Now()
	for s.server.arriving.Load() > 0 && time.Since(began) < holdAtMost && s.server.runStore.Active() {
		<-time.After(10 * time.Millisecond)
	}
}

// DrainWithin is how long Drain gives what is under way (drainSeconds).
func (s *Serve) DrainWithin() time.Duration {
	return time.Duration(s.server.cfg.DrainSeconds) * time.Second
}

// Retire admits nothing more: requests are passed on again, the poll ends after its current account.
// It waits for nobody who scrapes: the next scrape drops what /metrics says of the accounts.
func (s *Serve) Retire() {
	s.server.admitting.Store(false)
	s.server.takesPassed.Store(false)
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

// Drain keeps the public listener for linger, passing on what still reaches it, then closes the
// sockets passed on and the listener, lets what it took end, and waits for what came on the peer
// port: drainSeconds in all at most or until cut ends. The ops listener stays until Exit.
func (s *Serve) Drain(cut context.Context, linger time.Duration) {
	ctx, cancel := context.WithTimeout(cut, time.Duration(s.server.cfg.DrainSeconds)*time.Second)
	defer cancel()
	select {
	case <-ctx.Done():
	case <-time.After(linger):
	}
	s.server.closeSockets()
	// Also while requests keep coming: waiting for a moment without one first would keep it open.
	if s.serving.public.Shutdown(ctx) != nil {
		_ = s.serving.public.Close()
		return
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for s.InFlight() > 0 {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// InFlight is how many requests are still being handled: those answered here and those passed on.
func (s *Serve) InFlight() int64 { return s.server.inflight.Load() + s.server.passing.Load() }

// Exit closes the ops listener.
func (s *Serve) Exit() { _ = s.serving.ops.Close() }

// Hostname is the replica's name on the network, "replica" when it has none.
func Hostname() string {
	name, err := os.Hostname()
	if err != nil || name == "" {
		return "replica"
	}
	return name
}
