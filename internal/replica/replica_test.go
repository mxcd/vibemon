package replica_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/govengers/auth/seal"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mxcd/vibemon/internal/peer"
	"github.com/mxcd/vibemon/internal/replica"
	"github.com/mxcd/vibemon/internal/sharedstate"
	"github.com/mxcd/vibemon/internal/state"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

func TestMain(m *testing.M) { os.Exit(testdatabase.Main(m).Run()) }

// engine is serve as far as a replica sees it: it answers its own name once it admits.
type engine struct {
	name        string
	public      net.Listener
	server      *http.Server
	pass        http.Handler
	admitting   atomic.Bool
	inflight    atomic.Int64
	bodies      atomic.Int64  // requests whose body got a deadline as they were passed
	drain       time.Duration // DrainWithin; 0: 30 s
	arriving    atomic.Int64  // proven connections whose request has not counted itself
	connections atomic.Int64  // and how many there ever were
	// slow, when set, is waited for before an answer.
	slow  chan struct{}
	taken atomic.Int64
	// held, when set, is a stream that only a cut ends.
	held bool
	// parse, when set, stands for the engine reading the stored state.
	parse func(runs map[string][]byte) error

	mu    sync.Mutex
	steps []string
}

func (e *engine) step(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.steps = append(e.steps, name)
}

func (e *engine) done() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.steps)
}

func (e *engine) here(w http.ResponseWriter, _ *http.Request) {
	e.taken.Add(1)
	if e.slow != nil {
		<-e.slow
	}
	_, _ = io.WriteString(w, e.name)
}

func (e *engine) DrainWithin() time.Duration {
	if e.drain == 0 {
		return 30 * time.Second
	}
	return e.drain
}
func (e *engine) HoldBack() { e.step("hold") }
func (e *engine) Arriving() func() {
	e.arriving.Add(1)
	e.connections.Add(1)
	return sync.OnceFunc(func() { e.arriving.Add(-1) })
}

func (e *engine) Listen(pass http.Handler) <-chan error {
	e.pass = pass
	e.server = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !e.admitting.Load() {
			e.pass.ServeHTTP(w, r)
			return
		}
		e.here(w, r)
	})}
	failed := make(chan error, 1)
	go func() { failed <- e.server.Serve(e.public) }()
	return failed
}

func (e *engine) Local(unavailable http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer.Counted(r.Context())
		if !e.admitting.Load() {
			unavailable.ServeHTTP(w, r)
			return
		}
		e.here(w, r)
	})
}

func (e *engine) Parse(_, _, runs map[string][]byte) error {
	if e.parse == nil {
		return nil
	}
	return e.parse(runs)
}

func (e *engine) BodyDeadline(http.ResponseWriter, *http.Request) { e.bodies.Add(1) }

func (e *engine) Load() error { e.step("load"); return nil }
func (e *engine) Admit()      { e.step("admit"); e.admitting.Store(true) }
func (e *engine) Retire()     { e.admitting.Store(false); e.step("retire") }
func (e *engine) Work(context.Context) func() {
	e.step("work")
	return func() { e.step("stop") }
}
func (e *engine) Save() error { e.step("save"); return nil }
func (e *engine) Relinquish() { e.step("relinquish") }
func (e *engine) Exit()       { e.step("exit") }

func (e *engine) InFlight() int64 { return e.inflight.Load() }

func (e *engine) Drain(cut context.Context, linger time.Duration) {
	e.step("drain")
	if e.held {
		<-cut.Done()
		e.step("cut")
	}
	select {
	case <-cut.Done():
	case <-time.After(linger):
	}
	_ = e.server.Close()
}

// running is one replica at work.
type running struct {
	*replica.Replica
	engine *engine
	store  *sharedstate.Store
	url    string
	stop   context.CancelFunc
	ended  chan error
}

type world struct {
	t   *testing.T
	url string
	raw *pgxpool.Pool // to move time
}

func newWorld(t *testing.T) *world {
	t.Helper()
	pool := testdatabase.Postgres(t).PostgresPool()
	return &world{t: t, url: pool.Config().ConnString(), raw: pool}
}

