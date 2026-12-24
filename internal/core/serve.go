package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/state"
)

// vibemon serve: the hosted service sessions reach with a user's API key or a lease token instead of
// a login (docs/plan/impl/server-mode.md, docs/plan/impl/lease-tokens.md). One public listener for
// both harnesses, one ops listener for health and metrics.

// --- configuration -------------------------------------------------------------

type serverConfig struct {
	Listen         string `json:"listen"`
	Ops            string `json:"ops"`
	RunsPerAccount int    `json:"runsPerAccount"`
	RunInflight    int    `json:"runInflight"`
	UserInflight   int    `json:"userInflight"` // a user's keys together, every session
	// KeyRuns bounds the live runs of one key (review round 1, finding 19): every new session id makes
	// a run, and a run fills an account's share of live runs and lives in runs.json. It bounds how many
	// sessions a key keeps, not how much it sends: what a user's keys have in flight together is
	// bounded by userInflight (review round 7), and one session's by runInflight.
	KeyRuns      int    `json:"keyRuns"`
	MaxInflight  int    `json:"maxInflight"`
	BodySeconds  int    `json:"bodySeconds"` // from the headers to the body's end
	DrainSeconds int    `json:"drainSeconds"`
	PricesFile   string `json:"pricesFile"`
	// SpreadWindows spreads the weekly windows of the ChatGPT logins across the week (spread.go);
	// SpreadModel is the model its test prompts ask, empty for the first one upstream lists.
	SpreadWindows bool   `json:"spreadWindows"`
	SpreadModel   string `json:"spreadModel"`

	prices *priceTable // the embedded prices.json, or pricesFile
}

// removedFields are the fields of server.json that no longer exist, with what replaced them: a
// deployment that was not updated fails loudly at start rather than run without its credentials.
var removedFields = map[string]string{
	"endpoints": "removed with the HMAC run tokens and their holo blocks: a client mints lease tokens through " +
		"POST /api/v1/tokens with an API key of the scope lease (README \"Lease tokens\"); drop the field and its secret files",
	"usageKeepDays": "removed: lease tokens and their usage are kept 90 days in the database; drop the field",
}

// serverConfigPath is --config, else VIBEMON_CONFIG, else $VIBEMON_STATE/server.json.
func serverConfigPath(flag string) string {
	if flag != "" {
		return flag
	}
	if p := os.Getenv("VIBEMON_CONFIG"); p != "" {
		return p
	}
	return filepath.Join(stateDir(), "server.json")
}

