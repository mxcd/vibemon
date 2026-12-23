package core

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/state"
)

// memStore is a store that is not files: documents and logins in memory.
type memStore struct {
	mu        sync.Mutex
	documents map[string][]byte
	logins    map[string]state.Login
	runs      map[string][]byte
	meter     []byte
	earlier   []state.Request
	finished  map[string][]byte // by request id
	unread    error             // what Login answers, when set
	stoodDown atomic.Bool       // another process is the active one
	failRead  string            // the document whose next Read fails
	failSave  bool              // SaveRuns fails
	lostReply bool              // Dispatch writes and fails
	lostSave  bool              // SaveRuns writes and fails
	noReads   error             // what Read and Login answer, when set
	noRemove  error             // what the next RemoveLogin answers, when set
	noWrites  error             // what Write, FileLogin and RemoveLogin answer, when set
}

func (m *memStore) Active() bool { return !m.stoodDown.Load() }

func (m *memStore) Read(name string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failRead == name {
		m.failRead = ""
		return nil, errors.New("no answer")
	}
	if m.noReads != nil {
		return nil, m.noReads
	}
	body, ok := m.documents[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return slices.Clone(body), nil
}

func (m *memStore) Write(name string, body []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.noWrites != nil {
		return m.noWrites
	}
	m.documents[name] = slices.Clone(body)
	return nil
}

func (m *memStore) Login(key string) (state.Login, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.noReads != nil {
		return state.Login{}, m.noReads
	}
	if m.unread != nil {
		return state.Login{}, m.unread
	}
	login, ok := m.logins[key]
	if !ok {
		return state.Login{}, fs.ErrNotExist
	}
	return login, nil
}

func (m *memStore) FileLogin(key string, body []byte, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.noWrites != nil {
		return m.noWrites
	}
	m.logins[key] = state.Login{Body: slices.Clone(body), Generation: m.logins[key].Generation + 1}
	return nil
}

func (m *memStore) RemoveLogin(key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.noRemove; err != nil {
		m.noRemove = nil
		return err
	}
	if m.noWrites != nil {
		return m.noWrites
	}
	delete(m.logins, key)
	return nil
}

func (m *memStore) Refresh(key string, send func([]byte) ([]byte, string, error)) error {
	login, err := m.Login(key)
	if err != nil {
		return err
	}
	next, refreshToken, err := send(login.Body)
	if err != nil {
		return err
	}
	return m.FileLogin(key, next, refreshToken)
}

func (m *memStore) Runs() (map[string][]byte, []byte, []state.Request, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.runs), m.meter, slices.Clone(m.earlier), nil
}

func (m *memStore) SaveRuns(changed map[string][]byte, gone []string, meter []byte, ended []string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failSave {
		return state.ErrNotActive
	}
	maps.Copy(m.runs, changed)
	for _, id := range gone {
		delete(m.runs, id)
	}
	m.meter = meter
	m.earlier = slices.DeleteFunc(m.earlier, func(r state.Request) bool { return slices.Contains(ended, r.ID) })
	if m.lostSave {
		return errors.New("no answer")
	}
	return nil
}

func (m *memStore) Dispatch(request state.Request, run []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runs[request.RunID] = slices.Clone(run)
	m.earlier = append(slices.DeleteFunc(m.earlier, func(r state.Request) bool { return r.ID == request.ID }), request)
	if m.lostReply {
		return errors.New("no answer")
	}
	return nil
}

func (m *memStore) Finish(id string, result []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finished[id] = slices.Clone(result)
	for i := range m.earlier {
		if m.earlier[i].ID == id {
			m.earlier[i].Result = slices.Clone(result)
		}
	}
	return nil
}

