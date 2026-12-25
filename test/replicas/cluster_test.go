package replicas_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mxcd/vibemon/internal/oidctest"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

const admin = "ada"

// firstByte is how long the provider takes to the headers of an answer, as a real one does, unless a
// request says otherwise: a change of the active process meets requests that have no answer yet.
const firstByte = 300 * time.Millisecond

// manyRuns is the configuration of a scenario that opens sessions until something happens: a key keeps
// only so many runs, 32 by default, and every further one is answered 429.
const manyRuns = `{"drainSeconds":20,"keyRuns":100000}`

type output struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

type replica struct {
	public, ops string
	proxy       *dbProxy
	command     *exec.Cmd
	output      *output
	exited      chan struct{}
	gone        error // how it ended, once exited is closed

	mu      sync.Mutex
	stopped bool
	sent    []string // the paths this replica called the provider with
}

// calls are the requests the provider received from this replica so far.
func (r *replica) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sent...)
}

// cluster is the replicas with what surrounds them: the database, the stand-in provider, the identity
// provider and the service in front, which sends a request to a replica that is ready.
type cluster struct {
	t        *testing.T
	provider *standIn
	issuer   *oidctest.Issuer
	database string
	rows     *pgxpool.Pool // past the proxies, to see what is stored
	front    *httptest.Server
	config   string // server.json of every replica
	sealKey  string
	session  string
	browser  *http.Client
	key      string // an API key of the admin
	requests int
	codex    bool // the accounts and requests are ChatGPT's, not Claude's

	mu         sync.Mutex
	replicas   []*replica
	turn       int
	unexpected []string // answers no client may get
}