// webOK says whether VIBEMON_WEB keeps the dashboard on loopback (or off): it lists every account.
func webOK(addr string) bool {
	if addr == "" || addr == "off" {
		return true
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// loadServerConfig reads server.json and everything it points at, once at start; a missing file is
// the defaults. Every error names the field it is about.
func loadServerConfig(path string) (*serverConfig, error) {
	cfg := &serverConfig{Listen: ":6661", Ops: ":6663", RunsPerAccount: 3, RunInflight: 16, UserInflight: 16, KeyRuns: 32, MaxInflight: 64,
		BodySeconds: 60, DrainSeconds: 100, SpreadWindows: true}
	raw, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("server configuration: %w", err)
	default:
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil {
			for field, why := range removedFields {
				if _, named := fields[field]; named {
					return nil, fmt.Errorf("server configuration %s: %s: %s", path, field, why)
				}
			}
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(cfg); err != nil {
			return nil, fmt.Errorf("server configuration %s: %w", path, err)
		}
	}
	fail := func(field, format string, a ...any) error {
		return fmt.Errorf("server configuration %s: %s: %s", path, field, fmt.Sprintf(format, a...))
	}
	switch {
	case cfg.Listen == "":
		return nil, fail("listen", "empty")
	case cfg.Ops == "":
		return nil, fail("ops", "empty")
	case cfg.RunsPerAccount < 0:
		return nil, fail("runsPerAccount", "negative")
	case cfg.RunInflight < 1:
		return nil, fail("runInflight", "below 1")
	case cfg.UserInflight < 1:
		return nil, fail("userInflight", "below 1")
	case cfg.KeyRuns < 1:
		return nil, fail("keyRuns", "below 1")
	case cfg.MaxInflight < 1:
		return nil, fail("maxInflight", "below 1")
	case cfg.BodySeconds < 1:
		return nil, fail("bodySeconds", "below 1")
	case cfg.DrainSeconds < 0:
		return nil, fail("drainSeconds", "negative")
	}
	if cfg.prices, err = loadPriceFile(cfg.PricesFile); err != nil {
		return nil, fail("pricesFile", "%v", err)
	}
	if w := os.Getenv("VIBEMON_WEB"); !webOK(w) {
		return nil, fmt.Errorf("VIBEMON_WEB=%s is not a loopback address: the dashboard lists every account; use a port forward to reach it, or off", w)
	}
	return cfg, nil
}

// --- admission -------------------------------------------------------------------

// allowed is every method and path a harness's credential opens, matched exactly on the escaped path; the
// query passes as sent.
var allowed = map[string]map[string]bool{
	kindClaude: {"POST /v1/messages": true, "POST /v1/messages/count_tokens": true},
	kindCodex: {"POST /backend-api/codex/responses": true, "POST /backend-api/codex/responses/compact": true,
		"GET /backend-api/codex/models": true},
}

// refusals: the status, the error type Claude Code reads, and the message of each reason of plan 8.1
// and of the lease tokens. What only means "in a moment" is an api_error: Claude Code gives up on an
// overloaded_error after 3 attempts, which is for a real shortage.
var refusals = map[string]struct {
	status        int
	claudeType    string
	message       string
	retryAfterSec int
}{
	"busy":      {http.StatusServiceUnavailable, "overloaded_error", "the server is busy", 1},
	"missing":   {http.StatusUnauthorized, "authentication_error", "no API key or lease token", 0},
	"malformed": {http.StatusUnauthorized, "authentication_error", "neither an API key (vmk_) nor a lease token (vmt_)", 0},
	"token":     {http.StatusUnauthorized, "authentication_error", "lease token refused", 0},
	// A lapsed lease is not a dead login: a harness waits on a 503 where a 401 would make it ask for
	// one, and the client may revive the token meanwhile (an extension).
	"lapsed":       {http.StatusServiceUnavailable, "overloaded_error", "the token's lease ran out: its client may extend it", 30},
	"lease-unread": {http.StatusServiceUnavailable, "api_error", "the lease token could not be checked", 5},
	"websocket":    {http.StatusUpgradeRequired, "invalid_request_error", "use HTTP", 0},
	"path":         {http.StatusNotFound, "not_found_error", "path not served", 0},
	"body":         {http.StatusRequestEntityTooLarge, "request_too_large", "request body above 32 MiB", 0},
	"body-late":    {http.StatusRequestTimeout, "invalid_request_error", "request body not received in time", 0},
	"run-busy":     {http.StatusTooManyRequests, "rate_limit_error", "too many requests of this run at once", 1},
	"user-busy":    {http.StatusTooManyRequests, "rate_limit_error", "too many requests of this user at once", 1},
	"key-runs":     {http.StatusTooManyRequests, "rate_limit_error", "too many sessions of this API key", 1},
	"no-account":   {http.StatusServiceUnavailable, "overloaded_error", "no account can answer", 60},
	"unsent":       {http.StatusServiceUnavailable, "api_error", "the server cannot send the request now", 1},
	"key":          {http.StatusUnauthorized, "authentication_error", "API key refused", 0},
	"key-scope":    {http.StatusForbidden, "permission_error", "the API key may not send model requests (scope inference)", 0},
	"key-unread":   {http.StatusServiceUnavailable, "api_error", "the key or its pool could not be read", 5},
	// An unknown pool and a forbidden one look the same.
	"pool":         {http.StatusForbidden, "permission_error", "the pool is not open to this key or lease", 0},
	"pool-unnamed": {http.StatusBadRequest, "invalid_request_error", "the key may use several pools, name one in " + poolHeader, 0},
	"lease-pool":   {http.StatusUnauthorized, "authentication_error", "the lease's pool may not be used any more", 0},
}

type server struct {
	cfg     *serverConfig
	metrics *metrics
	now     func() time.Time
	// backend answers an admitted request: the proxy of serveproxy.go.
	backend  http.Handler
	inflight atomic.Int64
	// passing counts the requests that are passed on, bounded by maxInflight on their own: one whose
	// own standby wins is answered here too, and is one request. A passed body is not held in memory,
	// which is what maxInflight protects.
	passing atomic.Int64
	// The seams tests replace: where an account's requests go, and what sends them.
	upstream func(kind string, a *Account) *url.URL
	next     http.RoundTripper
	// mon is the poll loop serve runs; nil in tests that need none.
	mon *monitor

	// mu guards what follows. A leaf: nothing else is taken while it is held, and no file or network
	// call happens under it.
	mu      sync.Mutex
	runs    map[string]*run // by run id: a lease token's id, or a key's session (keyWorker)
	dirty   bool            // runs.json is behind
	stopped bool            // runs.json was written at the exit: TakeLeaseBatch takes nothing more
	// leaseBatches: lease usage taken for the database, not yet acknowledged (in runs.json).
	leaseBatches []model.LeaseBatch
	// saveMu: the runs are written under it: a save holds it from its snapshot to the end of SaveRuns,
	// a dispatch shares it, so no save puts an older account back over one written down meanwhile.
	saveMu sync.RWMutex
	// saveFailed: the last save answered an error and may have been taken (saveMu).
	saveFailed bool
	// runStore holds the run table and the meter's document; savedRuns is each run as it took it last.
	runStore  state.Store
	savedRuns map[string][]byte
	// sent: the requests in flight that were written down (dispatch); ended: those over, for the next
	// save to strike.
	sent  map[string]bool
	ended []string
	// dispatched: runs the store took from a dispatch, which the next save writes again.
	dispatched map[string]bool
	// unstruck: what the requests in ended used, until a save has struck their rows. passive: this
	// process is not the active one, what ends here goes into the rows (requests.go).
	unstruck map[string]requestResult
	passive  bool
	// earlier: requests of earlier active processes not yet taken in, counted as in flight until
	// earlierDeadline.
	earlier         map[string]state.Request
	earlierDeadline time.Time
	rankings        map[string]rankView  // by harness
	benchedHere     map[string]time.Time // by vault key: benched by this process
	// refreshBackoff: accounts whose last refresh failed (not rejected), asked again after it.
	refreshBackoff backoffs
	spend          map[string]monthSpend    // by vault key of a key account
	unpricedSeen   map[string]bool          // models logged as unpriced since the start
	standingAt     map[string]time.Time     // by vault key: when headers last wrote its windows
	scrapeMu       sync.Mutex               // one /metrics at a time (collect, then render)
	inflightOf     map[string]*atomic.Int64 // by harness, for the gauge; fixed keys, so read without a lock
	// app serves every path of the public listener the harnesses do not use: the dashboard and its
	// API (plan D10); nil without one.
	app http.Handler
	// moreMetrics writes the app's metrics after serve's own on /metrics; nil without.
	moreMetrics func(io.Writer) error
	// ready is the app's readiness (its database); nil without the app.
	ready func(context.Context) error
	// keys admits users' API keys and lease tokens (servekeys.go); nil without the app.
	keys             *KeyAdmission
	usable           map[string]usableAccounts // by user id, under mu
	usableGeneration int64                     // grows with every ForgetUsable, under mu
	userInflight     map[string]int            // by user id: the requests of the user's keys in flight (not its lease tokens'), under mu
	// pass takes every request of the public listener while this process is not admitting: it goes to
	// the active replica. nil on a process of its own, which always serves. shared: the documents are in
	// a store several replicas share.
	pass      http.Handler
	admitting atomic.Bool
	// takesPassed: what the peer port brings is answered here, also while Serve.HoldBack waits.
	takesPassed atomic.Bool
	// arriving counts the harness requests that are admitted and not yet sent (arrive), and the proven
	// connections of the peer port whose request has not counted itself (Arriving).
	arriving atomic.Int64
	shared   bool
	// sockets ends, by closeSockets, the sockets passed on.
	sockets      context.Context
	closeSockets context.CancelFunc
	// bodyWait is how long a request's body may take to arrive (bodySeconds; a test shortens it).
	bodyWait time.Duration
}

func newServer(cfg *serverConfig) *server {
	s := &server{cfg: cfg, metrics: newMetrics(), now: time.Now, runStore: &fileStore{}, sent: map[string]bool{}, dispatched: map[string]bool{}, unstruck: map[string]requestResult{}, earlier: map[string]state.Request{}, savedRuns: map[string][]byte{}, upstream: defaultUpstream, next: http.DefaultTransport,
		runs: map[string]*run{}, rankings: map[string]rankView{}, benchedHere: map[string]time.Time{},
		spend: map[string]monthSpend{}, unpricedSeen: map[string]bool{}, standingAt: map[string]time.Time{},
		usable: map[string]usableAccounts{}, userInflight: map[string]int{}, bodyWait: time.Duration(cfg.BodySeconds) * time.Second}
	s.backend = s.proxyHandler()
	s.sockets, s.closeSockets = context.WithCancel(context.Background())
	s.inflightOf = map[string]*atomic.Int64{kindClaude: {}, kindCodex: {}}
	refreshMetrics.Store(s.metrics)
	return s
}

// harnessOf: a path under /backend-api/codex/ is codex's, every other is Claude Code's.
func harnessOf(escapedPath string) string {
	if strings.HasPrefix(escapedPath, "/backend-api/codex/") {
		return kindCodex
	}
	return kindClaude
}

// statusWriter remembers the status for the request counter; Unwrap keeps Flush reachable for a
// stream (http.ResponseController).
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// harnessPath: the paths the harnesses send to; every other one is the app's when there is an app.
func harnessPath(escapedPath string) bool {
	return strings.HasPrefix(escapedPath, "/v1/") || strings.HasPrefix(escapedPath, "/backend-api/") || escapedPath == "/api/hello"
}

func (s *server) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	r, sent := s.arrive(r)
	defer sent()
	if s.pass != nil && !s.admitting.Load() {
		sent()
		s.passOn(rw, r)
		return
	}
	s.serveHere(rw, r)
}

// forHarness: the request is one of the proxy, not of the app.
func (s *server) forHarness(r *http.Request) bool {
	return s.app == nil || harnessPath(r.URL.EscapedPath())
}

type arrivalKey struct{}

// arrive counts a harness request as arriving until sent is called, which its first send (past the
// check in server.send) or its end does. Counting comes before the look at whether it is admitted, so that HoldBack, which
// stops admitting and then reads the count, misses none.
func (s *server) arrive(r *http.Request) (*http.Request, func()) {
	if !s.forHarness(r) {
		return r, func() {}
	}
	s.arriving.Add(1)
	sent := sync.OnceFunc(func() { s.arriving.Add(-1) })
	return r.WithContext(context.WithValue(r.Context(), arrivalKey{}, sent)), sent
}

// goneOut ends the arriving of the request of ctx.
func goneOut(ctx context.Context) {
	if sent, ok := ctx.Value(arrivalKey{}).(func()); ok {
		sent()
	}
}

// passOn hands a request to the active replica; no more than maxInflight are passed on at a time.
func (s *server) passOn(w http.ResponseWriter, r *http.Request) {
	// First: a refusal below waits for the unread body too. Every path: the slot is taken before anybody
	// is asked who they are, the app's requests too.
	s.bodyDeadline(w, r)
	defer s.passing.Add(-1)
	if s.passing.Add(1) > int64(s.cfg.MaxInflight) {
		s.refuse(w, r, harnessOf(r.URL.EscapedPath()), "busy", nil)
		return
	}
	if r.Header.Get("Upgrade") != "" { // a socket has no end of its own: the drain closes it
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		defer context.AfterFunc(s.sockets, cancel)()
		r = r.WithContext(ctx)
	}
	s.pass.ServeHTTP(w, r)
}

// serveHere answers a request in this process.
func (s *server) serveHere(rw http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	if s.app != nil && !harnessPath(path) {
		s.app.ServeHTTP(rw, r)
		return
	}
	harness := harnessOf(path)
	w := &statusWriter{ResponseWriter: rw, status: http.StatusOK}
	defer func() {
		s.metrics.inc("vibemon_proxy_requests_total", "harness", harness, "code", strconv.Itoa(w.status))
	}()
	if (r.Method == http.MethodHead || r.Method == http.MethodGet) && path == "/api/hello" {
		w.WriteHeader(http.StatusOK) // it carries no credential, and nothing goes upstream (fact 9)
		return
	}
	s.bodyDeadline(w, r)
	defer s.inflightOf[harness].Add(-1)
	s.inflightOf[harness].Add(1)
	defer s.inflight.Add(-1)
	if s.inflight.Add(1) > int64(s.cfg.MaxInflight) {
		s.refuse(w, r, harness, "busy", nil)
		return
	}
	text := presentedCredential(r.Header)
	switch {
	case text == "":
		s.refuse(w, r, harness, "missing", nil)
	case s.keys != nil && s.keys.LooksLikeKey(text):
		s.serveKey(w, r, harness, text)
	case s.keys != nil && s.keys.LooksLikeLease(text):
		s.serveLease(w, r, harness, text)
	default:
		s.refuse(w, r, harness, "malformed", nil)
	}
}

func (s *server) leave(tok *runToken) {
	s.mu.Lock()
	late := s.endLocked(tok.ID, requestResult{}) // nothing used, unless recordUsage ended it
	s.releaseLocked(tok.Worker)
	s.mu.Unlock()
	s.finish(late)
	tellChangeHooks()
}

// bodyDeadline gives a request's body bodyWait from here to arrive (review round 7): a stalled body
// would otherwise hold its slot, and its user's, for as long as the client likes. net/http lifts the
// deadline itself once the body was read to its end (it clears it to watch for the client going
// away), so an answer streams for as long as it takes (TestServeCutsAStalledBodyNotALongAnswer); a
// body left unread stays bounded while the server discards it after the handler. A request without a
// body arms nothing: that watch began before the handler, and an armed deadline would end it and
// cancel the answer. A writer without deadlines (a test's recorder) leaves the body unbounded in
// time.
func (s *server) bodyDeadline(w http.ResponseWriter, r *http.Request) {
	if r.Body == nil || r.Body == http.NoBody {
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(s.bodyWait))
}

// logPath is a request's path for a log line: escaped, because Go decodes %0A into a newline in
// URL.Path and the token holder runs code a model wrote; without its query; at most 200 bytes.
func logPath(r *http.Request) string {
	p := r.URL.EscapedPath()
	if len(p) > 200 {
		p = p[:200]
	}
	return p
}

// refuse answers a refusal in the shape of the harness's upstream, so the client prints the
// message, and counts it. Only a request whose key or token checked out (tok) is logged: nothing a stranger
// sends reaches the log (V12).
func (s *server) refuse(w http.ResponseWriter, r *http.Request, harness, reason string, tok *runToken) {
	s.refuseWith(w, r, harness, reason, tok, refusals[reason].retryAfterSec, refusals[reason].message)
}

// refuseWith is refuse with its own Retry-After and message.
func (s *server) refuseWith(w http.ResponseWriter, r *http.Request, harness, reason string, tok *runToken, retryAfter int, message string) {
	ref := refusals[reason]
	s.metrics.inc("vibemon_proxy_refused_total", "harness", harness, "reason", reason)
	if tok != nil {
		log.Printf("vibemon serve: %s %s %d worker=%s refused=%s", r.Method, logPath(r), ref.status, tok.Worker, reason)
	}
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(ref.status)
	var body any
	switch {
	case harness == kindCodex && refusals[reason].status == http.StatusTooManyRequests:
		// The one 429 codex takes for a throttle and not for a usage limit (codexLimit).
		body = map[string]any{"error": map[string]string{"message": "vibemon: " + message,
			"type": "rate_limit_exceeded", "code": "rate_limit_exceeded"}}
	case harness == kindCodex:
		body = map[string]any{"error": map[string]string{"message": "vibemon: " + message, "code": reason}}
	default:
		body = map[string]any{"type": "error", "error": map[string]string{"type": ref.claudeType, "message": "vibemon: " + message}}
	}
	_ = json.NewEncoder(w).Encode(body)
}

// --- running -----------------------------------------------------------------------

func (s *server) opsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		// One scrape at a time: collect resets the account gauges before it sets them, and a
		// concurrent render would see them half written.
		s.scrapeMu.Lock()
		defer s.scrapeMu.Unlock()
		if !s.shared || s.admitting.Load() {
			s.collectGauges()
		} else { // the accounts and runs are the active replica's to show
			s.metrics.reset(accountGauges...)
		}
		s.metrics.ServeHTTP(w, r)
		if s.moreMetrics != nil {
			if err := s.moreMetrics(w); err != nil {
				log.Printf("vibemon serve: the app's metrics: %v", err)
			}
		}
	})
	// Ready when the configuration loaded (it did, or there would be no server), the vault reads and
	// the app's checks pass (its database). No usable account does not make it unready: the 503 of
	// admission says more.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if !s.shared { // a replica says itself whether it could read its state (AddReadiness)
			if _, err := loadVault(); err != nil {
				http.Error(w, "vault unreadable", http.StatusServiceUnavailable)
				return
			}
		}
		if s.ready != nil {
			if err := s.ready(r.Context()); err != nil {
				http.Error(w, "app not ready", http.StatusServiceUnavailable)
				return
			}
		}
		w.Write([]byte("ok\n"))
	})
	return mux
}