func (w *world) listener() net.Listener {
	w.t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		w.t.Fatal(err)
	}
	return l
}

func key(id, secret string) seal.Key {
	made := make([]byte, 32)
	copy(made, "made-up key "+secret)
	return seal.Key{ID: id, Secret: made}
}

func (w *world) open(name, secret string) *sharedstate.Store {
	w.t.Helper()
	return w.openSealed(name, key("one", secret))
}

// openSealed opens a store that seals with the first key and opens with all.
func (w *world) openSealed(name string, keys ...seal.Key) *sharedstate.Store {
	w.t.Helper()
	sealer, err := seal.New(&seal.Options{Keys: keys})
	if err != nil {
		w.t.Fatal(err)
	}
	store, err := sharedstate.Open(context.Background(), &sharedstate.Options{URL: w.url, Sealer: sealer, Holder: name})
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(store.Close)
	return store
}

// start runs a replica called name; change, when set, alters its options.
func (w *world) start(name string, change func(*replica.Options, *engine)) *running {
	w.t.Helper()
	e := &engine{name: name, public: w.listener()}
	port := w.listener()
	store := w.open(name, "first")
	options := &replica.Options{Store: store, Engine: e, Peer: port, Address: port.Addr().String(),
		Try: 50 * time.Millisecond, Linger: 200 * time.Millisecond, Gone: 200 * time.Millisecond, Poll: 10 * time.Millisecond,
		Inspect: 100 * time.Millisecond}
	if change != nil {
		change(options, e)
	}
	r, err := replica.New(options)
	if err != nil {
		w.t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	cut, cutNow := context.WithCancel(context.Background())
	running := &running{Replica: r, engine: e, store: store, url: "http://" + e.public.Addr().String(), stop: stop, ended: make(chan error, 1)}
	go func() { running.ended <- r.Run(ctx, cut) }()
	w.t.Cleanup(func() {
		stop()
		cutNow()
		select {
		case err := <-running.ended:
			running.ended <- err
		case <-time.After(20 * time.Second):
			w.t.Errorf("%s does not end", name)
		}
	})
	return running
}

func (w *world) exec(statement string) {
	w.t.Helper()
	if _, err := w.raw.Exec(context.Background(), statement); err != nil {
		w.t.Fatalf("%s: %v", statement, err)
	}
}

// expire lets the active one's time run out in the database, which its process does not know of.
func (w *world) expire() {
	w.t.Helper()
	w.exec(`UPDATE leadership SET until = clock_timestamp()`)
}

// answer is who answers a request sent to r, "" when nobody does.
func (r *running) answer() string {
	response, err := (&http.Client{Timeout: 30 * time.Second}).Get(r.url + "/v1/x")
	if err != nil {
		return ""
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		return ""
	}
	return string(body)
}

func (w *world) wait(what string, done func() bool) {
	w.t.Helper()
	for end := time.Now().Add(20 * time.Second); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			w.t.Fatalf("never: %s", what)
		}
	}
}

func (w *world) ended(r *running) {
	w.t.Helper()
	select {
	case err := <-r.ended:
		r.ended <- err
		if err != nil {
			w.t.Errorf("%s: %v", r.engine.name, err)
		}
	case <-time.After(20 * time.Second):
		w.t.Fatalf("%s does not end", r.engine.name)
	}
}

func ready(r *running) bool { return r.Ready(context.Background()) == nil }

func metrics(t *testing.T, r *running) string {
	t.Helper()
	var text strings.Builder
	if err := r.WriteMetrics(&text); err != nil {
		t.Fatal(err)
	}
	return text.String()
}

