// Package replica runs vibemon serve as one of several replicas on one shared store: one is active and
// answers the requests, the others stand by, pass every request on and take over when its time is over.
// A process is active once at most; one that was ends and comes back as a new one.
package replica

import (
	"context"
	"crypto/rand"
	"errors"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mxcd/vibemon/internal/peer"
	"github.com/mxcd/vibemon/internal/sharedstate"
)

// Store is what a replica asks of the shared store; *sharedstate.Store is one.
type Store interface {
	Leadership(ctx context.Context) (sharedstate.Leadership, error)
	BecomeActive(ctx context.Context, address, secret string) (bool, error)
	Keep(ctx context.Context) error
	Active() bool
	StepDown()
	HandOver(ctx context.Context) error
	Unsettled() sharedstate.Unsettled
	Inspect(ctx context.Context) (sharedstate.Stored, error)
	Reseal(ctx context.Context) (retirable bool, err error)
	OldestAttempt(ctx context.Context) (time.Duration, error)
}

// Engine is serve as a replica drives it; *core.Serve is one.
type Engine interface {
	Listen(pass http.Handler) <-chan error
	Local(unavailable http.Handler) http.Handler
	// BodyDeadline bounds the time the body of a request that is passed on may take.
	BodyDeadline(w http.ResponseWriter, r *http.Request)
	// Parse reads everything that is stored as Load and the requests would, and changes nothing.
	Parse(documents, logins, runs map[string][]byte) error
	Load() error
	Admit()
	Retire()
	Work(ctx context.Context) (stop func())
	Save() error
	Relinquish()
	Drain(cut context.Context, linger time.Duration)
	// DrainWithin is how long Drain gives what is under way, at most: the same on every replica.
	DrainWithin() time.Duration
	// HoldBack admits nothing new on the public port and returns once what was admitted is written
	// down, so that a planned handover refuses none of it. What the peer port brings is still taken.
	HoldBack()
	// Arriving counts a connection of the peer port for HoldBack to wait for, until counted is called.
	Arriving() (counted func())
	InFlight() int64
	Exit()
}

// Options are a Replica's; Store, Engine, Peer and Address are required.
type Options struct {
	Store  Store
	Engine Engine
	// Peer is the bound peer port, on which the other replicas pass requests here; Address is its host
	// and port as they reach it.
	Peer    net.Listener
	Address string
	// Retired closes what would keep clients on this process once it is not the active one: the
	// dashboard's sockets.
	Retired func()

	// Every time below has the plan's value when 0.
	Try     time.Duration // between two tries to become active: 1 s
	Linger  time.Duration // the public listener stays this long once the replica ends: 5 s
	Gone    time.Duration // nobody active this long after stepping down ends the drain: 5 s
	Results time.Duration // wait for usage that is not written: 60 s
	Reseal  time.Duration // between two reseals: 1 min
	Inspect time.Duration // between two proofs that the state opens and parses: 30 s
	Poll    time.Duration // between two looks at what is left before the exit: 100 ms
}

// The bounds of readiness (Ready).
const (
	readWithin    = 3 * time.Second
	goneWithin    = 60 * time.Second
	inspectWithin = time.Minute
	handOverWait  = 5 * time.Second
	// oldestEnds is how long a replica that goes lives at most, as the manifest ends its pod
	// (terminationGracePeriodSeconds). Its drainSeconds may be longer than this one's after a rollout.
	oldestEnds = 3 * time.Minute
)

// Replica is one of the replicas.
type Replica struct {
	options Options
	secret  string

	// serving: active, with the state loaded. ended: this process is retiring or ending.
	serving, ended atomic.Bool

	mu                  sync.Mutex
	readAt, inspectedAt time.Time // the last read of the row with somebody active, and the last proof
	gone                time.Duration
	epoch               int64
	retirable           bool
	oldestAttempt       time.Duration
	held                time.Duration // forwarded requests' waits together
	passed              int64
}