// sharedStore puts a memStore in place of the files, as serve does with the database, and takes every
// directory away: a shared serve writes none.
func sharedStore(t *testing.T) *memStore {
	t.Helper()
	sandbox(t)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o400); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"HOME", "VIBEMON_STATE", "VIBEMON_CODEX_HOMES", "XDG_CONFIG_HOME"} {
		t.Setenv(name, filepath.Join(file, name))
	}
	m := &memStore{documents: map[string][]byte{}, logins: map[string]state.Login{}, runs: map[string][]byte{}, finished: map[string][]byte{}}
	before := store
	store = splitLogins{m}
	t.Cleanup(func() { store = before })
	return m
}

func TestASharedStoreNeedsNoDirectory(t *testing.T) {
	m := sharedStore(t)
	email := "a@x.io"
	usage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Replace(codexFixtureProBothWindows, "pro@example.com", email, 1)))
	}))
	t.Cleanup(usage.Close)
	before := codexUsageURL
	codexUsageURL = usage.URL
	t.Cleanup(func() { codexUsageURL = before })

	old := fakeJWT("old", time.Now().Add(time.Minute))
	raw := []byte(`{"tokens":{"access_token":"` + old + `","refresh_token":"rt-1","account_id":"acct"}}`)
	home, err := adoptCodexAuth(raw, email)
	if err != nil {
		t.Fatalf("filing: %v", err)
	}
	if v, err := loadVault(); err != nil || v[codexKey(email)] == nil || len(m.logins) != 1 {
		t.Fatalf("filed: %v %v, %d logins", err, v, len(m.logins))
	}
	fresh := fakeJWT("new", time.Now().Add(240*time.Hour))
	tokenServer(t, http.StatusOK, `{"access_token":"`+fresh+`","refresh_token":"rt-2"}`)
	if a, err := refreshCodexAuth(home, old, time.Now()); err != nil || a.Tokens.AccessToken != fresh {
		t.Fatalf("refresh: %v", err)
	}
	if err := updatePrefs(func(p *prefs) error { p.AutoSwitch = true; return nil }); err != nil {
		t.Fatalf("preferences: %v", err)
	}
	if _, err := updateFleet(func(st *fleetState) {}); err != nil {
		t.Fatalf("ledger: %v", err)
	}
	unlock, err := vaultLock(true)
	if err != nil {
		t.Fatalf("the vault's lock: %v", err)
	}
	if _, err := vaultLock(false); !errors.Is(err, errVaultBusy) {
		t.Errorf("a held lock: %v", err)
	}
	unlock()
	unlock() // twice does no harm, as with a file

	// A database that does not answer says nothing about the login it holds: nothing is written over it.
	m.unread = errors.New("no answer")
	if _, err := adoptCodexAuth(raw, email); !errors.Is(err, m.unread) {
		t.Errorf("filing over an unread login: %v", err)
	}
}

// A process that is not active cannot save: what it counted and did not save, and what ends
// afterwards, goes into the requests' rows. What a save holds is struck with it.
func TestUsageOfAProcessThatStandsDownGoesIntoTheRows(t *testing.T) {
	m := sharedStore(t)
	prices, err := loadPriceFile("")
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(&serverConfig{prices: prices})
	s.runStore = m
	account := &Account{UUID: "key:k", Email: "k", APIKey: "sk"}
	use := usage{Model: "claude-opus-5-5", Input: 10}
	start := func(id string) *runToken {
		tok := &runToken{Worker: "w", ID: id}
		if s.runs["w"] == nil {
			s.runs["w"] = &run{}
		}
		s.runs["w"].inflight++
		if err := s.dispatch(*tok, account); err != nil {
			t.Fatal(err)
		}
		return tok
	}
	saved, unsaved, late, silent := start("saved"), start("unsaved"), start("late"), start("silent")
	s.recordUsage("w", saved.ID, kindClaude, account, use, true)
	s.leave(saved)
	if err := s.saveRuns(); err != nil {
		t.Fatal(err)
	}
	s.recordUsage("w", unsaved.ID, kindClaude, account, use, true)
	s.leave(unsaved)
	s.relinquish()
	s.recordUsage("w", late.ID, kindClaude, account, usage{}, false)
	s.leave(late)
	s.leave(silent)

	if got := slices.Sorted(maps.Keys(m.finished)); !slices.Equal(got, []string{"late", "silent", "unsaved"}) {
		t.Fatalf("written into the rows: %v", got)
	}
	var result requestResult
	if err := json.Unmarshal(m.finished["unsaved"], &result); err != nil || result.Account != "key:k" || result.Month != month(time.Now()) ||
		len(result.Lines) != 1 || result.Lines[0].Tokens["input"] != 10 || result.Unmetered {
		t.Errorf("the unsaved one: %v %+v", err, result)
	}
	if string(m.finished["late"]) != `{"unmetered":true}` || string(m.finished["silent"]) != `{}` {
		t.Errorf("late %s, silent %s", m.finished["late"], m.finished["silent"])
	}
}

