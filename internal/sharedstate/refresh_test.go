package sharedstate_test

import (
	"context"
	"errors"
	"io/fs"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mxcd/vibemon/internal/sharedstate"
	"github.com/mxcd/vibemon/internal/sharedstate/internal/sqlc"
	"github.com/mxcd/vibemon/internal/state"
)

const account = "made-up@example.com"

func (w *world) signIn(store *sharedstate.Store, key, login, refreshToken string) {
	w.t.Helper()
	if err := store.FileLogin(key, []byte(login), refreshToken); err != nil {
		w.t.Fatal(err)
	}
}

// held is the login as the store answers it.
func (w *world) held(store *sharedstate.Store) state.Login {
	w.t.Helper()
	login, err := store.Login(account)
	if err != nil {
		w.t.Fatal(err)
	}
	return login
}

// answer is a send that brings the next pair.
func answer(next, refreshToken string) func([]byte) ([]byte, string, error) {
	return func([]byte) ([]byte, string, error) { return []byte(next), refreshToken, nil }
}

// never fails the test if the provider is called.
func never(t *testing.T) func([]byte) ([]byte, string, error) {
	return func([]byte) ([]byte, string, error) {
		t.Error("the login was sent")
		return nil, "", errors.New("sent")
	}
}

// paused is a refresh whose call is at the provider and waits there.
type paused struct {
	release chan func() ([]byte, string, error)
	done    chan error
}

func pause(t *testing.T, store *sharedstate.Store) paused {
	t.Helper()
	p := paused{release: make(chan func() ([]byte, string, error)), done: make(chan error, 1)}
	sent := make(chan struct{})
	go func() {
		p.done <- store.Refresh(account, func([]byte) ([]byte, string, error) {
			close(sent)
			return (<-p.release)()
		})
	}()
	select {
	case <-sent:
	case err := <-p.done:
		t.Fatalf("the login was not sent: %v", err)
	}
	return p
}

func (p paused) finish(next, refreshToken string, err error) error {
	p.release <- func() ([]byte, string, error) { return []byte(next), refreshToken, err }
	return <-p.done
}

// later moves a store's clock past the time it holds an open login.
func later(store *sharedstate.Store) {
	store.SetClock(func() time.Time { return time.Now().Add(6 * time.Second) })
}