// run serves both listeners until ctx ends, then drains: the public listener stops accepting and
// requests in flight (streams of minutes) get drainSeconds to finish before they are cut.
// heldAtExit keeps the locks serve ends with reachable until the process is gone: an unreferenced
// *os.File would be closed by its finalizer, and its flock with it.
var heldAtExit []func()

// serving is the two listeners while they serve.
type serving struct {
	public, ops *http.Server
	failed      chan error
}

func (s *server) listen(public, ops net.Listener) *serving {
	// No read or write timeout: answers stream for minutes. A body has a deadline of its own
	// (bodyDeadline).
	on := &serving{
		public: &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second},
		ops:    &http.Server{Handler: s.opsHandler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second},
		failed: make(chan error, 2),
	}
	go func() { on.failed <- on.public.Serve(public) }()
	go func() { on.failed <- on.ops.Serve(ops) }()
	return on
}

// drain lets the requests in flight finish for drainSeconds at most, or until cut ends, then closes
// the public listener.
func (s *server) drain(on *serving, cut context.Context) {
	wait := time.Duration(s.cfg.DrainSeconds) * time.Second
	log.Printf("vibemon serve: draining for up to %s (until %s); a second signal ends it at once", wait, time.Now().Add(wait).Format(time.TimeOnly))
	drain, cancel := context.WithTimeout(cut, wait)
	defer cancel()
	if on.public.Shutdown(drain) != nil {
		on.public.Close()
	}
}