// The next active process keeps an earlier request in flight until it has its usage, and counts one
// that never brings it as unmetered.
func TestEarlierRequestsCountUntilTakenIn(t *testing.T) {
	m := sharedStore(t)
	now := time.Now()
	m.runs["w"] = []byte(`{"userId":"u","apiKeyId":"k","account":"key:k"}`)
	m.runs["l"] = []byte(`{"userId":"u","lease":true}`)
	m.earlier = []state.Request{{ID: "ends", RunID: "w", UserID: "u"}, {ID: "lost", RunID: "l", UserID: "u"}}
	s := newServer(&serverConfig{DrainSeconds: 100})
	s.runStore, s.now = m, func() time.Time { return now }
	if err := s.loadRuns(); err != nil {
		t.Fatal(err)
	}
	if s.runs["w"].inflight != 1 || s.runs["l"].inflight != 1 || s.userInflight["u"] != 0 {
		t.Fatalf("in flight: %d %d, the user's %d", s.runs["w"].inflight, s.runs["l"].inflight, s.userInflight["u"])
	}
	body, err := json.Marshal(requestResult{Account: "key:k", Month: month(now), Lines: []usageTotal{{Model: "m", Billing: "billed",
		Tokens: map[string]int64{"input": 10}, CostMicroUSD: map[string]int64{"input": 7}}}})
	if err != nil {
		t.Fatal(err)
	}
	m.earlier[0].Result = body
	collect := func() {
		t.Helper()
		if err := s.collectEarlier(); err != nil {
			t.Fatal(err)
		}
		if err := s.saveRuns(); err != nil {
			t.Fatal(err)
		}
	}
	collect()
	if r := s.runs["w"]; r.inflight != 0 || s.userInflight["u"] != 0 || len(r.Usage) != 1 || s.spend["key:k"].MicroUSD != 7 {
		t.Errorf("taken in: %+v, the user's %d, spend %+v", r, s.userInflight["u"], s.spend["key:k"])
	}
	if len(m.earlier) != 1 || s.runs["l"].inflight != 1 {
		t.Fatalf("the open one: %v, in flight %d", m.earlier, s.runs["l"].inflight)
	}
	now = now.Add(100*time.Second + earlierGrace + time.Second)
	collect()
	if r := s.runs["l"]; r.inflight != 0 || r.Unmetered != 1 || r.PendingUnmetered != 1 || len(m.earlier) != 0 {
		t.Errorf("given up: %+v, rows %v", r, m.earlier)
	}
}

// deafStore takes no write, as the database of a process that is not active.
type deafStore struct{ *memStore }

func (deafStore) Write(string, []byte) error { return state.ErrNotActive }

// One test prompt an hour and account, and none whose time cannot be written down.
func TestAPromptsTimeIsWrittenBeforeIt(t *testing.T) {
	m := sharedStore(t)
	now := time.Now()
	note := func(at time.Time) (bool, error) { return notePrompt("codex:a@x.io", at) }
	if due, err := note(now); !due || err != nil {
		t.Fatalf("the first: %v %v", due, err)
	}
	if due, err := note(now.Add(promptRetry - time.Second)); due || err != nil {
		t.Errorf("within the retry: %v %v", due, err)
	}
	if due, err := note(now.Add(promptRetry)); !due || err != nil {
		t.Errorf("after it: %v %v", due, err)
	}
	store = deafStore{m}
	if _, err := note(now.Add(3 * promptRetry)); !errors.Is(err, state.ErrNotActive) {
		t.Errorf("a ledger that takes no write: %v", err)
	}
}