// count answers a count over the rows.
func (w *world) count(query string, arguments ...any) int {
	w.t.Helper()
	var n int
	if err := w.raw.QueryRow(context.Background(), query, arguments...).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

const openAttempts = `SELECT count(*) FROM logins WHERE attempt IS NOT NULL`

// waitOver ends every wait before a next attempt.
func (w *world) waitOver() { w.t.Helper(); w.exec(`UPDATE logins SET not_before = NULL`) }

func TestRefreshStoresTheNextPair(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	if _, err := a.Login(account); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a login that is not there: %v", err)
	}
	if err := a.Refresh(account, never(t)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refresh of it: %v", err)
	}
	w.signIn(a, account, "first", "token-1")
	first := w.held(a)
	err := a.Refresh(account, func(body []byte) ([]byte, string, error) {
		if string(body) != "first" || w.count(openAttempts) != 1 {
			t.Errorf("sent %q, not written down first", body)
		}
		return []byte("second"), "token-2", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	second := w.held(a)
	if string(second.Body) != "second" || second.Generation == first.Generation || second.Open || second.Rejected || w.count(openAttempts) != 0 {
		t.Fatalf("after it: %+v", second)
	}
	if err := a.FileLogin("another", []byte("x"), "token-1"); !errors.Is(err, state.ErrSpent) {
		t.Fatalf("the used token: %v", err)
	}
	if u := a.Unsettled(); u != (sharedstate.Unsettled{}) {
		t.Fatalf("unsettled: %+v", u)
	}
}

func TestRefreshWithoutANewRefreshToken(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.signIn(a, account, "first", "token-1")
	for _, next := range []string{"second", "third"} {
		if err := a.Refresh(account, answer(next, "")); err != nil {
			t.Fatal(err)
		}
		if got := w.held(a); string(got.Body) != next {
			t.Fatalf("held %q", got.Body)
		}
	}
	// still the account's own, not spent
	if err := a.FileLogin(account, []byte("third"), "token-1"); err != nil {
		t.Fatalf("the token that stayed: %v", err)
	}
}

// A process is stopped while its call is at the provider, and another one takes over.
func TestAttemptStaysClosedToOthers(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.signIn(a, account, "first", "token-1")
	call := pause(t, a)
	w.expire()
	b := w.active("b")
	if got := w.held(b); !got.Open || string(got.Body) != "first" {
		t.Fatalf("the next one sees: %+v", got)
	}
	if err := b.Refresh(account, never(t)); !errors.Is(err, state.ErrAttemptOpen) {
		t.Fatalf("a second attempt: %v", err)
	}
	// however much time passes
	w.exec(`UPDATE logins SET attempt_at = now() - interval '1 day'`)
	if err := b.Refresh(account, never(t)); !errors.Is(err, state.ErrAttemptOpen) {
		t.Fatalf("a second attempt a day later: %v", err)
	}
	// signing in with the login that is under way changes nothing
	if err := b.FileLogin(account, []byte("first"), "token-1"); !errors.Is(err, state.ErrAttemptOpen) {
		t.Fatalf("the same login again: %v", err)
	}

	// the pair is stored by the one that was active, and the next one gets it
	w.held(b)
	if err := call.finish("second", "token-2", nil); err != nil {
		t.Fatalf("the paused refresh: %v", err)
	}
	if got := w.held(b); !got.Open {
		t.Fatalf("read again within 5 s: %+v", got)
	}
	later(b)
	if got := w.held(b); got.Open || string(got.Body) != "second" {
		t.Fatalf("the next one after 5 s: %+v", got)
	}
}

// The process is not the active one any more when its attempt is written: nothing is sent.
func TestBeginWithUnknownCommit(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	a.StopSettling()
	w.signIn(a, account, "first", "token-1")
	a.SetCommit(func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		return errors.New("the answer was lost")
	})
	if err := a.Refresh(account, never(t)); err == nil {
		t.Fatal("a lost answer is no success")
	}
	if w.count(openAttempts) != 1 || a.Unsettled().Attempts != 1 {
		t.Fatalf("open %d, %+v", w.count(openAttempts), a.Unsettled())
	}
	a.Settle()
	if w.count(openAttempts) != 0 || a.Unsettled() != (sharedstate.Unsettled{}) {
		t.Fatalf("after it is settled: open %d, %+v", w.count(openAttempts), a.Unsettled())
	}
}

// A commit that did not happen leaves nothing to close and nothing sent.
func TestBeginThatDidNotCommit(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.signIn(a, account, "first", "token-1")
	a.SetCommit(func(context.Context, pgx.Tx) error { return errors.New("the connection broke") })
	if err := a.Refresh(account, never(t)); err == nil {
		t.Fatal("no commit, no success")
	}
	a.Settle()
	if w.count(openAttempts) != 0 || a.Unsettled() != (sharedstate.Unsettled{}) {
		t.Fatalf("open %d, %+v", w.count(openAttempts), a.Unsettled())
	}
}

func TestPairStoredWhenTheDatabaseIsBack(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	a.StopSettling()
	w.signIn(a, account, "first", "token-1")
	away := errors.New("the database is away")
	a.SetReach(func(context.Context) error { return away })
	if err := a.Refresh(account, answer("second", "token-2")); err != nil {
		t.Fatalf("the pair is there, stored or not: %v", err)
	}
	if got := w.held(a); string(got.Body) != "second" || got.Open {
		t.Fatalf("held while it is not stored: %+v", got)
	}
	a.Settle()
	if a.Unsettled().Pairs != 1 {
		t.Fatalf("%+v", a.Unsettled())
	}
	if err := a.Refresh(account, never(t)); !errors.Is(err, state.ErrAttemptOpen) {
		t.Fatalf("a refresh of a pair that is not stored: %v", err)
	}
	if got := w.held(a); string(got.Body) != "second" {
		t.Fatalf("the pair is gone from view: %+v", got)
	}
	// also after the process stopped being active
	w.expire()
	b := w.active("b")
	a.StepDown()
	a.SetReach(func(context.Context) error { return nil })
	a.Settle()
	if a.Unsettled() != (sharedstate.Unsettled{}) {
		t.Fatalf("%+v", a.Unsettled())
	}
	if got := w.held(b); string(got.Body) != "second" || got.Open {
		t.Fatalf("the next one: %+v", got)
	}
}

// While a refresh is at the provider, the login is removed and signed in again.
func TestRemovedAndAddedAgainDuringARefresh(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.signIn(a, account, "first", "token-1")
	call := pause(t, a)
	w.expire()
	b := w.active("b")
	if err := b.RemoveLogin(account); err != nil {
		t.Fatal(err)
	}
	if err := b.RemoveLogin(account); err != nil {
		t.Fatalf("removing no login: %v", err)
	}
	// the old copy cannot come back while a call with it may be under way, under no name
	for _, key := range []string{account, "another"} {
		if err := b.FileLogin(key, []byte("first"), "token-1"); !errors.Is(err, state.ErrSpent) {
			t.Fatalf("the removed login as %s: %v", key, err)
		}
	}
	w.signIn(b, account, "new sign-in", "token-9")
	if err := call.finish("second", "token-2", nil); err != nil {
		t.Fatal(err)
	}
	if got := w.held(b); string(got.Body) != "new sign-in" || got.Open || got.Rejected {
		t.Fatalf("the late pair took the new login's place: %+v", got)
	}
	if a.Unsettled() != (sharedstate.Unsettled{}) {
		t.Fatalf("%+v", a.Unsettled())
	}
}

// A pair that comes late and cannot be stored is not handed out over the login filed meanwhile.
func TestLatePairDoesNotReplaceANewLogin(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	a.StopSettling()
	w.signIn(a, account, "first", "token-1")
	away := errors.New("the database is away")
	if err := a.Refresh(account, func([]byte) ([]byte, string, error) {
		if err := a.RemoveLogin(account); err != nil {
			t.Error(err)
		}
		w.signIn(a, account, "new sign-in", "token-9")
		w.held(a)
		a.SetReach(func(context.Context) error { return away })
		return []byte("second"), "token-2", nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := w.held(a); string(got.Body) != "new sign-in" {
		t.Fatalf("the late pair took the new login's place: %+v", got)
	}
}

// thenRuns is a connection after whose first read something else commits.
type thenRuns struct {
	sqlc.DBTX
	then func()
}

func (t *thenRuns) QueryRow(ctx context.Context, statement string, arguments ...any) pgx.Row {
	return thenRow{Row: t.DBTX.QueryRow(ctx, statement, arguments...), then: t.then}
}

type thenRow struct {
	pgx.Row
	then func()
}

func (r thenRow) Scan(into ...any) error {
	defer r.then()
	return r.Row.Scan(into...)
}

// A token that is rotated while a sign-in asks about it is refused all the same.
func TestRotationWhileATokenIsAskedAbout(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.signIn(a, account, "first", "token-1")
	rotate := sync.OnceFunc(func() {
		if err := a.Refresh(account, answer("second", "token-2")); err != nil {
			t.Error(err)
		}
	})
	err := sharedstate.RefuseUsed(context.Background(), &thenRuns{DBTX: w.raw, then: rotate}, "another", "token-1")
	var held *state.HeldError
	if !errors.Is(err, state.ErrSpent) && !errors.As(err, &held) {
		t.Fatalf("the token in use was let through: %v", err)
	}
}

// A sign-in ends an attempt and a wait, and what the old holder brings finds another generation.
func TestSignInDuringARefresh(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.signIn(a, account, "first", "token-1")
	call := pause(t, a)
	w.signIn(a, account, "new sign-in", "token-9")
	if err := call.finish("", "", state.ErrRefused); !errors.Is(err, state.ErrRefused) {
		t.Fatal(err)
	}
	if got := w.held(a); string(got.Body) != "new sign-in" || got.Rejected {
		t.Fatalf("a late refusal marked the new login: %+v", got)
	}
}

func TestSameAndForeignLogins(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.signIn(a, account, "first", "token-1")
	first := w.held(a)
	w.signIn(a, account, "first", "token-1")
	if got := w.held(a); got.Generation != first.Generation {
		t.Fatal("the same login made a new generation")
	}
	var held *state.HeldError
	if err := a.FileLogin("changed-address@example.com", []byte("first"), "token-1"); !errors.As(err, &held) || held.AccountKey != account {
		t.Fatalf("the login of another account: %v", err)
	}
	// removed at rest, the same login may come back
	if err := a.RemoveLogin(account); err != nil {
		t.Fatal(err)
	}
	w.signIn(a, account, "first", "token-1")
}

func TestRefusedLogin(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.signIn(a, account, "first", "token-1")
	if err := a.Refresh(account, func([]byte) ([]byte, string, error) { return nil, "", state.ErrRefused }); !errors.Is(err, state.ErrRefused) {
		t.Fatal(err)
	}
	if got := w.held(a); !got.Rejected || got.Open {
		t.Fatalf("after the refusal: %+v", got)
	}
	if err := a.Refresh(account, never(t)); !errors.Is(err, state.ErrRejected) {
		t.Fatalf("a refused login: %v", err)
	}
	if err := a.FileLogin(account, []byte("first"), "token-1"); !errors.Is(err, state.ErrRejected) {
		t.Fatalf("signing in with the refused one: %v", err)
	}
	w.signIn(a, account, "new sign-in", "token-9")
	if got := w.held(a); got.Rejected {
		t.Fatalf("after the new sign-in: %+v", got)
	}
}

func TestProviderFaultDoesNotSignOut(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.signIn(a, account, "first", "token-1")
	fault := errors.New("HTTP 502")
	if err := a.Refresh(account, func([]byte) ([]byte, string, error) { return nil, "", fault }); !errors.Is(err, fault) {
		t.Fatal(err)
	}
	if got := w.held(a); got.Rejected || got.Open {
		t.Fatalf("after the fault: %+v", got)
	}
	if err := a.Refresh(account, never(t)); !errors.Is(err, state.ErrWaiting) {
		t.Fatalf("the next call at once: %v", err)
	}
	w.expire()
	b := w.active("b")
	if err := b.Refresh(account, never(t)); !errors.Is(err, state.ErrWaiting) {
		t.Fatalf("the next call of a new process: %v", err)
	}
	if seconds := w.count(`SELECT extract(epoch FROM not_before - clock_timestamp())::int FROM logins`); seconds < 50 || seconds > 60 {
		t.Fatalf("waits %d s", seconds)
	}
	w.waitOver()
	// a call that is known not to have used the login waits as long as the caller says
	unused := &state.CallError{Err: errors.New("429"), Unused: true}
	if err := b.Refresh(account, func([]byte) ([]byte, string, error) { return nil, "", unused }); !errors.Is(err, unused) {
		t.Fatal(err)
	}
	if err := b.Refresh(account, answer("second", "token-2")); err != nil {
		t.Fatalf("after an unused one: %v", err)
	}
}

func TestAPairThatCannotBeStoredEndsTheAttempt(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.signIn(a, account, "first", "token-1")
	w.signIn(a, "another", "another", "token-2")
	if err := a.Refresh(account, answer("second", "token-2")); err != nil {
		t.Fatal(err)
	}
	if got := w.held(a); string(got.Body) != "first" || w.count(openAttempts) != 0 || a.Unsettled() != (sharedstate.Unsettled{}) {
		t.Fatalf("held %q, open %d, %+v", got.Body, w.count(openAttempts), a.Unsettled())
	}
	w.waitOver()
	if err := a.Refresh(account, answer("", "")); err == nil {
		t.Fatal("no login is no success")
	}
	if err := a.Refresh(account, never(t)); !errors.Is(err, state.ErrWaiting) {
		t.Fatalf("after a call that brought no login: %v", err)
	}
}

func TestStaleLoginIsReadAgain(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.signIn(a, account, "first", "token-1")
	w.held(a)
	// another process stored a newer pair, which this one has not seen
	w.exec(`UPDATE logins SET generation = nextval('login_generation')`)
	if err := a.Refresh(account, never(t)); !errors.Is(err, state.ErrChanged) {
		t.Fatalf("a refresh of an older generation: %v", err)
	}
	if err := a.Refresh(account, answer("second", "token-2")); err != nil {
		t.Fatalf("read again: %v", err)
	}
}

// Nothing is sent and nothing written by a process that was active and does not know it is not.
func TestWokenProcessSendsNothing(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.signIn(a, account, "first", "token-1")
	w.held(a)
	w.expire()
	w.active("b")
	if err := a.Refresh(account, never(t)); !errors.Is(err, state.ErrNotActive) {
		t.Fatalf("refresh: %v", err)
	}
	for name, write := range map[string]func() error{
		"sign in": func() error { return a.FileLogin("other", []byte("x"), "token-x") },
		"remove":  func() error { return a.RemoveLogin(account) },
		"save":    func() error { return a.SaveRuns(map[string][]byte{"r": []byte("{}")}, nil, []byte("{}"), nil) },
		"dispatch": func() error {
			return a.Dispatch(state.Request{ID: "q", RunID: "r", UserID: "u", AccountKey: account}, []byte("{}"))
		},
		"write": func() error { return a.Write(state.DocumentFleet, []byte("{}")) },
	} {
		if err := write(); !errors.Is(err, state.ErrNotActive) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := w.count(`SELECT (SELECT count(*) FROM logins) + (SELECT count(*) FROM runs) + (SELECT count(*) FROM requests) + (SELECT count(*) FROM documents)`); n != 1 {
		t.Fatalf("%d rows", n)
	}
}

// The same for a request before its first send, on a process that still believes it is active.
func TestWokenProcessDispatchesNothing(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.expire()
	err := a.Dispatch(state.Request{ID: "q", RunID: "r", UserID: "u", AccountKey: account}, []byte("{}"))
	if !errors.Is(err, state.ErrNotActive) || a.Active() {
		t.Fatalf("%v", err)
	}
	if n := w.count(`SELECT (SELECT count(*) FROM runs) + (SELECT count(*) FROM requests)`); n != 0 {
		t.Fatalf("%d rows", n)
	}
}

// An empty refresh token is no credential: such logins exist side by side and are never refreshed.
func TestLoginsWithoutARefreshToken(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	w.signIn(a, account, "first", "")
	w.signIn(a, "u-other", "other", "")
	generation := w.held(a).Generation
	w.signIn(a, account, "first", "")
	if got := w.held(a); got.Generation != generation {
		t.Fatalf("the same login again changed something: %d, want %d", got.Generation, generation)
	}
	w.signIn(a, account, "second", "")
	if got := w.held(a); string(got.Body) != "second" || got.Generation == generation {
		t.Fatalf("a new sign-in: %q, %d", got.Body, got.Generation)
	}
	err := a.Refresh(account, func([]byte) ([]byte, string, error) {
		t.Error("sent a login that has no refresh token")
		return nil, "", errors.New("sent")
	})
	if !errors.Is(err, state.ErrRejected) {
		t.Fatalf("a refresh: %v", err)
	}
	if n := w.count(`SELECT count(*) FROM logins WHERE attempt IS NOT NULL`); n != 0 {
		t.Fatalf("%d attempts opened", n)
	}
	// One with a token takes its place, and gives it up again.
	w.signIn(a, account, "with", "made-up token")
	w.signIn(a, account, "without", "")
	if err := a.FileLogin("u-other", []byte("with"), "made-up token"); !errors.Is(err, state.ErrSpent) {
		t.Fatalf("the replaced token: %v", err)
	}
	// Removed while it waits, as an imported login does.
	w.exec(`UPDATE logins SET not_before = clock_timestamp() + interval '1 minute'`)
	if err := a.RemoveLogin(account); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Login(account); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
}
