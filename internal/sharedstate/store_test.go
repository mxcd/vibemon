package sharedstate_test

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/govengers/auth/seal"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mxcd/vibemon/internal/sharedstate"
	"github.com/mxcd/vibemon/internal/state"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

// world is one database that several processes share.
type world struct {
	t    *testing.T
	url  string
	raw  *pgxpool.Pool // to look at rows and to move time
	keys []seal.Key
}

func key(id string) seal.Key {
	secret := make([]byte, 32)
	copy(secret, "made-up key "+id)
	return seal.Key{ID: id, Secret: secret}
}

func newWorld(t *testing.T) *world {
	t.Helper()
	db := testdatabase.Postgres(t)
	url := db.PostgresPool().Config().ConnString()
	return &world{t: t, url: url, raw: db.PostgresPool(), keys: []seal.Key{key("one")}}
}

func (w *world) open(holder string, keys ...seal.Key) *sharedstate.Store {
	w.t.Helper()
	if len(keys) == 0 {
		keys = w.keys
	}
	sealer, err := seal.New(&seal.Options{Keys: keys})
	if err != nil {
		w.t.Fatal(err)
	}
	store, err := sharedstate.Open(context.Background(), &sharedstate.Options{URL: w.url, Sealer: sealer, Holder: holder})
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(store.Close)
	return store
}

func (w *world) exec(statement string, arguments ...any) {
	w.t.Helper()
	if _, err := w.raw.Exec(context.Background(), statement, arguments...); err != nil {
		w.t.Fatalf("%s: %v", statement, err)
	}
}

// expire lets the active one's time run out in the database, which the process does not know of.
func (w *world) expire() { w.t.Helper(); w.exec(`UPDATE leadership SET until = clock_timestamp()`) }

func (w *world) active(holder string, keys ...seal.Key) *sharedstate.Store {
	w.t.Helper()
	store := w.open(holder, keys...)
	became, err := store.BecomeActive(context.Background(), holder+":6664", "secret of "+holder)
	if err != nil || !became {
		w.t.Fatalf("%s becomes active: %v, %v", holder, became, err)
	}
	return store
}

func TestOneIsActive(t *testing.T) {
	ctx, w := context.Background(), newWorld(t)
	a := w.active("a")
	b := w.open("b")
	if became, err := b.BecomeActive(ctx, "b:6664", "s"); err != nil || became || b.Active() {
		t.Fatalf("a second one: %v, %v", became, err)
	}
	row, err := b.Leadership(ctx)
	if err != nil || row.Phase != "in use" || row.Epoch != a.Epoch() || row.Address != "a:6664" || row.Secret != "secret of a" || row.Gone >= 0 {
		t.Fatalf("the row: %+v, %v", row, err)
	}
	if err := a.Renew(ctx); err != nil {
		t.Fatal(err)
	}
	if err := a.HandOver(ctx); err != nil {
		t.Fatal(err)
	}
	if a.Active() {
		t.Fatal("active after the hand-over")
	}
	if row, err := b.Leadership(ctx); err != nil || row.Gone < 0 || row.Gone > time.Minute {
		t.Fatalf("after the hand-over: %+v, %v", row, err)
	}
	if became, err := b.BecomeActive(ctx, "b:6664", "s"); err != nil || !became || b.Epoch() <= a.Epoch() {
		t.Fatalf("the next one: %v, %v", became, err)
	}
	// once at most: the first has to end
	w.expire()
	if _, err := a.BecomeActive(ctx, "a:6664", "s"); !errors.Is(err, state.ErrNotActive) {
		t.Fatalf("active a second time: %v", err)
	}
}

func TestStepsDownWithoutTheDatabase(t *testing.T) {
	w := newWorld(t)
	a := w.open("a")
	var passed atomic.Int64
	start := time.Now()
	a.SetClock(func() time.Time { return start.Add(time.Duration(passed.Load())) })
	if became, err := a.BecomeActive(context.Background(), "a", "s"); err != nil || !became {
		t.Fatal(became, err)
	}
	passed.Store(int64(7 * time.Second))
	if !a.Active() {
		t.Fatal("stepped down too early")
	}
	passed.Store(int64(7*time.Second + time.Millisecond))
	if a.Active() {
		t.Fatal("still active 7 s after the last renewal")
	}
	// the clock going back does not bring it back
	passed.Store(0)
	if a.Active() || !errors.Is(a.Write(state.DocumentVault, []byte("{}")), state.ErrNotActive) || !errors.Is(a.Renew(context.Background()), state.ErrNotActive) {
		t.Fatal("active again after it stepped down")
	}
}

func TestRenewalAfterTheTimeRanOut(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.expire()
	if err := a.Renew(context.Background()); !errors.Is(err, state.ErrNotActive) || a.Active() {
		t.Fatalf("renewed a time that ran out: %v", err)
	}
}

func TestTimeIsTheDatabases(t *testing.T) {
	w := newWorld(t)
	a := w.open("a")
	a.SetClock(func() time.Time { return time.Now().Add(-30 * time.Second) })
	if became, err := a.BecomeActive(context.Background(), "a", "s"); err != nil || !became {
		t.Fatal(became, err)
	}
	var database time.Time
	if err := w.raw.QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&database); err != nil {
		t.Fatal(err)
	}
	if difference := a.Now().Sub(database).Abs(); difference > 5*time.Second {
		t.Fatalf("%v away from the database's time", difference)
	}
}