// renewedStore renews the login once while the engine is about to have it sent.
type renewedStore struct {
	*memStore
	renewed []byte
}

func (r *renewedStore) Refresh(key string, send func([]byte) ([]byte, string, error)) error {
	if r.renewed != nil {
		if err := r.FileLogin(key, r.renewed, "rt-2"); err != nil {
			return err
		}
		r.renewed = nil
		return state.ErrChanged
	}
	return r.memStore.Refresh(key, send)
}

// A login renewed meanwhile is read again, and its refresh token is not spent once more.
func TestALoginRenewedMeanwhileIsUsed(t *testing.T) {
	m := sharedStore(t)
	claudeRefreshServer(t, http.StatusInternalServerError, `{}`) // nothing is to be sent
	v := Vault{"u": {UUID: "u", Email: "a@x.io", OAuth: OAuth{AccessToken: "A1", RefreshToken: "R1"}}}
	if err := fileClaudeLogin("u", v["u"].OAuth); err != nil {
		t.Fatal(err)
	}
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	renewed, err := json.Marshal(OAuth{AccessToken: "A2", RefreshToken: "R2"})
	if err != nil {
		t.Fatal(err)
	}
	store = splitLogins{&renewedStore{memStore: m, renewed: renewed}}
	if err := refreshLogin(v, v["u"]); err != nil || v["u"].OAuth.AccessToken != "A2" {
		t.Fatalf("renewed meanwhile: %v %+v", err, v["u"].OAuth)
	}
}

// A replica passes every request on until it admits, and again once it retired; what another replica
// passed to it is answered here or not at all. It takes no serve.lock and needs no directory.
func TestASharedServePassesOnUntilItAdmits(t *testing.T) {
	m := sharedStore(t)
	beforeSecrets := secrets
	t.Cleanup(func() { secrets = beforeSecrets })
	t.Setenv("VIBEMON_STATE", "") // a replica has none
	now := time.Now().Add(-time.Hour)
	serve, err := OpenServe(&ServeOptions{Listen: "127.0.0.1:0", Ops: "127.0.0.1:0", Shared: m, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	passed := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	serve.Listen(passed)
	local := httptest.NewServer(serve.Local(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })))
	t.Cleanup(local.Close)
	cut, cutNow := context.WithCancel(context.Background())
	cutNow()
	t.Cleanup(func() { serve.Drain(cut, 0); serve.Exit() })
	status := func(url string) int {
		t.Helper()
		response, err := http.Post(url+"/v1/messages", "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return response.StatusCode
	}
	public := "http://" + serve.PublicAddress
	if got := []int{status(public), status(local.URL)}; !slices.Equal(got, []int{http.StatusTeapot, http.StatusBadGateway}) {
		t.Errorf("before it admits: %v", got)
	}
	if err := serve.Load(); err != nil {
		t.Fatal(err)
	}
	serve.Admit()
	// No credential: the request reached the proxy of this process.
	if got := []int{status(public), status(local.URL)}; !slices.Equal(got, []int{http.StatusUnauthorized, http.StatusUnauthorized}) {
		t.Errorf("admitting: %v", got)
	}
	serve.Retire()
	if got := []int{status(public), status(local.URL)}; !slices.Equal(got, []int{http.StatusTeapot, http.StatusBadGateway}) {
		t.Errorf("retired: %v", got)
	}
	if !serve.server.now().Equal(now) {
		t.Error("the clock is not the store's")
	}
}

// Beside a shared serve the account verbs would work beside the state the replicas use.
func TestAccountVerbsAreRefusedOnAReplica(t *testing.T) {
	t.Setenv("VIBEMON_SEAL_KEYS", "")
	if err := refuseOnReplica("capture"); err != nil {
		t.Errorf("without seal keys: %v", err)
	}
	t.Setenv("VIBEMON_SEAL_KEYS", "one:made-up")
	for _, verb := range []string{"capture", "codex", "remove", "exec", "proxy"} {
		if err := refuseOnReplica(verb); err == nil {
			t.Errorf("%s is not refused", verb)
		}
	}
	if err := refuseOnReplica("version"); err != nil {
		t.Errorf("version: %v", err)
	}
}

// A socket passed on has no end of its own: the drain closes it rather than wait drainSeconds.
func TestADrainClosesThePassedSockets(t *testing.T) {
	m := sharedStore(t)
	beforeSecrets := secrets
	t.Cleanup(func() { secrets = beforeSecrets })
	t.Setenv("VIBEMON_STATE", "")
	serve, err := OpenServe(&ServeOptions{Listen: "127.0.0.1:0", Ops: "127.0.0.1:0", Shared: m})
	if err != nil {
		t.Fatal(err)
	}
	held := make(chan struct{})
	serve.Listen(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(held)
		<-r.Context().Done()
	}))
	t.Cleanup(serve.Exit)
	go func() {
		request, err := http.NewRequest(http.MethodGet, "http://"+serve.PublicAddress+"/api/v1/live", nil)
		if err != nil {
			return
		}
		request.Header.Set("Connection", "Upgrade")
		request.Header.Set("Upgrade", "websocket")
		if response, err := http.DefaultClient.Do(request); err == nil {
			_ = response.Body.Close()
		}
	}()
	<-held
	began := time.Now()
	serve.Drain(context.Background(), 0)
	if took := time.Since(began); took > 30*time.Second || serve.InFlight() != 0 {
		t.Errorf("drained after %s with %d in flight", took, serve.InFlight())
	}
}

