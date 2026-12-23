package sharedstate_test

import (
	"context"
	"errors"
	"testing"

	"github.com/govengers/auth/seal"

	"github.com/mxcd/vibemon/internal/sharedstate"
	"github.com/mxcd/vibemon/internal/state"
)

func TestRunsAndRequests(t *testing.T) {
	w := newWorld(t)
	a := w.active("a")
	a.StopSettling()
	request := state.Request{ID: "q1", RunID: "run", UserID: "u", AccountKey: "one"}
	if err := a.Dispatch(request, []byte(`{"account":"one"}`)); err != nil {
		t.Fatal(err)
	}
	// moved to another account before the second send
	request.AccountKey = "two"
	if err := a.Dispatch(request, []byte(`{"account":"two"}`)); err != nil {
		t.Fatal(err)
	}
	if err := a.Dispatch(state.Request{ID: "q2", RunID: "run", UserID: "u", AccountKey: "two"}, []byte(`{"account":"two"}`)); err != nil {
		t.Fatal(err)
	}
	if err := a.SaveRuns(map[string][]byte{"gone": []byte("{}")}, nil, []byte(`{"spend":1}`), nil); err != nil {
		t.Fatal(err)
	}
	if err := a.SaveRuns(nil, []string{"gone"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	runs, meter, earlier, err := a.Runs()
	if err != nil || len(runs) != 1 || string(runs["run"]) != `{"account":"two"}` || string(meter) != `{"spend":1}` || len(earlier) != 0 {
		t.Fatalf("Runs = %s, %s, %+v, %v", runs, meter, earlier, err)
	}

	w.expire()
	b := w.active("b")
	_, _, earlier, err = b.Runs()
	if err != nil || len(earlier) != 2 || earlier[0].ID != "q1" || earlier[0].AccountKey != "two" || earlier[0].Result != nil || earlier[0].StartedAt.IsZero() {
		t.Fatalf("earlier = %+v, %v", earlier, err)
	}
	if _, _, _, err := a.Runs(); err != nil && !errors.Is(err, state.ErrNotActive) {
		t.Fatal(err)
	}
	// the one that was active records what its requests used, later if the database is away
	a.SetReach(func(context.Context) error { return errors.New("away") })
	if err := a.Finish("q1", []byte("used")); err != nil || a.Unsettled().Results != 1 {
		t.Fatalf("Finish: %v, %+v", err, a.Unsettled())
	}
	a.SetReach(func(context.Context) error { return nil })
	a.Settle()
	if err := a.Finish("no such request", []byte("x")); err != nil || a.Unsettled().Results != 0 {
		t.Fatalf("Finish: %v, %+v", err, a.Unsettled())
	}
	_, _, earlier, err = b.Runs()
	if err != nil || string(earlier[0].Result) != "used" || earlier[1].Result != nil {
		t.Fatalf("earlier = %+v, %v", earlier, err)
	}
	if err := b.SaveRuns(nil, nil, []byte(`{"spend":2}`), []string{"q1"}); err != nil {
		t.Fatal(err)
	}
	_, meter, earlier, err = b.Runs()
	if err != nil || len(earlier) != 1 || earlier[0].ID != "q2" || string(meter) != `{"spend":2}` {
		t.Fatalf("after it is taken in: %s, %+v, %v", meter, earlier, err)
	}
}

func TestSealKeyChange(t *testing.T) {
	ctx, w := context.Background(), newWorld(t)
	old, next := key("old"), key("next")
	a := w.active("a", old)
	w.signIn(a, account, "first", "token-1")
	w.signIn(a, "idle", "idle", "token-i")
	if err := a.Write(state.DocumentVault, []byte("vault")); err != nil {
		t.Fatal(err)
	}
	if err := a.SaveRuns(map[string][]byte{"run-1": []byte(`{"n":1}`)}, nil, []byte("meter"), nil); err != nil {
		t.Fatal(err)
	}
	call := pause(t, a)
	w.expire()

	// a replica that lacks the key cannot take over
	if _, err := w.open("lacking", next).Inspect(ctx); !errors.Is(err, seal.ErrUnknownKey) {
		t.Fatalf("Inspect without the old key: %v", err)
	}
	b := w.active("b", next, old)
	if retirable, err := b.Reseal(ctx); err != nil || retirable {
		t.Fatalf("while a refresh is open: %v, %v", retirable, err)
	}
	// the pair comes late, sealed with the old key
	if err := call.finish("second", "token-2", nil); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM logins WHERE login LIKE 'v1.old.%'`); n != 1 {
		t.Fatalf("%d logins under the old key", n)
	}
	if retirable, err := b.Reseal(ctx); err != nil || !retirable {
		t.Fatalf("once no refresh is open: %v, %v", retirable, err)
	}
	stored, err := w.open("c", next).Inspect(ctx)
	if err != nil || string(stored.Logins[account]) != "second" || string(stored.Logins["idle"]) != "idle" ||
		string(stored.Documents["vault"]) != "vault" || len(stored.Runs) != 1 || stored.Runs["run-1"] == nil || string(stored.Documents["meter"]) != "meter" {
		t.Fatalf("Inspect with the new key alone: %s, %v", stored, err)
	}
	later(b)
	if got := w.held(b); string(got.Body) != "second" {
		t.Fatalf("held %q", got.Body)
	}
}

func TestOpenNeedsItsOptions(t *testing.T) {
	if _, err := sharedstate.Open(context.Background(), &sharedstate.Options{}); err == nil {
		t.Fatal("opened without options")
	}
}