func TestOneIsActiveAndHandsOver(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.start("a", func(o *replica.Options, _ *engine) { o.Linger = 2 * time.Second })
	w.wait("a answers", func() bool { return a.answer() == "a" })
	b := w.start("b", nil)
	w.wait("b is ready as a standby", func() bool { return ready(b) })
	if got := b.answer(); got != "a" {
		t.Fatalf("the standby's request was answered by %q", got)
	}
	if b.engine.bodies.Load() != 1 {
		t.Errorf("the passed request's body has no deadline: %d", b.engine.bodies.Load())
	}
	if !ready(a) || !strings.Contains(metrics(t, a), "vibemon_active 1\n") || !strings.Contains(metrics(t, b), "vibemon_active 0\n") {
		t.Errorf("active: %v\n%s\n%s", a.Ready(context.Background()), metrics(t, a), metrics(t, b))
	}
	if !strings.Contains(metrics(t, b), "vibemon_forward_wait_seconds_count 1\n") {
		t.Errorf("the passed request is not counted:\n%s", metrics(t, b))
	}

	a.stop()
	w.wait("b takes over", func() bool { return b.answer() == "b" })
	// The old one still passes on what reaches it.
	if got := a.answer(); got != "b" {
		t.Errorf("after the handover the old one's request was answered by %q", got)
	}
	if ready(a) {
		t.Error("a replica that hands over is ready")
	}
	w.ended(a)
	want := []string{"load", "admit", "work", "hold", "retire", "stop", "save", "relinquish", "drain", "exit"}
	if got := a.engine.done(); !slices.Equal(got, want) {
		t.Errorf("steps %v", got)
	}
}

// A process whose time was taken away saves nothing, hands what it holds into the rows, and ends.
func TestATakenOverReplicaStepsDownAndEnds(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	var retired atomic.Bool
	a := w.start("a", func(o *replica.Options, _ *engine) { o.Retired = func() { retired.Store(true) } })
	w.wait("a answers", func() bool { return a.answer() == "a" })
	b := w.start("b", nil)
	w.expire()
	w.ended(a)
	w.wait("b answers", func() bool { return b.answer() == "b" })
	want := []string{"load", "admit", "work", "retire", "stop", "relinquish", "drain", "exit"}
	if got := a.engine.done(); !slices.Equal(got, want) || !retired.Load() {
		t.Errorf("steps %v, retired %v", got, retired.Load())
	}
}

// With nobody to take over, the streams of a replica that stepped down are cut, so that it ends.
func TestStreamsAreCutWhenNobodyTakesOver(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.start("a", func(_ *replica.Options, e *engine) { e.held = true })
	w.wait("a answers", func() bool { return a.answer() == "a" })
	w.expire()
	w.ended(a)
	if got := a.engine.done(); !slices.Contains(got, "cut") {
		t.Errorf("steps %v", got)
	}
}

// busy is a store with a refresh that runs until it is let go.
type busy struct {
	*sharedstate.Store
	running atomic.Int32
}

func (b *busy) Unsettled() sharedstate.Unsettled {
	open := b.Store.Unsettled()
	open.Refreshes += int(b.running.Load())
	return open
}