// work plans the windows until ctx ends, takes in what earlier processes left and writes the run
// table, until stop: it returns once a write under way has finished.
func (s *server) work(ctx context.Context) (stop func()) {
	go s.spreadLoop(ctx)
	saved, saverDone := make(chan struct{}), make(chan struct{})
	go func() { // the runs at most once a second, those that are over let go once a minute
		defer close(saverDone)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for n := 1; ; n++ {
			select {
			case <-tick.C:
				if n%60 == 0 {
					s.retain()
				}
				if n%int(earlierEvery/time.Second) == 0 {
					if err := s.collectEarlier(); err != nil {
						log.Printf("vibemon serve: the earlier requests were not read: %v", err)
					}
				}
				if err := s.saveRuns(); err != nil {
					log.Printf("vibemon serve: the runs are not written: %v", err)
				}
			case <-saved:
				return
			}
		}
	}()
	return sync.OnceFunc(func() {
		close(saved)
		<-saverDone // a write in progress finishes before the last one, or it could clear dirty and lose it
	})
}

// saveLast writes the run table for the last time: it holds the pending usage and every
// unacknowledged batch, and nothing takes a batch afterwards.
func (s *server) saveLast() error {
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	return s.saveRuns()
}

// run serves until ctx ends (the first SIGTERM), then drains until the streams finish, drainSeconds
// pass or cut ends (a second signal), and ends in the same order either way: the poll and vault.lock
// taken and kept, runs.json written.
func (s *server) run(ctx, cut context.Context, public, ops net.Listener) error {
	on := s.listen(public, ops)
	stop := s.work(ctx)
	var err error
	select {
	case <-ctx.Done():
	case err = <-on.failed:
	}
	if s.mon != nil {
		s.mon.stop() // no tick starts during the drain; one in progress ends after its account
	}
	s.drain(on, cut)
	on.ops.Close()
	stop()
	// The process ends holding the poll and the vault: a refresh in flight on the request path has
	// finished and saved, and nothing starts another before the exit.
	if s.mon != nil {
		s.mon.mu.Lock()
	}
	if unlock, lerr := vaultLock(true); lerr != nil {
		log.Printf("vibemon serve: vault.lock at exit: %v", lerr)
	} else {
		heldAtExit = append(heldAtExit, unlock)
	}
	if serr := s.saveLast(); serr != nil {
		log.Printf("vibemon serve: %s not written: %v", runsPath(), serr)
	}
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// serveLock holds serve.lock for the life of the process: one server per state directory, because
// each login has exactly one refresher.
func serveLock() (release func(), err error) {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(stateDir(), "serve.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("another vibemon serve runs on %s (%s is held)", stateDir(), path)
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}

// loadState reads the state serve starts from. A vault that does not read refuses the start: it holds
// every login, and setting it aside would lose them (its message names the way out). A torn runs.json
// is set aside instead (resetRuns).
func (s *server) loadState() error {
	if err := fileVault(); err != nil {
		return err
	}
	return s.loadRuns()
}

// fileVault reads the vault and, when an entry from before filing ids lacks one, saves it with them.
func fileVault() error {
	unlock, err := vaultLock(true)
	if err != nil {
		return fmt.Errorf("vault.lock: %w", err)
	}
	defer unlock()
	v, err := loadVault()
	if err != nil || !v.giveFilingIDs() {
		return err
	}
	return saveVault(v)
}

// cmdServe is gone from here: cmd/vibemon bootstraps vibemon serve (OpenServe, Serve.Run) with the
// dashboard and API around it.