// What refreshCodexAuthIf checks under the home's lock must still hold when the login is sent: a
// filing takes the same lock, without files as with them.
func TestAHomeIsLockedWithoutFiles(t *testing.T) {
	sharedStore(t)
	home := codexHome("a@x.io")
	release, err := lockLogin(home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := documentLock("login "+home, false); !errors.Is(err, errVaultBusy) {
		t.Errorf("a locked home: %v", err)
	}
	release()
	unlock, err := documentLock("login "+home, false)
	if err != nil {
		t.Fatalf("a released home: %v", err)
	}
	unlock()
}

// A request of a run is written down while what an earlier one used is not saved yet. A process that
// loses its turn then leaves that usage in the request's row alone, so the next one counts it once,
// and keeps what was saved before.
func TestUsageNotSavedYetIsCountedOnce(t *testing.T) {
	m := sharedStore(t)
	prices, err := loadPriceFile("")
	if err != nil {
		t.Fatal(err)
	}
	account := &Account{UUID: "u", Email: "a@x.io"}
	use := usage{Model: "claude-opus-5-5", Input: 10}
	start := func(s *server, id string) *runToken {
		tok := &runToken{Worker: "w", ID: id}
		if s.runs["w"] == nil {
			s.runs["w"] = &run{Lease: true}
		}
		s.runs["w"].inflight++
		if err := s.dispatch(*tok, account); err != nil {
			t.Fatal(err)
		}
		return tok
	}
	next := func() *server {
		s := newServer(&serverConfig{prices: prices})
		s.runStore = m
		if err := s.loadRuns(); err != nil {
			t.Fatal(err)
		}
		return s
	}
	count := func(s *server, tok *runToken) {
		s.recordUsage("w", tok.ID, kindClaude, account, use, true)
		s.leave(tok)
	}

	first := next()
	count(first, start(first, "saved"))
	if err := first.saveRuns(); err != nil {
		t.Fatal(err)
	}
	// What was saved stays in the run when the next process writes it before its first save.
	second := next()
	unsaved := start(second, "unsaved")
	count(second, unsaved)
	open := start(second, "open")
	second.relinquish()
	count(second, open)

	third := next()
	if err := third.collectEarlier(); err != nil {
		t.Fatal(err)
	}
	r := third.runs["w"]
	if len(r.Usage) != 1 || r.Usage[0].Tokens["input"] != 30 || len(r.Pending) != 1 || r.Pending[0].Tokens["input"] != 30 || r.inflight != 0 {
		t.Errorf("three answers of 10: %+v, pending %+v, in flight %d", r.Usage, r.Pending, r.inflight)
	}
}

// countedRuns is a lease run on a key account, its requests and the processes that take them in.
type countedRuns struct {
	t       *testing.T
	m       *memStore
	prices  *priceTable
	account *Account
}

func newCountedRuns(t *testing.T) *countedRuns {
	t.Helper()
	m := sharedStore(t)
	prices, err := loadPriceFile("")
	if err != nil {
		t.Fatal(err)
	}
	return &countedRuns{t: t, m: m, prices: prices, account: &Account{UUID: "key:k", Email: "k", APIKey: "sk"}}
}

func (c *countedRuns) next() *server {
	c.t.Helper()
	s := newServer(&serverConfig{prices: c.prices})
	s.runStore = c.m
	if err := s.loadRuns(); err != nil {
		c.t.Fatal(err)
	}
	if err := s.collectEarlier(); err != nil {
		c.t.Fatal(err)
	}
	return s
}

func (c *countedRuns) start(s *server, id string) *runToken {
	c.t.Helper()
	tok := &runToken{Worker: "w", ID: id}
	if s.runs["w"] == nil {
		s.runs["w"] = &run{Lease: true}
	}
	s.runs["w"].inflight++
	if err := s.dispatch(*tok, c.account); err != nil {
		c.t.Fatal(err)
	}
	return tok
}

func (c *countedRuns) count(s *server, tok *runToken) {
	s.recordUsage("w", tok.ID, kindClaude, c.account, usage{Model: "claude-opus-5-5", Input: 10}, true)
	s.leave(tok)
}

// counted checks the run's totals, what waits for the database and the key's spend against answers
// answers of 10 input tokens, each of them once.
func (c *countedRuns) counted(s *server, answers int64, pending int64) {
	c.t.Helper()
	r := s.runs["w"]
	if len(r.Usage) != 1 || r.Usage[0].Tokens["input"] != 10*answers || len(r.Pending) != 1 || r.Pending[0].Tokens["input"] != 10*pending || r.inflight != 0 {
		c.t.Errorf("%d answers of 10, %d pending: %+v, pending %+v, in flight %d", answers, pending, r.Usage, r.Pending, r.inflight)
	}
	if got, each := s.spend["key:k"].MicroUSD, r.Usage[0].CostMicroUSD["input"]/answers; got != answers*each || each == 0 {
		c.t.Errorf("the key spent %d, %d answers of %d", got, answers, each)
	}
}

func TestARunNotStoredYetIsCountedOnce(t *testing.T) {
	c := newCountedRuns(t)
	first := c.next()
	c.count(first, c.start(first, "ended"))
	open := c.start(first, "open")
	first.relinquish()
	c.count(first, open)
	c.counted(c.next(), 2, 2)
}

func TestARequestBeforeTheSaveLeavesTheStoredTotals(t *testing.T) {
	c := newCountedRuns(t)
	first := c.next()
	c.count(first, c.start(first, "saved"))
	if err := first.saveRuns(); err != nil {
		t.Fatal(err)
	}
	c.count(first, c.start(first, "ended"))
	open := c.start(first, "open")
	first.relinquish()
	c.count(first, open)
	c.counted(c.next(), 3, 3)
}

// A request is dispatched after a lease batch took the run's pending usage and before the save that
// holds the batch, and the process ends there: the usage is still pending.
func TestARequestBeforeALeaseBatchIsSavedLeavesItInTheRun(t *testing.T) {
	c := newCountedRuns(t)
	first := c.next()
	c.count(first, c.start(first, "saved"))
	if err := first.saveRuns(); err != nil {
		t.Fatal(err)
	}
	first.mu.Lock()
	batch := first.takePendingLocked()
	first.mu.Unlock()
	if len(batch.Usage) != 1 {
		t.Fatalf("taken: %+v", batch)
	}
	open := c.start(first, "open")
	first.relinquish()
	c.count(first, open)
	c.counted(c.next(), 2, 2)
}

// The store takes a save and does not answer. The next request does it again before it writes its
// run, so the totals of before that save are not written back.
func TestASaveWithoutAnAnswerIsDoneAgainBeforeADispatch(t *testing.T) {
	c := newCountedRuns(t)
	first := c.next()
	c.count(first, c.start(first, "saved"))
	c.m.lostSave = true
	if err := first.saveRuns(); err == nil {
		t.Fatal("saved")
	}
	first.runs["w"].inflight++
	if err := first.dispatch(runToken{Worker: "w", ID: "while"}, c.account); !errors.As(err, new(*unsentError)) {
		t.Errorf("dispatched while the save fails: %v", err)
	}
	c.m.lostSave = false
	c.start(first, "open") // and the process ends here
	if r := c.next().runs["w"]; len(r.Usage) != 1 || r.Usage[0].Tokens["input"] != 10 {
		t.Errorf("the usage of the saved request: %+v", r.Usage)
	}
}

// A request that moved and whose second dispatch fails leaves no run behind: the save before it had
// struck the run, and the store may have written it again.
func TestAFailedSecondDispatchCountsAsDispatched(t *testing.T) {
	c := newCountedRuns(t)
	s := c.next()
	tok := c.start(s, "q")
	delete(s.runs, "w") // gone before the first save
	if err := s.saveRuns(); err != nil {
		t.Fatal(err)
	}
	c.m.lostReply = true
	if err := s.dispatch(*tok, c.account); err == nil {
		t.Fatal("dispatched")
	}
	if err := s.saveRuns(); err != nil {
		t.Fatal(err)
	}
	if len(c.m.runs) != 0 {
		t.Errorf("rows left: %v", slices.Sorted(maps.Keys(c.m.runs)))
	}
}

// A run the store has not got is stored as the dispatch sends it: without what is counted.
func TestADispatchCarriesNoTotals(t *testing.T) {
	c := newCountedRuns(t)
	s := c.next()
	lines := []usageTotal{{Model: "m", Billing: "billed", Tokens: map[string]int64{"input": 10}}}
	s.runs["w"] = &run{Lease: true, Usage: lines, Unmetered: 1, Pending: lines, PendingUnmetered: 1}
	c.start(s, "q")
	var stored run
	if err := json.Unmarshal(c.m.runs["w"], &stored); err != nil {
		t.Fatal(err)
	}
	if !stored.Lease || stored.Account != "key:k" || stored.Usage != nil || stored.Unmetered != 0 || stored.Pending != nil || stored.PendingUnmetered != 0 {
		t.Errorf("stored: %s", c.m.runs["w"])
	}
}

// A dispatch the store took and did not answer leaves no row behind: the next save strikes it, and a
// process that stands down before that says that it used nothing.
func TestAFailedDispatchIsStruck(t *testing.T) {
	for _, standsDown := range []bool{false, true} {
		c := newCountedRuns(t)
		s := c.next()
		c.m.lostReply = true
		s.runs["w"] = &run{Lease: true, inflight: 1}
		tok := &runToken{Worker: "w", ID: "q"}
		if err := s.dispatch(*tok, c.account); err == nil {
			t.Fatal("dispatched")
		}
		s.leave(tok)
		if standsDown {
			s.relinquish()
			if got := string(c.m.finished["q"]); got != "{}" {
				t.Errorf("written into the row: %q", got)
			}
			continue
		}
		if err := s.saveRuns(); err != nil {
			t.Fatal(err)
		}
		if len(c.m.earlier) != 0 {
			t.Errorf("rows left: %+v", c.m.earlier)
		}
	}
}
