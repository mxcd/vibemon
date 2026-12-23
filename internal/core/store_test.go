package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/state"
)

// spyStore is the file store that notes what the engine asks of it, and may answer a refresh itself.
type spyStore struct {
	fileStore
	calls   []string
	rotated []string
	judged  []bool // rejected, by state.Judge, for every failed send
	refuse  error
}

func (s *spyStore) FileLogin(key string, body []byte, refreshToken string) error {
	s.calls = append(s.calls, "file "+key+" "+refreshToken)
	return s.fileStore.FileLogin(key, body, refreshToken)
}

func (s *spyStore) RemoveLogin(key string) error {
	s.calls = append(s.calls, "remove "+key)
	return s.fileStore.RemoveLogin(key)
}

func (s *spyStore) Refresh(key string, send func([]byte) ([]byte, string, error)) error {
	s.calls = append(s.calls, "refresh "+key)
	if s.refuse != nil {
		return s.refuse
	}
	return s.fileStore.Refresh(key, func(body []byte) ([]byte, string, error) {
		next, rotated, err := send(body)
		if err != nil {
			rejected, _ := state.Judge(err)
			s.judged = append(s.judged, rejected)
		}
		s.rotated = append(s.rotated, rotated)
		return next, rotated, err
	})
}

// spy puts a spyStore in place of the files for one test.
func spy(t *testing.T) *spyStore {
	t.Helper()
	s := &spyStore{}
	before := store
	store = s
	t.Cleanup(func() { store = before })
	return s
}

func claudeRefreshServer(t *testing.T, status int, body string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}))
	before := tokenURL
	tokenURL = srv.URL
	t.Cleanup(func() { tokenURL = before; srv.Close() })
}

func TestAClaudeRefreshGoesThroughTheStore(t *testing.T) {
	for name, c := range map[string]struct {
		status           int
		answer           string
		rotated, refresh string
		dead             bool
	}{
		"a new refresh token": {200, `{"access_token":"A2","refresh_token":"R2","expires_in":3600}`, "R2", "R2", false},
		"none sent":           {200, `{"access_token":"A2","expires_in":3600}`, "", "R1", false},
		"refused":             {401, `{}`, "", "R1", true},
		"a fault":             {500, `{}`, "", "R1", false},
	} {
		t.Run(name, func(t *testing.T) {
			sandbox(t)
			s := spy(t)
			claudeRefreshServer(t, c.status, c.answer)
			v := Vault{"u": {UUID: "u", Email: "a@x.io", OAuth: OAuth{AccessToken: "A1", RefreshToken: "R1"}}}
			if err := saveVault(v); err != nil {
				t.Fatal(err)
			}
			err := refreshLogin(v, v["u"])
			if (err != nil) != (c.status != 200) {
				t.Fatalf("refresh: %v", err)
			}
			held, err := loadVault()
			if err != nil {
				t.Fatal(err)
			}
			if held["u"].OAuth.RefreshToken != c.refresh || held["u"].NeedsReauth != c.dead {
				t.Errorf("stored: %+v", held["u"])
			}
			if !slices.Equal(s.calls, []string{"refresh u"}) || !slices.Equal(s.rotated, []string{c.rotated}) {
				t.Errorf("calls %v, rotated %q", s.calls, s.rotated)
			}
			if c.status != 200 && !slices.Equal(s.judged, []bool{c.dead}) {
				t.Errorf("judged %v", s.judged)
			}
		})
	}
}

// A store that holds the login as refused answers without sending: the account needs a new one.
func TestARefreshTheStoreRefusesAsRejected(t *testing.T) {
	sandbox(t)
	s := spy(t)
	s.refuse = state.ErrRejected
	v := Vault{"u": {UUID: "u", Email: "a@x.io", OAuth: OAuth{AccessToken: "A1", RefreshToken: "R1"}}}
	if err := refreshLogin(v, v["u"]); !errors.Is(err, errNeedsReauth) {
		t.Fatalf("refresh: %v", err)
	}
	if !v["u"].NeedsReauth {
		t.Error("the account is not flagged")
	}
}

func TestAPooledCodexLoginGoesThroughTheStore(t *testing.T) {
	sandbox(t)
	s := spy(t)
	codexHomes(t)
	now := time.Now()
	home := codexHome("a@x.io")
	stale := fakeJWT("old", now.Add(time.Minute))
	writeCodexAuth(t, home, stale)
	fresh := fakeJWT("new", now.Add(240*time.Hour))
	calls := tokenServer(t, http.StatusOK, `{"access_token":"`+fresh+`","refresh_token":"rt-2"}`)

	if a, err := refreshCodexAuth(home, stale, now); err != nil || a.Tokens.AccessToken != fresh {
		t.Fatalf("refresh: %v %+v", err, a.Tokens)
	}
	// Who comes with the token that is gone gets the one in its place: nothing is sent.
	if a, err := refreshCodexAuth(home, stale, now); err != nil || a.Tokens.AccessToken != fresh || *calls != 1 {
		t.Fatalf("a second refresh: %v, %d calls", err, *calls)
	}
	if err := dropCodexLogin("a@x.io"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "auth.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("auth.json is still there: %v", err)
	}
	want := []string{"refresh codex:a@x.io", "refresh codex:a@x.io", "remove codex:a@x.io"}
	if !slices.Equal(s.calls, want) || !slices.Equal(s.rotated, []string{"rt-2", ""}) {
		t.Errorf("calls %v, rotated %q", s.calls, s.rotated)
	}
}

