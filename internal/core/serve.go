package core

import (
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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// vibemon serve: the hosted service a factory's sessions reach with a run token instead of a login
// (docs/plan/impl/server-mode.md). One public listener for both harnesses, one ops listener for
// health and metrics, admission by run token in the order of plan 8.1.

// --- configuration -------------------------------------------------------------

type holoConfig struct {
	URL        string `json:"url"`
	EndpointID string `json:"endpointId"`
	KeyFile    string `json:"keyFile"`
	key        string // the endpoint's API key, read from KeyFile at start
}

type endpointConfig struct {
	KeyID      string      `json:"keyId"`
	Harness    string      `json:"harness"`
	SecretFile string      `json:"secretFile"`
	Holo       *holoConfig `json:"holo,omitempty"`
}

type serverConfig struct {
	Listen         string           `json:"listen"`
	Ops            string           `json:"ops"`
	RunsPerAccount int              `json:"runsPerAccount"`
	RunInflight    int              `json:"runInflight"`
	UserInflight   int              `json:"userInflight"` // a user's keys together, every session
	MaxInflight    int              `json:"maxInflight"`
	BodySeconds    int              `json:"bodySeconds"` // from the headers to the body's end
	DrainSeconds   int              `json:"drainSeconds"`
	UsageKeepDays  int              `json:"usageKeepDays"`
	PricesFile     string           `json:"pricesFile"`
	Endpoints      []endpointConfig `json:"endpoints"`

	secrets    map[string][]byte // key id -> token secret
	harness    map[string]string // key id -> kindClaude or kindCodex
	endpointOf map[string]string // key id -> holo's endpointId, "" without a holo block
	holos      []*holoConfig     // one per holo endpointId, in the order of the file
	prices     *priceTable       // the embedded prices.json, or pricesFile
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

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

const minSecretBytes = 32

// readSecretFile reads a secret or key the way every one is read: a file readable by others is
// refused, surrounding white space trimmed (a trailing newline in a header makes Go's transport
// refuse the request), an empty value refused.
func readSecretFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Mode().Perm()&0o004 != 0 {
		return "", fmt.Errorf("%s is readable by others (mode %v)", path, info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return s, nil
}

// grantsURL is the endpoint's grants route (plan 6.2); URL is holo's base URL without a path.
func (h *holoConfig) grantsURL() string {
	return h.URL + "/api/v1/vibemon-endpoints/" + h.EndpointID + "/grants"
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

// loadServerConfig reads server.json and everything it points at, once at start. Every error names
// the field it is about.
func loadServerConfig(path string) (*serverConfig, error) {
	return loadServerConfigFor(path, false)
}

// loadServerConfigFor is loadServerConfig; withKeys (users' API keys admit too) makes the file and
// its endpoints optional: a server for the dashboard's users needs neither (plan, scope 1).
func loadServerConfigFor(path string, withKeys bool) (*serverConfig, error) {
	cfg := &serverConfig{Listen: ":6661", Ops: ":6663", RunsPerAccount: 3, RunInflight: 16, UserInflight: 16, MaxInflight: 64,
		BodySeconds: 60, DrainSeconds: 100, UsageKeepDays: 30}
	f, err := os.Open(path)
	switch {
	case withKeys && errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("server configuration: %w", err)
	default:
		defer f.Close()
		dec := json.NewDecoder(f)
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
	case cfg.MaxInflight < 1:
		return nil, fail("maxInflight", "below 1")
	case cfg.BodySeconds < 1:
		return nil, fail("bodySeconds", "below 1")
	case cfg.DrainSeconds < 0:
		return nil, fail("drainSeconds", "negative")
	case cfg.UsageKeepDays < 1:
		return nil, fail("usageKeepDays", "below 1")
	case len(cfg.Endpoints) == 0 && !withKeys:
		return nil, fail("endpoints", "none: serve admits nobody without one")
	}
	if cfg.prices, err = loadPriceFile(cfg.PricesFile); err != nil {
		return nil, fail("pricesFile", "%v", err)
	}
	if w := os.Getenv("VIBEMON_WEB"); !webOK(w) {
		return nil, fmt.Errorf("VIBEMON_WEB=%s is not a loopback address: the dashboard lists every account; use a port forward to reach it, or off", w)
	}
	cfg.secrets, cfg.harness, cfg.endpointOf = map[string][]byte{}, map[string]string{}, map[string]string{}
	holos := map[string]*holoConfig{} // endpointId -> the first entry's block
	holoHarness := map[string]string{}
	for i := range cfg.Endpoints {
		e := &cfg.Endpoints[i]
		field := fmt.Sprintf("endpoints[%d]", i)
		if !keyIDRE.MatchString(e.KeyID) {
			return nil, fail(field+".keyId", "%q: 1 to 64 of A-Z a-z 0-9 _ -", e.KeyID)
		}
		if _, dup := cfg.secrets[e.KeyID]; dup {
			return nil, fail(field+".keyId", "%q is configured twice", e.KeyID)
		}
		if e.Harness != kindClaude && e.Harness != kindCodex {
			return nil, fail(field+".harness", "%q: claude or codex", e.Harness)
		}
		if e.SecretFile == "" {
			return nil, fail(field+".secretFile", "required")
		}
		secret, err := readSecretFile(e.SecretFile)
		if err != nil {
			return nil, fail(field+".secretFile", "%v", err)
		}
		if len(secret) < minSecretBytes {
			return nil, fail(field+".secretFile", "the secret has %d bytes, at least %d are needed", len(secret), minSecretBytes)
		}
		cfg.secrets[e.KeyID], cfg.harness[e.KeyID] = []byte(secret), e.Harness
		h := e.Holo
		if h == nil {
			continue
		}
		if h.URL == "" || h.EndpointID == "" || h.KeyFile == "" {
			return nil, fail(field+".holo", "url, endpointId and keyFile are all required")
		}
		if !uuidRE.MatchString(h.EndpointID) {
			return nil, fail(field+".holo.endpointId", "%q is no UUID", h.EndpointID)
		}
		u, err := url.Parse(h.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
			u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || (u.Path != "" && u.Path != "/") {
			return nil, fail(field+".holo.url", "%q: holo's base URL without a path, for example https://holo.example.org (vibemon appends /api/v1/... itself)", h.URL)
		}
		h.URL = u.Scheme + "://" + u.Host
		cfg.endpointOf[e.KeyID] = h.EndpointID
		if h.key, err = readSecretFile(h.KeyFile); err != nil {
			return nil, fail(field+".holo.keyFile", "%v", err)
		}
		if first, ok := holos[h.EndpointID]; ok {
			if first.URL != h.URL || first.KeyFile != h.KeyFile || holoHarness[h.EndpointID] != e.Harness {
				return nil, fail(field+".holo", "endpoint %s is configured twice with another url, keyFile or harness", h.EndpointID)
			}
			continue
		}
		holos[h.EndpointID], holoHarness[h.EndpointID] = h, e.Harness
		cfg.holos = append(cfg.holos, h)
	}
	return cfg, nil
}

// --- admission -------------------------------------------------------------------

// allowed is every method and path a harness's token opens, matched exactly on the escaped path; the
// query passes as sent.
var allowed = map[string]map[string]bool{
	kindClaude: {"POST /v1/messages": true, "POST /v1/messages/count_tokens": true},
	kindCodex: {"POST /backend-api/codex/responses": true, "POST /backend-api/codex/responses/compact": true,
		"GET /backend-api/codex/models": true},
}

// refusals: the status, the error type Claude Code reads, and the message of each reason of plan 8.1.
var refusals = map[string]struct {
	status        int
	claudeType    string
	message       string
	retryAfterSec int
}{
	"busy":        {http.StatusServiceUnavailable, "overloaded_error", "the server is busy", 1},
	"missing":     {http.StatusUnauthorized, "authentication_error", "no run token", 0},
	"malformed":   {http.StatusUnauthorized, "authentication_error", "run token malformed", 0},
	"unknown-key": {http.StatusUnauthorized, "authentication_error", "run token of an unknown key", 0},
	"mac":         {http.StatusUnauthorized, "authentication_error", "run token does not verify", 0},
	"expired":     {http.StatusUnauthorized, "authentication_error", "run token expired", 0},
	"ended":       {http.StatusUnauthorized, "authentication_error", "run token of an ended run", 0},
	"harness":     {http.StatusUnauthorized, "authentication_error", "run token of the other harness", 0},
	"websocket":   {http.StatusUpgradeRequired, "invalid_request_error", "use HTTP", 0},
	"path":        {http.StatusNotFound, "not_found_error", "path not served", 0},
	"body":        {http.StatusRequestEntityTooLarge, "request_too_large", "request body above 32 MiB", 0},
	"body-late":   {http.StatusRequestTimeout, "invalid_request_error", "request body not received in time", 0},
	"run-busy":    {http.StatusTooManyRequests, "rate_limit_error", "too many requests of this run at once", 1},
	"user-busy":   {http.StatusTooManyRequests, "rate_limit_error", "too many requests of this user at once", 1},
	"key-runs":    {http.StatusTooManyRequests, "rate_limit_error", "too many sessions of this API key", 1},
	"no-account":  {http.StatusServiceUnavailable, "overloaded_error", "no account can answer", 60},
	"key":         {http.StatusUnauthorized, "authentication_error", "API key refused", 0},
	"key-scope":   {http.StatusForbidden, "permission_error", "the API key may not send model requests (scope inference)", 0},
}

type server struct {
	cfg     *serverConfig
	metrics *metrics
	now     func() time.Time
	// backend answers an admitted request: the proxy of serveproxy.go.
	backend  http.Handler
	inflight atomic.Int64
	// The seams tests replace: where an account's requests go, and what sends them.
	upstream func(kind string, a *Account) *url.URL
	next     http.RoundTripper
	// mon is the poll loop serve runs; nil in tests that need none.
	mon *monitor

	// mu guards what follows. A leaf: nothing else is taken while it is held, and no file or network
	// call happens under it.
	mu          sync.Mutex
	runs        map[string]*run            // by worker id
	ended       map[string]map[string]bool // holo's endpointId -> ended workers
	dirty       bool                       // runs.json is behind
	rankings    map[string]rankView        // by harness
	benchedHere map[string]time.Time       // by vault key: benched by this process
	// refreshBackoff: accounts whose last refresh failed (not rejected), asked again after it.
	refreshBackoff backoffs
	spend          map[string]monthSpend    // by vault key of a key account
	unpricedSeen   map[string]bool          // models logged as unpriced since the start
	standingAt     map[string]time.Time     // by vault key: when headers last wrote its windows
	grantsOK       map[string]bool          // by endpointId: the last grants read answered 200
	grantsAt       map[string]time.Time     // by endpointId: when a grants read last answered 200
	started        time.Time                // the grants age counts from here until a first read answers
	scrapeMu       sync.Mutex               // one /metrics at a time (collect, then render)
	inflightOf     map[string]*atomic.Int64 // by harness, for the gauge; fixed keys, so read without a lock
	isolate        map[string]bool          // workers whose batch holo answered 400: sent alone next pass
	holoOutcome    map[string]string        // by call and endpointId: the last outcome logged
	// app serves every path of the public listener the harnesses do not use: the dashboard and its
	// API (plan D10); nil without one.
	app http.Handler
	// moreMetrics writes the app's metrics after serve's own on /metrics; nil without.
	moreMetrics func(io.Writer) error
	// ready is the app's readiness (its database); nil without the app.
	ready func(context.Context) error
	// keys admits users' API keys (servekeys.go); nil without the app.
	keys             *KeyAdmission
	usable           map[string]usableAccounts // by user id, under mu
	usableGeneration int64                     // grows with every ForgetUsable, under mu
	userInflight     map[string]int            // by user id: the requests of the user's keys in flight, under mu
	// bodyWait is how long a request's body may take to arrive (bodySeconds; a test shortens it).
	bodyWait time.Duration
}

type runTokenKey struct{}

func newServer(cfg *serverConfig) *server {
	s := &server{cfg: cfg, metrics: newMetrics(), now: time.Now, upstream: defaultUpstream, next: http.DefaultTransport,
		runs: map[string]*run{}, ended: map[string]map[string]bool{}, rankings: map[string]rankView{}, benchedHere: map[string]time.Time{},
		spend: map[string]monthSpend{}, unpricedSeen: map[string]bool{}, standingAt: map[string]time.Time{},
		grantsOK: map[string]bool{}, grantsAt: map[string]time.Time{}, isolate: map[string]bool{}, holoOutcome: map[string]string{},
		usable: map[string]usableAccounts{}, userInflight: map[string]int{}, bodyWait: time.Duration(cfg.BodySeconds) * time.Second}
	s.backend = s.proxyHandler()
	s.started = s.now()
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
	if text := presentedCredential(r.Header); s.keys != nil && s.keys.LooksLikeKey(text) {
		s.serveKey(w, r, harness, text)
		return
	}
	tok, reason := parseRunToken(r.Header, s.cfg.secrets, s.now())
	if reason == "" {
		s.mu.Lock()
		if s.endedLocked(tok) {
			reason = "ended"
		}
		s.mu.Unlock()
	}
	if reason != "" {
		s.refuse(w, r, harness, reason, nil)
		return
	}
	switch {
	case s.cfg.harness[tok.KeyID] != harness:
		reason = "harness"
	case harness == kindCodex && r.Header.Get("Upgrade") != "":
		reason = "websocket" // before the allow list: only a 426 makes codex use HTTP for the session
	case !allowed[harness][r.Method+" "+path]:
		reason = "path"
	case r.ContentLength > retryBodyMax:
		reason = "body"
	}
	if reason != "" {
		s.refuse(w, r, harness, reason, &tok)
		return
	}
	if !s.enter(tok) {
		s.refuse(w, r, harness, "run-busy", &tok)
		return
	}
	defer s.leave(tok.Worker)
	r.Body = http.MaxBytesReader(w, r.Body, retryBodyMax)
	s.backend.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), runTokenKey{}, tok)))
}

// enter counts a request of the token's run as in flight, the run created at its first request; false
// when the run has runInflight requests in flight already (row 13).
func (s *server) enter(tok runToken) bool {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.runs[tok.Worker]
	if r == nil {
		r = &run{KeyID: tok.KeyID, EndpointID: s.cfg.endpointOf[tok.KeyID], Expires: tok.Expires.Unix(), FirstAt: now}
		s.runs[tok.Worker] = r
	}
	if r.inflight >= s.cfg.RunInflight {
		return false
	}
	r.inflight++
	r.LastAt, s.dirty = now, true
	defer tellChangeHooks()
	return true
}

func (s *server) leave(worker string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.runs[worker]; r != nil {
		r.inflight--
		if r.UserID != "" {
			if s.userInflight[r.UserID]--; s.userInflight[r.UserID] <= 0 {
				delete(s.userInflight, r.UserID)
			}
		}
	}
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
// message, and counts it. Only a request with a valid token (tok) is logged: nothing a stranger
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
		s.collectGauges()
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
		if _, err := loadVault(); err != nil {
			http.Error(w, "vault unreadable", http.StatusServiceUnavailable)
			return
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

// run serves until ctx ends (the first SIGTERM), then drains until the streams finish, drainSeconds
// pass or cut ends (a second signal), and ends in the same order either way: the poll and vault.lock
// taken and kept, runs.json written.
func (s *server) run(ctx, cut context.Context, public, ops net.Listener) error {
	// No read or write timeout: answers stream for minutes. A body has a deadline of its own
	// (bodyDeadline).
	pub := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	opsSrv := &http.Server{Handler: s.opsHandler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}
	errs := make(chan error, 2)
	go func() { errs <- pub.Serve(public) }()
	go func() { errs <- opsSrv.Serve(ops) }()
	saved, saverDone := make(chan struct{}), make(chan struct{})
	go func() { // runs.json at most once a second
		defer close(saverDone)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				if err := s.saveRuns(); err != nil {
					log.Printf("vibemon serve: %s not written: %v", runsPath(), err)
				}
			case <-saved:
				return
			}
		}
	}()
	var err error
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	if s.mon != nil {
		s.mon.stop() // no tick starts during the drain; one in progress ends after its account
	}
	wait := time.Duration(s.cfg.DrainSeconds) * time.Second
	log.Printf("vibemon serve: draining for up to %s (until %s); a second signal ends it at once", wait, time.Now().Add(wait).Format(time.TimeOnly))
	drain, cancel := context.WithTimeout(cut, wait)
	defer cancel()
	if pub.Shutdown(drain) != nil {
		pub.Close()
	}
	opsSrv.Close()
	close(saved)
	<-saverDone // a write in progress finishes before the last one, or it could clear dirty and lose it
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
	if serr := s.saveRuns(); serr != nil {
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
	if _, err := loadVault(); err != nil {
		return err
	}
	return s.loadRuns()
}

// cmdServe is gone from here: cmd/vibemon bootstraps vibemon serve (OpenServe, Serve.Run) with the
// dashboard and API around it.