// An expiry that has passed stays passed: a renewal does not put the time back.
func TestTimeNeverGoesBack(t *testing.T) {
	w := newWorld(t)
	a := w.open("a")
	var passed atomic.Int64
	start := time.Now()
	a.SetClock(func() time.Time { return start.Add(time.Duration(passed.Load())) })
	if became, err := a.BecomeActive(context.Background(), "a", "s"); err != nil || !became {
		t.Fatal(became, err)
	}
	passed.Store(int64(5 * time.Second))
	before := a.Now()
	if err := a.Renew(context.Background()); err != nil {
		t.Fatal(err)
	}
	if after := a.Now(); after.Before(before) {
		t.Fatalf("back by %v", before.Sub(after))
	}
}

// Of a renewal that was long under way nobody knows when the database answered: it renews the time
// as the active one, and the clock runs on as before.
func TestSlowRenewalDoesNotSetTheClock(t *testing.T) {
	w := newWorld(t)
	a := w.open("a")
	start := time.Now()
	passed, later, reads := time.Duration(0), time.Duration(0), 0
	a.SetClock(func() time.Time {
		if reads++; reads > 2 {
			return start.Add(later)
		}
		return start.Add(passed)
	})
	if became, err := a.BecomeActive(context.Background(), "a", "s"); err != nil || !became {
		t.Fatal(became, err)
	}
	a.StopSettling()
	first := a.Now()
	// the renewal begins after 5 s and is answered 2 s later
	passed, later, reads = 5*time.Second, 7*time.Second, 0
	// one read asks whether the process is active, one is the beginning
	if err := a.Renew(context.Background()); err != nil {
		t.Fatal(err)
	}
	if moved := a.Now().Sub(first); moved < 6*time.Second {
		t.Fatalf("the clock moved by %v", moved)
	}
	later = 12 * time.Second
	if !a.Active() {
		t.Fatal("the slow renewal did not count")
	}
}

func TestDocuments(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	if _, err := a.Read(state.DocumentVault); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a document that is not there: %v", err)
	}
	const body = `{"made":"up-secret"}`
	if err := a.Write(state.DocumentVault, []byte(body)); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := w.raw.QueryRow(context.Background(), `SELECT body FROM documents WHERE name = 'vault'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored, "v1.one.") || strings.Contains(stored, "up-secret") {
		t.Fatalf("stored as %q", stored)
	}
	w.expire()
	b := w.active("b")
	got, err := b.Read(state.DocumentVault)
	if err != nil || string(got) != body {
		t.Fatalf("Read by the next one = %s, %v", got, err)
	}
	// a sealed document does not open in another's row
	w.exec(`INSERT INTO documents (name, body) SELECT 'fleet', body FROM documents WHERE name = 'vault'`)
	if _, err := b.Read(state.DocumentFleet); !errors.Is(err, seal.ErrInvalid) {
		t.Fatalf("a document moved to another row: %v", err)
	}
}

func TestWokenProcessWritesNoDocument(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	if err := a.Write(state.DocumentVault, []byte("first")); err != nil {
		t.Fatal(err)
	}
	w.expire()
	b := w.active("b")
	if err := b.Write(state.DocumentVault, []byte("second")); err != nil {
		t.Fatal(err)
	}
	if err := a.Write(state.DocumentVault, []byte("stale")); !errors.Is(err, state.ErrNotActive) || a.Active() {
		t.Fatalf("a write by the one that was active: %v", err)
	}
	if got, err := b.Read(state.DocumentVault); err != nil || string(got) != "second" {
		t.Fatalf("Read = %s, %v", got, err)
	}
}

func TestUnknownWriteIsReadAgain(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	if err := a.Write(state.DocumentVault, []byte("old")); err != nil {
		t.Fatal(err)
	}
	a.SetCommit(func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		return errors.New("the answer was lost")
	})
	if err := a.Write(state.DocumentVault, []byte("new")); err == nil {
		t.Fatal("a lost answer is no success")
	}
	if got, err := a.Read(state.DocumentVault); err != nil || string(got) != "new" {
		t.Fatalf("Read after it = %s, %v", got, err)
	}
}

// A process that is stopped inside a write cannot keep the row: the database ends its transaction.
func TestStoppedInsideAWrite(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	inside, release := make(chan struct{}), make(chan struct{})
	a.SetCommit(func(ctx context.Context, tx pgx.Tx) error {
		close(inside)
		<-release
		return tx.Commit(ctx)
	})
	written := make(chan error)
	go func() { written <- a.Write(state.DocumentVault, []byte("late")) }()
	<-inside
	// waits for the stopped transaction, which ends after 3 s
	w.expire()
	close(release)
	if err := <-written; err == nil {
		t.Fatal("the stopped write was committed")
	}
	b := w.active("b")
	if _, err := b.Read(state.DocumentVault); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the stopped write: %v", err)
	}
}
