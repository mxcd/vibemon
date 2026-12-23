package core

import (
	"testing"

	"github.com/mxcd/vibemon/internal/state"
)

// Requests an earlier active process sent stay in flight until they are taken in, and hold no bound:
// a client whose streams were cut sends again at once.
func TestEarlierRequestsHoldNoBound(t *testing.T) {
	m := sharedStore(t)
	m.runs["w"] = []byte(`{"userId":"u","apiKeyId":"k"}`)
	m.runs["l"] = []byte(`{"userId":"u","lease":true}`)
	for _, id := range []string{"w1", "w2", "w3", "l1", "l2"} {
		m.earlier = append(m.earlier, state.Request{ID: id, RunID: id[:1], UserID: "u"})
	}
	s := newServer(&serverConfig{UserInflight: 3, RunInflight: 2, KeyRuns: 5, DrainSeconds: 100})
	s.runStore = m
	if err := s.loadRuns(); err != nil {
		t.Fatal(err)
	}
	var own []*runToken
	key := func(worker, want string) {
		t.Helper()
		tok := &runToken{Worker: worker}
		if got := s.enterAs(tok, "u", "k"); got != want {
			t.Errorf("a key's request of %s: %q, want %q", worker, got, want)
		} else if got == "" {
			own = append(own, tok)
		}
	}
	lease := func(want string) {
		t.Helper()
		tok := &runToken{Worker: "l"}
		if got := s.enterLease(tok, "u"); got != want {
			t.Errorf("a lease's request: %q, want %q", got, want)
		} else if got == "" {
			own = append(own, tok)
		}
	}
	key("w", "")
	key("w", "")
	key("w", "run-busy")
	key("x", "")
	key("x", "user-busy")
	lease("")
	lease("")
	lease("run-busy")

	for _, tok := range own {
		s.leave(tok)
	}
	if held, _ := (&Serve{server: s}).HeldLeaseUsage([]string{"l"}); held["l"].InFlight != 2 {
		t.Errorf("the lease with two earlier requests open shows %d in flight", held["l"].InFlight)
	}
	lease("") // one of each is under way while the earlier ones are taken in
	key("x", "")
	for _, request := range m.earlier {
		if err := m.Finish(request.ID, []byte("{}")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.collectEarlier(); err != nil {
		t.Fatal(err)
	}
	if s.userInflight["u"] != 1 {
		t.Errorf("after the take-in the user has %d in flight, want the one of their own", s.userInflight["u"])
	}
	for _, tok := range own[len(own)-2:] {
		s.leave(tok)
	}
	for worker, r := range s.runs {
		if r.inflight != 0 || r.earlier != 0 {
			t.Errorf("%s: %d in flight, %d of them earlier", worker, r.inflight, r.earlier)
		}
	}
	if len(s.userInflight) != 0 {
		t.Errorf("the users': %v", s.userInflight)
	}
}