func TestNoExitDuringARefresh(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	held := &busy{}
	held.running.Store(1)
	a := w.start("a", func(o *replica.Options, _ *engine) {
		held.Store = o.Store.(*sharedstate.Store)
		o.Store, o.Results = held, time.Millisecond
	})
	w.wait("a answers", func() bool { return a.answer() == "a" })
	a.stop()
	w.wait("a drained", func() bool { return slices.Contains(a.engine.done(), "drain") })
	select {
	case err := <-a.ended:
		t.Fatalf("it ended during a refresh: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	held.running.Store(0)
	w.ended(a)
}

// A standby that cannot open the stored state could not take over: it is not ready.
func TestNotReadyWithoutTheState(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.start("a", nil)
	w.wait("a answers", func() bool { return a.answer() == "a" })
	if err := a.store.Write("preferences", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	other := w.start("other", func(o *replica.Options, _ *engine) { o.Store = w.open("other", "second") })
	b := w.start("b", nil)
	w.wait("b is ready", func() bool { return ready(b) })
	if err := other.Ready(context.Background()); err == nil {
		t.Error("ready with a key that opens nothing")
	}
}

// A throttled refresh leaves its attempt open while the database does not take the closing. Only its
// holder may close it, so the holder stays until it has, and the next one can refresh.
func TestNoExitWhileAnAttemptIsNotClosed(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.start("a", func(o *replica.Options, _ *engine) { o.Results = time.Millisecond })
	w.wait("a answers", func() bool { return a.answer() == "a" })
	if err := a.store.FileLogin("u", []byte(`{}`), "rt-1"); err != nil {
		t.Fatal(err)
	}
	w.exec(`CREATE FUNCTION deaf() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'deaf'; END $$`)
	w.exec(`CREATE TRIGGER deaf BEFORE UPDATE ON logins FOR EACH ROW WHEN (NEW.attempt IS NULL AND OLD.attempt IS NOT NULL) EXECUTE FUNCTION deaf()`)
	throttled := &state.CallError{Err: errors.New("throttled"), Unused: true, Wait: time.Millisecond}
	if err := a.store.Refresh("u", func([]byte) ([]byte, string, error) { return nil, "", throttled }); !errors.Is(err, throttled) {
		t.Fatalf("the throttled refresh: %v", err)
	}
	a.stop()
	w.wait("a drained", func() bool { return slices.Contains(a.engine.done(), "drain") })
	select {
	case err := <-a.ended:
		t.Fatalf("it ended with an attempt open: %v", err)
	case <-time.After(1500 * time.Millisecond):
	}
	w.exec(`DROP TRIGGER deaf ON logins`)
	w.ended(a)
	b := w.start("b", nil)
	w.wait("b answers", func() bool { return b.answer() == "b" })
	if err := b.store.Refresh("u", func([]byte) ([]byte, string, error) { return []byte(`{"n":2}`), "rt-2", nil }); err != nil {
		t.Errorf("the next one cannot refresh: %v", err)
	}
}

// A replica that cannot read all of the state, for a key it lacks or a run it cannot parse, is not
// ready and never takes over; one that can does.
func TestOnlyWhoReadsAllTakesOver(t *testing.T) {
	t.Parallel()
	first, second := key("one", "first"), key("two", "second")
	for name, breakIt := range map[string]func(*testing.T, *world) func(*replica.Options, *engine){
		"the key of the preferences is missing": func(t *testing.T, w *world) func(*replica.Options, *engine) {
			writer := w.openSealed("writer", second, first)
			if became, err := writer.BecomeActive(context.Background(), "writer:1", "s"); err != nil || !became {
				t.Fatal(became, err)
			}
			if err := writer.Write(state.DocumentPreferences, []byte("{}")); err != nil {
				t.Fatal(err)
			}
			w.expire()
			return nil
		},
		"a run does not parse": func(_ *testing.T, w *world) func(*replica.Options, *engine) {
			w.exec(`INSERT INTO runs (id, body) VALUES ('run-1', '"odd"')`)
			return func(_ *replica.Options, e *engine) {
				e.parse = func(runs map[string][]byte) error {
					if len(runs["run-1"]) > 0 {
						return errors.New("the run run-1 does not parse")
					}
					return nil
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			change := breakIt(t, w)
			epoch := func() (epoch int) {
				if err := w.raw.QueryRow(context.Background(), `SELECT epoch FROM leadership`).Scan(&epoch); err != nil {
					t.Fatal(err)
				}
				return epoch
			}
			before := epoch()
			broken := w.start("broken", change)
			select {
			case err := <-broken.ended:
				t.Fatalf("it ended: %v", err)
			case <-time.After(time.Second):
			}
			if ready(broken) || epoch() != before {
				t.Fatalf("ready %v, active %v", ready(broken), epoch() != before)
			}
			healthy := w.start("healthy", func(o *replica.Options, _ *engine) {
				o.Store = w.openSealed("healthy", first, second)
			})
			w.wait("the healthy one answers", func() bool { return healthy.answer() == "healthy" })
		})
	}
}

// The proof before the take-over is not enough: the one that wins reads all of it again, and hands over
// at once when it cannot.
func TestWhoCannotReadAfterWinningHandsOver(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	var proofs atomic.Int32
	a := w.start("a", func(o *replica.Options, e *engine) {
		o.Inspect = time.Hour
		e.parse = func(map[string][]byte) error {
			if proofs.Add(1) > 1 {
				return errors.New("written meanwhile, and it does not parse")
			}
			return nil
		}
	})
	select {
	case err := <-a.ended:
		a.ended <- nil
		if err == nil {
			t.Error("ended without saying why")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("it does not end")
	}
	if got := a.engine.done(); slices.Contains(got, "load") || slices.Contains(got, "admit") {
		t.Errorf("steps %v", got)
	}
	var free bool
	if err := w.raw.QueryRow(context.Background(), `SELECT until <= clock_timestamp() FROM leadership`).Scan(&free); err != nil || !free {
		t.Errorf("handed over: %v, %v", free, err)
	}
}

// A proof that fails takes the one before back.
func TestAFailedProofTakesReadinessBack(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.start("a", nil)
	w.wait("a answers", func() bool { return a.answer() == "a" })
	var broken atomic.Bool
	b := w.start("b", func(_ *replica.Options, e *engine) {
		e.parse = func(map[string][]byte) error {
			if broken.Load() {
				return errors.New("it does not parse any more")
			}
			return nil
		}
	})
	w.wait("b is ready", func() bool { return ready(b) })
	broken.Store(true)
	w.wait("b is not ready", func() bool { return !ready(b) })
}

// The service still sends a standby requests for a while after it was told to stop.
func TestAStandbyThatEndsStillPassesOn(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	a := w.start("a", nil)
	w.wait("a answers", func() bool { return a.answer() == "a" })
	b := w.start("b", func(o *replica.Options, _ *engine) { o.Linger = 2 * time.Second })
	w.wait("b is ready", func() bool { return ready(b) })
	b.stop()
	w.wait("b drains", func() bool { return slices.Contains(b.engine.done(), "drain") })
	if got := b.answer(); got != "a" {
		t.Errorf("during the linger the request was answered by %q", got)
	}
	if ready(b) {
		t.Error("a replica that ends is ready")
	}
	w.ended(b)
	if got := b.answer(); got != "" {
		t.Errorf("after the linger the request was answered by %q", got)
	}
}

// A request passed to the active replica and not yet answered at a planned handover is answered by it.
func TestAPassedRequestSurvivesAPlannedHandover(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	release := make(chan struct{})
	a := w.start("a", func(o *replica.Options, e *engine) { e.slow, o.Linger = release, 10*time.Second })
	w.wait("a is ready", func() bool { return ready(a) })
	b := w.start("b", nil)
	w.wait("b is ready", func() bool { return ready(b) })
	answered := make(chan string, 1)
	go func() { answered <- b.answer() }()
	w.wait("a has the request", func() bool { return a.engine.taken.Load() == 1 })
	// the connection counted before its proof, and stopped counting when the request had it
	if a.engine.connections.Load() == 0 || a.engine.arriving.Load() != 0 {
		t.Errorf("connections %d, still arriving %d", a.engine.connections.Load(), a.engine.arriving.Load())
	}
	a.stop()
	w.wait("b is active", func() bool { return strings.Contains(metrics(t, b), "vibemon_active 1\n") })
	<-time.After(1500 * time.Millisecond) // the forwarder reads the epoch every second
	close(release)
	select {
	case got := <-answered:
		if got != "a" {
			t.Errorf("answered by %q", got)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("no answer")
	}
}

// A rollout can lower drainSeconds while the replica that goes still has the old value: a standby waits
// for the answer of a request it passed on for longer than its own.
func TestAStandbyWithAShorterDrainAwaitsTheOldOnesAnswer(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	release := make(chan struct{})
	a := w.start("a", func(o *replica.Options, e *engine) { e.slow, o.Linger = release, 10*time.Second })
	w.wait("a is ready", func() bool { return ready(a) })
	b := w.start("b", func(_ *replica.Options, e *engine) { e.drain = time.Second })
	w.wait("b is ready", func() bool { return ready(b) })
	answered := make(chan string, 1)
	go func() { answered <- b.answer() }()
	w.wait("a has the request", func() bool { return a.engine.taken.Load() == 1 })
	a.stop()
	w.wait("b is active", func() bool { return strings.Contains(metrics(t, b), "vibemon_active 1\n") })
	<-time.After(3 * time.Second)
	close(release)
	select {
	case got := <-answered:
		if got != "a" {
			t.Errorf("answered by %q", got)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("no answer")
	}
}