// New checks the options.
func New(options *Options) (*Replica, error) {
	if options == nil || options.Store == nil || options.Engine == nil || options.Peer == nil || options.Address == "" {
		return nil, errors.New("replica: Options needs Store, Engine, Peer and Address")
	}
	r := &Replica{options: *options, secret: rand.Text()}
	for value, fallback := range map[*time.Duration]time.Duration{
		&r.options.Try: time.Second, &r.options.Linger: 5 * time.Second, &r.options.Gone: 5 * time.Second,
		&r.options.Results: time.Minute, &r.options.Reseal: time.Minute, &r.options.Inspect: 30 * time.Second,
		&r.options.Poll: 100 * time.Millisecond,
	} {
		if *value == 0 {
			*value = fallback
		}
	}
	if r.options.Retired == nil {
		r.options.Retired = func() {}
	}
	return r, nil
}

// Run serves until ctx ends (the first SIGTERM) or this process stops being the active one, and returns
// once nothing is left that would be lost with the process. cut (a second signal) ends the drain.
func (r *Replica) Run(ctx, cut context.Context) error {
	engine := r.options.Engine
	forwarder, err := peer.NewForwarder(&peer.Options{Active: r.holder, Held: r.note, Passing: engine.BodyDeadline,
		Drain: max(engine.DrainWithin(), oldestEnds)})
	if err != nil {
		return err
	}
	passedHere := &http.Server{
		Handler:           engine.Local(http.HandlerFunc(peer.Refuse)),
		ReadHeaderTimeout: 10 * time.Second,
		ConnContext:       peer.ConnContext,
	}
	failed := make(chan error, 2)
	go func() {
		failed <- passedHere.Serve(peer.Listen(r.options.Peer, func() (string, bool) { return r.secret, r.serving.Load() }, engine.Arriving))
	}()
	public := engine.Listen(forwarder)
	go func() { failed <- <-public }()

	// What the row and the store say is read for as long as the process runs, for Ready and Metrics.
	watching, unwatch := context.WithCancel(context.Background())
	defer unwatch()
	go r.watch(watching)

	won, err := r.turn(ctx, failed)
	r.ended.Store(true)

	// A standby lingers too: requests reach it until the service has taken it out of its endpoints.
	draining, stopDraining := r.cutWhenNobodyTakesOver(cut, won && ctx.Err() == nil)
	engine.Drain(draining, r.options.Linger) // it waits for the requests of both ports
	stopDraining()
	_ = passedHere.Close()
	r.settle()
	engine.Exit()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// turn stands by until this process is the active one, serves, and retires: by the end of ctx with a
// handover, else because it is not the active one any more. It answers whether it ever was.
func (r *Replica) turn(ctx context.Context, failed <-chan error) (won bool, err error) {
	store, engine := r.options.Store, r.options.Engine
	for !won {
		// Only a replica that has just opened and parsed the whole state tries to take over.
		if r.proven() {
			won, err = store.BecomeActive(ctx, r.options.Address, r.secret)
			if err != nil && ctx.Err() == nil {
				log.Printf("vibemon serve: standing by: %v", err)
			}
		}
		if won {
			break
		}
		select {
		case <-ctx.Done():
			return false, nil
		case err := <-failed:
			return false, err
		case <-time.After(r.options.Try):
		}
	}
	log.Printf("vibemon serve: active")
	keeping, stopKeeping := context.WithCancel(context.Background())
	defer stopKeeping()
	lost := make(chan error, 1)
	go func() {
		if err := store.Keep(keeping); err != nil {
			lost <- err
		}
	}()
	// Once more: the one before may have written since the last proof.
	err = r.prove(keeping)
	if err == nil {
		err = engine.Load()
	}
	if err != nil {
		stopKeeping()
		r.handOver()
		return true, err
	}
	engine.Admit()
	r.serving.Store(true)
	stop := engine.Work(keeping)
	go r.reseal(keeping)

	handover := false
	select {
	case <-ctx.Done():
		handover = true
	case err = <-failed:
		handover = true
	case why := <-lost:
		log.Printf("vibemon serve: %v", why)
	}
	// No new proof on the peer port first; then nothing new is admitted: from here on requests are
	// passed on.
	r.ended.Store(true)
	r.serving.Store(false)
	if handover {
		engine.HoldBack() // still active, and renewing
	}
	engine.Retire()
	stop()
	stopKeeping()
	if handover {
		if serr := engine.Save(); serr != nil {
			log.Printf("vibemon serve: the runs are not written: %v", serr)
		}
		r.handOver()
	}
	engine.Relinquish()
	r.options.Retired()
	return true, err
}

func (r *Replica) handOver() {
	ctx, cancel := context.WithTimeout(context.Background(), handOverWait)
	defer cancel()
	if err := r.options.Store.HandOver(ctx); err != nil {
		log.Printf("vibemon serve: not handed over, the time runs out by itself: %v", err)
	}
}

// cutWhenNobodyTakesOver ends the drain's context when this process stepped down on its own and nobody
// is active for Gone although the database answers: the streams are cut, so that the process can end
// and come back as a standby.
func (r *Replica) cutWhenNobodyTakesOver(cut context.Context, steppedDown bool) (context.Context, context.CancelFunc) {
	draining, cancel := context.WithCancel(cut)
	if !steppedDown {
		return draining, cancel
	}
	go func() {
		for {
			select {
			case <-draining.Done():
				return
			case <-time.After(r.options.Try):
			}
			reading, done := context.WithTimeout(draining, readWithin)
			row, err := r.options.Store.Leadership(reading)
			done()
			if err == nil && row.Gone >= r.options.Gone {
				log.Printf("vibemon serve: nobody is active: the streams are cut")
				cancel()
				return
			}
		}
	}()
	return draining, cancel
}

// settle waits for what would be lost with the process, without bound: a refresh that runs, a new pair
// that is not stored and an attempt that is not closed, which only its holder may end and which would
// otherwise hold its login back from every refresh. The usage of ended requests it waits for Results at
// most.
func (r *Replica) settle() {
	began := time.Now()
	said := false
	for {
		open := r.options.Store.Unsettled()
		unwritten := open.Results > 0 || r.options.Engine.InFlight() > 0
		held := open.Refreshes + open.Pairs + open.Attempts
		if held == 0 && (!unwritten || time.Since(began) >= r.options.Results) {
			return
		}
		if !said && held > 0 {
			said = true
			log.Printf("vibemon serve: waiting before the exit: %d refreshes run, %d new logins to store, %d attempts to close",
				open.Refreshes, open.Pairs, open.Attempts)
		}
		time.Sleep(r.options.Poll)
	}
}

// holder is who requests are passed on to.
func (r *Replica) holder(ctx context.Context) (peer.Holder, error) {
	row, err := r.options.Store.Leadership(ctx)
	if err != nil || row.Gone >= 0 {
		return peer.Holder{Epoch: row.Epoch, Released: row.Released}, err
	}
	return peer.Holder{Epoch: row.Epoch, Address: row.Address, Secret: row.Secret, Released: row.Released}, nil
}

func (r *Replica) note(wait time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held += wait
	r.passed++
}

// watch reads the row every Try, and proves every Inspect that the whole stored state opens with this
// replica's keys.
func (r *Replica) watch(ctx context.Context) {
	for {
		reading, done := context.WithTimeout(ctx, readWithin)
		row, err := r.options.Store.Leadership(reading)
		done()
		r.mu.Lock()
		if err == nil {
			r.readAt, r.gone, r.epoch = time.Now(), row.Gone, row.Epoch
		}
		prove := time.Since(r.inspectedAt) >= r.options.Inspect
		r.mu.Unlock()
		if prove {
			if err := r.prove(ctx); err != nil && ctx.Err() == nil {
				log.Printf("vibemon serve: the stored state cannot be served from: %v", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.options.Try):
		}
	}
}

// prove opens the whole stored state with this replica's keys and parses it.
func (r *Replica) prove(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, inspectWithin/2)
	defer cancel()
	stored, err := r.options.Store.Inspect(ctx)
	if err == nil {
		err = r.options.Engine.Parse(stored.Documents, stored.Logins, stored.Runs)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inspectedAt = time.Time{}
	if err == nil {
		r.inspectedAt = time.Now()
	}
	return err
}

// proven reports whether a proof of the last minute succeeded and none failed since.
func (r *Replica) proven() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Since(r.inspectedAt) < inspectWithin
}

// reseal keeps sealing under the first key, for as long as this process is active.
func (r *Replica) reseal(ctx context.Context) {
	tick := time.NewTicker(r.options.Reseal)
	defer tick.Stop()
	for {
		retirable, err := r.options.Store.Reseal(ctx)
		if err != nil && ctx.Err() == nil {
			log.Printf("vibemon serve: reseal: %v", err)
		}
		age, ageErr := r.options.Store.OldestAttempt(ctx)
		r.mu.Lock()
		if err == nil {
			r.retirable = retirable
		}
		if ageErr == nil {
			r.oldestAttempt = age
		}
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