// newCluster starts n replicas, the first of them active, with the accounts signed in.
func newCluster(t *testing.T, n int, config string, accounts ...string) *cluster {
	t.Helper()
	random := make([]byte, 32)
	_, _ = rand.Read(random)
	c := &cluster{t: t, provider: newProvider(t), database: testdatabase.PostgresURL(t),
		sealKey: base64.StdEncoding.EncodeToString(random)}
	c.provider.Think(firstByte)
	_, _ = rand.Read(random)
	c.session = base64.StdEncoding.EncodeToString(random)
	issuer, err := oidctest.Start("vibemon", oidctest.User{Subject: admin, Email: "ada@example.com", EmailVerified: true, Name: "Ada Lovelace"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(issuer.Close)
	c.issuer = issuer
	if c.rows, err = pgxpool.New(context.Background(), c.database); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.rows.Close)
	c.front = httptest.NewServer(c)
	t.Cleanup(c.front.Close)
	c.config = filepath.Join(t.TempDir(), "server.json")
	if config == "" {
		config = `{"drainSeconds":20}`
	}
	if err := os.WriteFile(c.config, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.check)

	first := c.start()
	eventually(t, "the first is active", func() bool { return first.active() && first.ready() })
	for range n - 1 {
		r := c.start()
		eventually(t, "a standby is ready", r.ready)
	}
	c.browser = c.signInBrowser(admin)
	var created struct {
		Secret string `json:"secret"`
	}
	c.api(http.MethodPost, "/api/v1/keys", map[string]any{"name": "test", "scopes": []string{"inference", "lease", "read"}}, http.StatusCreated, &created)
	c.key = created.Secret
	for _, name := range accounts {
		c.addAccount(name)
	}
	return c
}

// check is what holds in every scenario: no login was used twice, no client was refused for its
// credential, and no secret is in a log or a metric.
func (c *cluster) check() {
	faults := c.provider.Faults()
	secrets := append([]string{c.key, c.sealKey, c.session}, c.provider.Secrets()...)
	for _, fault := range faults {
		c.t.Error(fault)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, unexpected := range c.unexpected {
		c.t.Error(unexpected)
	}
	for _, r := range c.replicas {
		_, metrics := get("http://" + r.ops + "/metrics")
		text := r.output.String() + metrics
		for _, secret := range secrets {
			if secret != "" && strings.Contains(text, secret) {
				c.t.Errorf("replica %s: a secret in its log or metrics (%d characters)", r.public, len(secret))
			}
		}
		r.end()
		if c.t.Failed() {
			c.t.Logf("replica %s:\n%s", r.public, told(r.output.String()))
		}
	}
}

// told is a replica's log without the configuration's table and the requests that went well.
func told(log string) string {
	var kept []string
	for line := range strings.SplitSeq(log, "\n") {
		if !strings.Contains(line, "\x1b[") && !strings.Contains(line, `"outcome":"success"`) && !strings.Contains(line, `"level":"info"`) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// firstPort is below the ports that Linux and macOS give to outgoing connections. A free one of those may be taken by
// any connection of the test before the replica listens on it.
const firstPort, ports = 20000, 12000

var nextPort atomic.Uint32

func init() { nextPort.Store(uint32(os.Getpid())) }

func freeAddress(t *testing.T) string {
	t.Helper()
	for range ports {
		address := fmt.Sprintf("127.0.0.1:%d", firstPort+nextPort.Add(1)%ports)
		if l, err := net.Listen("tcp", address); err == nil {
			_ = l.Close()
			return address
		}
	}
	t.Fatal("no port is free")
	return ""
}

// sealKeyOf is a further made-up seal key, the same for one name.
func (c *cluster) sealKeyOf(name string) string {
	key := sha256.Sum256([]byte(name + c.sealKey))
	encoded := base64.StdEncoding.EncodeToString(key[:])
	c.provider.KeepSecret(encoded)
	return encoded
}

// start starts one replica with an environment made from nothing and a home of its own; more wins over it.
func (c *cluster) start(more ...string) *replica {
	c.t.Helper()
	r := &replica{public: freeAddress(c.t), ops: freeAddress(c.t), proxy: newDBProxy(c.t, c.database),
		output: &output{}, exited: make(chan struct{})}
	// Every replica reaches the stand-in by an address of its own, so that the test knows who called.
	stand := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		r.mu.Lock()
		r.sent = append(r.sent, request.URL.Path)
		r.mu.Unlock()
		c.provider.ServeHTTP(w, request)
	}))
	c.t.Cleanup(stand.Close)
	r.command = exec.Command(program, "serve")
	r.command.Env = []string{
		"HOME=" + c.t.TempDir(), "PATH=/usr/bin:/bin",
		"VIBEMON_TEST_PROVIDER=" + stand.URL,
		"DATABASE_URL=" + r.proxy.url,
		"VIBEMON_SEAL_KEYS=one:" + c.sealKey,
		"VIBEMON_CONFIG=" + c.config,
		"VIBEMON_POD_IP=127.0.0.1", "VIBEMON_PEER_LISTEN=127.0.0.1:0",
		"VIBEMON_LISTEN=" + r.public, "VIBEMON_OPS_LISTEN=" + r.ops,
		"VIBEMON_PUBLIC_URL=" + c.front.URL, "VIBEMON_INSECURE_COOKIE=true",
		"VIBEMON_OIDC_ISSUER=" + c.issuer.URL(), "VIBEMON_OIDC_CLIENT_ID=vibemon", "VIBEMON_OIDC_CLIENT_SECRET=made-up",
		"VIBEMON_SESSION_KEY=" + c.session, "VIBEMON_ADMIN_EMAILS=ada@example.com",
	}
	r.command.Env = append(r.command.Env, more...) // the last of a name counts
	r.command.Stdout, r.command.Stderr = r.output, r.output
	if err := r.command.Start(); err != nil {
		c.t.Fatal(err)
	}
	go func() { r.gone = r.command.Wait(); close(r.exited) }()
	c.t.Cleanup(r.end)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.replicas = append(c.replicas, r)
	return r
}

func (r *replica) end() {
	_ = r.command.Process.Kill()
	<-r.exited
}

func (r *replica) ended() bool {
	select {
	case <-r.exited:
		return true
	default:
		return false
	}
}

func (r *replica) signal(s syscall.Signal) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch s {
	case syscall.SIGSTOP:
		r.stopped = true
	case syscall.SIGCONT:
		r.stopped = false
	}
	_ = r.command.Process.Signal(s)
}

func (r *replica) frozen() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

var probe = &http.Client{Timeout: 500 * time.Millisecond, Transport: &http.Transport{DisableKeepAlives: true}}