func TestAClaudeLoginIsFiledAndRemovedThroughTheStore(t *testing.T) {
	sandbox(t)
	s := spy(t)
	p := Profile{}
	p.Account.UUID, p.Account.Email = "u", "a@x.io"
	if _, err := fileLogin(p, OAuth{AccessToken: "A1", RefreshToken: "R1"}, "", nil); err != nil {
		t.Fatal(err)
	}
	v, err := loadVault()
	if err != nil {
		t.Fatal(err)
	}
	if err := forget(v, "u"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"file u R1", "remove u"}; !slices.Equal(s.calls, want) {
		t.Errorf("calls %v", s.calls)
	}
}

// savingStore notes each save of the run table.
type savingStore struct {
	fileStore
	changed, gone [][]string
}

func (s *savingStore) SaveRuns(changed map[string][]byte, gone []string, meter []byte, ended []string) error {
	s.changed, s.gone = append(s.changed, slices.Sorted(maps.Keys(changed))), append(s.gone, gone)
	return s.fileStore.SaveRuns(changed, gone, meter, ended)
}

// A store that writes each run for itself is handed those that changed and those that are gone.
func TestASaveNamesWhatChangedAndWhatIsGone(t *testing.T) {
	sandbox(t)
	saved := &savingStore{}
	s := newServer(&serverConfig{})
	s.runStore = saved
	s.runs["a"], s.runs["b"] = &run{Account: "x"}, &run{Account: "y"}
	save := func() {
		t.Helper()
		s.dirty = true
		if err := s.saveRuns(); err != nil {
			t.Fatal(err)
		}
	}
	save()
	s.runs["a"].Account = "z"
	delete(s.runs, "b")
	save()
	if got := fmt.Sprint(saved.changed, saved.gone); got != "[[a b] [a]] [[] [b]]" {
		t.Errorf("changed and gone: %s", got)
	}
	raw, err := os.ReadFile(runsPath())
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]map[string]any
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file["runs"]) != 1 || !strings.Contains(string(raw), `"account":"z"`) {
		t.Errorf("runs.json: %s", raw)
	}
}

// dispatchStore takes or refuses the requests written down and notes what a save strikes.
type dispatchStore struct {
	fileStore
	refuse error
	sent   []state.Request
	runs   []string
	ended  []string
}

func (s *dispatchStore) Dispatch(request state.Request, body []byte) error {
	s.sent, s.runs = append(s.sent, request), append(s.runs, string(body))
	return s.refuse
}

func (s *dispatchStore) SaveRuns(changed map[string][]byte, gone []string, meter []byte, ended []string) error {
	s.ended = append(s.ended, ended...)
	return s.fileStore.SaveRuns(changed, gone, meter, ended)
}

// A request is written down with its account before it goes out, struck once it ended, and not sent
// when the store does not take it.
func TestARequestIsWrittenDownBeforeItIsSent(t *testing.T) {
	sandbox(t)
	d := &dispatchStore{}
	s := newServer(&serverConfig{})
	s.runStore = d
	tok := runToken{Worker: "w", ID: "r1"}
	s.runs["w"] = &run{UserID: "user", inflight: 1}
	if err := s.dispatch(tok, &Account{UUID: "acct"}); err != nil {
		t.Fatal(err)
	}
	s.leave(&tok)
	if err := s.saveRuns(); err != nil {
		t.Fatal(err)
	}
	if len(d.sent) != 1 || d.sent[0].AccountKey != "acct" || d.sent[0].RunID != "w" || !strings.Contains(d.runs[0], `"account":"acct"`) {
		t.Errorf("written down: %+v %v", d.sent, d.runs)
	}
	if !slices.Equal(d.ended, []string{"r1"}) || len(s.ended) != 0 {
		t.Errorf("struck: %v, left %v", d.ended, s.ended)
	}
	d.refuse = state.ErrNotActive
	err := s.dispatch(runToken{Worker: "w", ID: "r2"}, &Account{UUID: "acct"})
	if !errors.As(err, new(*unsentError)) || !errors.Is(err, state.ErrNotActive) || s.sent["r2"] {
		t.Errorf("refused: %v", err)
	}
}

// stallingStore holds a save until it is let go.
type stallingStore struct {
	dispatchStore
	saving, release chan struct{}
	gone            []string
}

func (s *stallingStore) SaveRuns(changed map[string][]byte, gone []string, meter []byte, ended []string) error {
	s.saving <- struct{}{}
	<-s.release
	s.gone = append(s.gone, gone...)
	return s.dispatchStore.SaveRuns(changed, gone, meter, ended)
}

// A dispatch waits for a save under way: the save's older account must not land on top of it. What a
// dispatch wrote is struck by the next save when the run is gone by then.
func TestADispatchAndASaveDoNotCross(t *testing.T) {
	sandbox(t)
	d := &stallingStore{saving: make(chan struct{}), release: make(chan struct{})}
	s := newServer(&serverConfig{})
	s.runStore = d
	s.runs["w"], s.dirty = &run{Account: "old"}, true
	saved, sent := make(chan error, 1), make(chan error, 1)
	go func() { saved <- s.saveRuns() }()
	<-d.saving
	go func() { sent <- s.dispatch(runToken{Worker: "w", ID: "r"}, &Account{UUID: "new"}) }()
	select {
	case err := <-sent:
		t.Fatalf("a dispatch passed a save under way: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	d.release <- struct{}{}
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	delete(s.runs, "w")
	s.mu.Unlock()
	go func() { saved <- s.saveRuns() }()
	<-d.saving
	d.release <- struct{}{}
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.gone, []string{"w"}) {
		t.Errorf("gone: %v", d.gone)
	}
}
