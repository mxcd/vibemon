package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/state"
)

// answering is a provider inside the transport: it notes what reaches it and answers the model list
// and the test prompt.
type answering struct {
	calls  []string
	before func(*http.Request)
}

func (a *answering) RoundTrip(r *http.Request) (*http.Response, error) {
	a.calls = append(a.calls, r.Method)
	if a.before != nil {
		a.before(r)
	}
	body := "event: response.completed\ndata: {}\n\n"
	if r.Method == http.MethodGet {
		body = `{"models":[{"slug":"gpt-first"}]}`
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// spreadShared is a server over a shared store with one ChatGPT login whose window ran out.
func spreadShared(t *testing.T) (*server, *memStore, *answering) {
	t.Helper()
	m := sharedStore(t)
	email := "idle@x.io"
	usageAt(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Replace(codexFixtureProBothWindows, "pro@example.com", email, 1))
	})
	token := fakeJWT("t", time.Now().Add(240*time.Hour))
	if _, err := adoptCodexAuth([]byte(`{"tokens":{"access_token":"`+token+`","refresh_token":"rt-1","account_id":"acct"}}`), email); err != nil {
		t.Fatal(err)
	}
	cacheUsage(map[string]Usage{codexKey(email): idleWeek(time.Now())})
	s := newServer(&serverConfig{})
	upstream := &answering{}
	s.runStore, s.next = m, upstream
	return s, m, upstream
}

func usageAt(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	before := codexUsageURL
	codexUsageURL = server.URL
	t.Cleanup(func() { codexUsageURL = before })
}

func TestAPromptGoesOutWithItsTimeStored(t *testing.T) {
	s, m, upstream := spreadShared(t)
	upstream.before = func(*http.Request) {
		var st fleetState
		body, err := m.Read(state.DocumentFleet)
		if err != nil || json.Unmarshal(body, &st) != nil || st.Prompted[codexKey("idle@x.io")].IsZero() {
			t.Errorf("sent before its time was stored: %v %s", err, body)
		}
	}
	s.spreadWindows(context.Background())
	if !slices.Equal(upstream.calls, []string{"GET", "POST"}) {
		t.Fatalf("sent: %v", upstream.calls)
	}
}

func TestNoPromptWithoutAStoredTime(t *testing.T) {
	s, m, upstream := spreadShared(t)
	store = splitLogins{deafStore{m}}
	s.spreadWindows(context.Background())
	if len(upstream.calls) != 0 {
		t.Errorf("sent: %v", upstream.calls)
	}
}

// The plan is stored already, so the prompt's time is the one write that fails.
func TestNoPromptWhenItsTimeDoesNotWrite(t *testing.T) {
	s, m, upstream := spreadShared(t)
	if _, err := updateFleet(func(st *fleetState) {
		st.WindowStart = map[string]time.Time{codexKey("idle@x.io"): time.Now().Add(-time.Hour)}
	}); err != nil {
		t.Fatal(err)
	}
	store = splitLogins{deafStore{m}}
	s.spreadWindows(context.Background())
	if len(upstream.calls) != 0 {
		t.Errorf("sent: %v", upstream.calls)
	}
}

func TestNoPromptOnceStoodDown(t *testing.T) {
	s, m, upstream := spreadShared(t)
	upstream.before = func(*http.Request) { m.stoodDown.Store(true) } // between the model list and the prompt
	s.spreadWindows(context.Background())
	if !slices.Equal(upstream.calls, []string{"GET"}) {
		t.Errorf("sent: %v", upstream.calls)
	}
}

// Neither the poll nor a refresh leaves a process that has stood down, and the login of the refresh
// counts as not used.
func TestNoPollAndNoRefreshOnceStoodDown(t *testing.T) {
	m := sharedStore(t)
	var polls atomic.Int32
	usageAt(t, func(http.ResponseWriter, *http.Request) { polls.Add(1) })
	refreshes := tokenServer(t, http.StatusOK, `{"access_token":"x","refresh_token":"rt-2"}`)
	m.stoodDown.Store(true)

	req, err := http.NewRequest(http.MethodGet, codexUsageURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := doJSON(req, &struct{}{}); !errors.Is(err, state.ErrNotActive) || polls.Load() != 0 {
		t.Errorf("the poll: %v, %d calls", err, polls.Load())
	}
	err = postToken(codexTokenURL, map[string]string{"refresh_token": "rt-1"}, &struct{}{})
	var call *state.CallError
	if !errors.As(judged(err), &call) || !call.Unused || *refreshes != 0 {
		t.Errorf("the refresh: %v, %d calls", err, *refreshes)
	}
}

func TestNoRequestIsSentOnceStoodDown(t *testing.T) {
	m := sharedStore(t)
	upstream := &answering{}
	s := newServer(&serverConfig{})
	s.runStore, s.next = m, upstream
	m.stoodDown.Store(true)
	req := httptest.NewRequest(http.MethodPost, "http://provider.invalid/v1/messages", strings.NewReader("{}"))
	_, err := s.attempt(req, []byte("{}"), true, kindClaude, &Account{}, credential{bearer: "b"})
	if !errors.As(err, new(*unsentError)) || !errors.Is(err, state.ErrNotActive) || len(upstream.calls) != 0 {
		t.Errorf("%v, sent: %v", err, upstream.calls)
	}
}
