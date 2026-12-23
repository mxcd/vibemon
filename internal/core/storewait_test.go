package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/state"
)

// The store refuses these before anything is sent: there is nothing to back off from. It is asked
// again as often as the row is read, and it is no failure of the account.
func TestARefreshTheStoreHoldsBackCountsAsNoFailure(t *testing.T) {
	t.Parallel()
	now := time.Now()
	for _, refusal := range []error{state.ErrAttemptOpen, state.ErrWaiting} {
		var b backoffs
		wrapped := fmt.Errorf("refresh: %w", refusal)
		for range 2 {
			if wait := b.penalise("a", wrapped, now); wait != 5*time.Second {
				t.Errorf("%v: waits %s", refusal, wait)
			}
		}
		if wait := b.penalise("a", errors.New("the provider did not answer"), now); wait != backoffBase {
			t.Errorf("%v: the first failure waits %s", refusal, wait)
		}
		// a wait that runs already is not shortened: a request begun before the failure is refused after it
		if wait := b.penalise("a", wrapped, now.Add(time.Minute)); wait != backoffBase-time.Minute {
			t.Errorf("%v: %s of the failure's wait left", refusal, wait)
		}
		if state, waiting := b.waiting("a", now.Add(time.Minute+storeRetry+time.Second)); !waiting || state.reason != "the provider did not answer" {
			t.Errorf("%v: the failure's wait was cut short: %v %q", refusal, waiting, state.reason)
		}
		// what a real failure earned stays
		b.penalise("a", wrapped, now)
		if wait := b.penalise("a", errors.New("the provider did not answer"), now); wait != 2*backoffBase {
			t.Errorf("%v: the second failure waits %s", refusal, wait)
		}
	}
}

// heldRefresh is a store in which a refresh of the logins is held back.
type heldRefresh struct {
	*memStore
	refusal error
	asked   int // refreshes the store refused
}

func (h *heldRefresh) Refresh(key string, send func([]byte) ([]byte, string, error)) error {
	if h.refusal != nil && key == "u-a@x.io" {
		h.asked++
		return h.refusal
	}
	return h.memStore.Refresh(key, send)
}

func TestARefreshOpenElsewhereBenchesNobody(t *testing.T) {
	for _, refusal := range []error{state.ErrAttemptOpen, state.ErrWaiting} {
		t.Run(refusal.Error(), func(t *testing.T) {
			rejected := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }
			s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"),
				map[string]http.HandlerFunc{"tok-a@x.io": rejected})
			now := time.Now()
			s.now = func() time.Time { return now }
			m := sharedStore(t)
			held := &heldRefresh{memStore: m, refusal: refusal}
			store = splitLogins{held}
			vault := claudeLogins("a@x.io", "b@x.io")
			for key, a := range vault {
				if err := fileClaudeLogin(key, a.OAuth); err != nil {
					t.Fatal(err)
				}
			}
			if err := saveVault(vault); err != nil {
				t.Fatal(err)
			}
			if err := savePrefs(ordered(nil, "a@x.io", "b@x.io")); err != nil {
				t.Fatal(err)
			}
			addRun(s, 1, kindClaude)
			addRun(s, 2, kindClaude)
			addRun(s, 3, kindClaude)
			sent := func(run int) (credentials []string) {
				t.Helper()
				before := len(stub.requests())
				if w := send(s, kindClaude, run); w.Code != http.StatusOK {
					t.Fatalf("run %d: %d %s", run, w.Code, w.Body)
				}
				for _, r := range stub.requests()[before:] {
					credentials = append(credentials, credOf(r))
				}
				return credentials
			}
			// rejected, sent again as it was, then on to the other account
			if got, want := sent(1), []string{"tok-a@x.io", "tok-a@x.io", "tok-b@x.io"}; fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("while the refresh is open: %v, want %v", got, want)
			}
			fleet := readFleet()
			v, err := loadVault()
			if err != nil {
				t.Fatal(err)
			}
			if len(fleet.Bench) != 0 || v["u-a@x.io"].NeedsReauth {
				t.Errorf("benched %v, needs a login %v", fleet.Bench, v["u-a@x.io"].NeedsReauth)
			}
			// 5 s on the store is asked again, for another run too
			now = now.Add(6 * time.Second)
			sent(2)
			if held.asked != 2 {
				t.Errorf("the store was asked %d times", held.asked)
			}
			// the holder stores its pair
			held.refusal = nil
			body, err := json.Marshal(OAuth{AccessToken: "next", RefreshToken: "rt-next", ExpiresAt: now.Add(time.Hour).UnixMilli()})
			if err != nil {
				t.Fatal(err)
			}
			if err := m.FileLogin("u-a@x.io", body, "rt-next"); err != nil {
				t.Fatal(err)
			}
			now = now.Add(6 * time.Second)
			if got := sent(3); fmt.Sprint(got) != fmt.Sprint([]string{"next"}) {
				t.Errorf("5 s after the pair is stored: %v", got)
			}
		})
	}
}