// get answers the status and the body, 0 when nothing answers.
func get(url string) (int, string) {
	response, err := probe.Get(url)
	if err != nil {
		return 0, ""
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

func (r *replica) ready() bool {
	if r.ended() || r.frozen() {
		return false
	}
	status, _ := get("http://" + r.ops + "/readyz")
	return status == http.StatusOK
}

func (r *replica) active() bool {
	if r.ended() || r.frozen() {
		return false
	}
	_, text := get("http://" + r.ops + "/metrics")
	return strings.Contains(text, "\nvibemon_active 1\n")
}

func (c *cluster) all() []*replica {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*replica(nil), c.replicas...)
}

// activeOne is the active replica, but not except; nil when there is none.
func (c *cluster) activeOne(except *replica) *replica {
	for _, r := range c.all() {
		if r != except && r.active() {
			return r
		}
	}
	return nil
}

func (c *cluster) awaitActive(except *replica) *replica {
	c.t.Helper()
	var found *replica
	eventually(c.t, "another is active", func() bool { found = c.activeOne(except); return found != nil })
	return found
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	if !within(60*time.Second, done) {
		t.Fatalf("never: %s", what)
	}
}

// within tries done until it says yes or d has passed.
func within(d time.Duration, done func() bool) bool {
	for end := time.Now().Add(d); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			return false
		}
	}
	return true
}

var direct = &http.Transport{DisableKeepAlives: true}

// frontMark is the header of an answer that the service in front wrote itself.
const frontMark = "X-Test-Front"

// ServeHTTP is the service in front: it sends to the replicas that are ready, in turn, and to the next
// one when a connection is not made.
func (c *cluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	replicas := c.all()
	c.mu.Lock()
	c.turn++
	turn := c.turn
	c.mu.Unlock()
	for i := range replicas {
		to := replicas[(turn+i)%len(replicas)]
		if !to.ready() {
			continue
		}
		out := r.Clone(r.Context())
		out.URL.Scheme, out.URL.Host, out.RequestURI = "http", to.public, ""
		out.Body = io.NopCloser(bytes.NewReader(body))
		response, err := direct.RoundTrip(out)
		if err != nil {
			var refused *net.OpError
			if errors.As(err, &refused) && refused.Op == "dial" {
				continue
			}
			break
		}
		defer func() { _ = response.Body.Close() }()
		for name, values := range response.Header {
			w.Header()[name] = values
		}
		w.WriteHeader(response.StatusCode)
		_ = http.NewResponseController(w).Flush()
		if _, err := io.Copy(w, response.Body); err != nil {
			panic(http.ErrAbortHandler) // a cut answer stays cut
		}
		return
	}
	w.Header().Set(frontMark, "1")
	http.Error(w, "no replica", http.StatusBadGateway)
}

// signInBrowser signs a person of the identity provider in and answers their browser.
func (c *cluster) signInBrowser(subject string) *http.Client {
	c.t.Helper()
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, Timeout: 30 * time.Second}
	c.issuer.SignInNext(subject)
	response, err := browser.Get(c.front.URL + "/auth/login?return_to=/api/v1/me")
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if body, _ := io.ReadAll(response.Body); response.StatusCode != http.StatusOK || !strings.Contains(string(body), `"email"`) {
		c.t.Fatalf("sign-in: %d %s", response.StatusCode, body)
	}
	return browser
}

// api calls the API as the signed-in admin.
func (c *cluster) api(method, path string, body any, status int, into any) {
	c.t.Helper()
	c.call(c.browser, "", method, path, body, status, into)
}

func (c *cluster) call(client *http.Client, key, method, path string, body any, status int, into any) {
	c.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	request, _ := http.NewRequest(method, c.front.URL+path, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet {
		request.Header.Set("Idempotency-Key", uuid.NewString())
		request.Header.Set("Origin", c.front.URL)
	}
	if key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	response, err := client.Do(request)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, _ := io.ReadAll(response.Body)
	if response.StatusCode != status {
		c.t.Fatalf("%s %s: %d, want %d: %s", method, path, response.StatusCode, status, raw)
	}
	if into != nil {
		if err := json.Unmarshal(raw, into); err != nil {
			c.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
}

// withKey calls the API with the admin's key, as a client of the lease routes does.
func (c *cluster) withKey(method, path string, body any, status int, into any) {
	c.t.Helper()
	c.call(&http.Client{Timeout: 30 * time.Second}, c.key, method, path, body, status, into)
}

func (c *cluster) addAccount(name string) {
	c.t.Helper()
	account := map[string]any{"kind": "claude", "method": "login"}
	if c.codex {
		account = map[string]any{"kind": "codex", "method": "login", "credential": c.provider.SignInCodex(name), "email": name + "@example.com"}
	} else {
		account["credential"] = c.provider.SignIn(name)
	}
	c.api(http.MethodPost, "/api/v1/accounts", account, http.StatusCreated, nil)
}

func (c *cluster) order(names ...string) {
	c.t.Helper()
	kind, keys := "claude", names
	if c.codex {
		kind, keys = "codex", nil
		for _, name := range names {
			keys = append(keys, "codex:"+name+"@example.com")
		}
	}
	c.api(http.MethodPut, "/api/v1/order/"+kind, map[string]any{"keys": keys}, http.StatusNoContent, nil)
}

// reply is what a client got: status 0 is no answer or a cut one.
type reply struct {
	status     int
	account    string
	body       string
	replica502 bool // a replica, not the service in front, answered 502
}

var requestNumber struct {
	sync.Mutex
	n int
}

// send is one request of a session through the service; bearer is the API key when empty.
func (c *cluster) send(session, bearer, hold string) reply {
	return c.sendWith(session, bearer, hold, "")
}

// sendWith is send with the time the provider takes to the headers, the stand-in's own when empty.
func (c *cluster) sendWith(session, bearer, hold, think string) reply {
	return c.sendTo(c.front.URL, session, bearer, hold, think)
}

// sendTo is sendWith to one address, past the service in front: a replica's public port.
func (c *cluster) sendTo(base, session, bearer, hold, think string) reply {
	requestNumber.Lock()
	requestNumber.n++
	id := strconv.Itoa(requestNumber.n)
	requestNumber.Unlock()
	if bearer == "" {
		bearer = c.key
	}
	path, body := "/v1/messages", `{"model":"claude-sonnet-5-5","messages":[]}`
	if c.codex {
		path, body = "/backend-api/codex/responses", `{"model":"made-up-model","input":[],"stream":true}`
	}
	request, _ := http.NewRequest(http.MethodPost, base+path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+bearer)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Claude-Code-Session-Id", session)
	request.Header.Set("X-Test-Id", id)
	if hold != "" {
		request.Header.Set("X-Test-Hold", hold)
	}
	if think != "" {
		request.Header.Set("X-Test-Think", think)
	}
	response, err := (&http.Client{Timeout: 45 * time.Second}).Do(request)
	if err != nil {
		return reply{}
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		return reply{}
	}
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
		c.mu.Lock()
		c.unexpected = append(c.unexpected, "a client got "+strconv.Itoa(response.StatusCode)+": "+string(answer))
		c.mu.Unlock()
	}
	// The service in front marks what it answers itself; a 502 without the mark is a replica's.
	return reply{status: response.StatusCode, account: c.provider.AnsweredBy(id), body: string(answer),
		replica502: response.StatusCode == http.StatusBadGateway && response.Header.Get(frontMark) == ""}
}

// answers expects the session to be answered by the account.
func (c *cluster) answers(session, account string) {
	c.t.Helper()
	if got := c.send(session, "", ""); got.status != http.StatusOK || got.account != account {
		c.t.Errorf("session %s: %d by %q (%s), want 200 by %s", session, got.status, got.account, got.body, account)
	}
}

// gap is how long after began a new request of the session was first answered.
func (c *cluster) gap(began time.Time, session string) time.Duration {
	c.t.Helper()
	var last reply
	if !within(60*time.Second, func() bool { last = c.send(session, "", ""); return last.status == http.StatusOK }) {
		c.t.Fatalf("never: a new request is answered; the last answer: %d %s", last.status, last.body)
	}
	return time.Since(began).Round(100 * time.Millisecond)
}

func (c *cluster) count(query string, arguments ...any) (n int) {
	c.t.Helper()
	if err := c.rows.QueryRow(context.Background(), query, arguments...).Scan(&n); err != nil {
		c.t.Fatal(err)
	}
	return n
}
