package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// The Codex auth proxy: codex started with openai_base_url=http://127.0.0.1:6662/backend-api/codex
// sends its model traffic (/models, /responses) through here, and each request leaves with a pooled
// ChatGPT account's credentials instead of the user's own. The account is sticky while requests keep
// coming: a limit or a dead login moves it to the next one in exec's Codex order, and the request
// that hit the limit is sent again on that next account before codex sees anything. Only after an
// idle gap does the next request pick by pace again, so a running conversation is never moved to
// spread the usage.

const defaultCodexProxyAddr = "127.0.0.1:6662"

// codexIdleRepick is how long nothing may have been in flight before the next request picks its
// account afresh. Whether chatgpt.com accepts a conversation's encrypted reasoning items under an
// account other than the one that produced them is unverified, so a gap this long stands for the end
// of a conversation.
const codexIdleRepick = 10 * time.Minute

func codexProxyAddr() string {
	if a := os.Getenv("VIBEMON_CODEX_PROXY_ADDR"); a != "" {
		return a
	}
	return defaultCodexProxyAddr
}

var chatgptAPI = &url.URL{Scheme: "https", Host: "chatgpt.com"}

var errNoCodexAccount = errors.New("no pooled Codex account is usable (vibemon pick --kind codex)")

// codexAccount is one pooled login the proxy may send with.
type codexAccount struct {
	Key, Email, Home string
	// Spent: over exec's ceiling. The proxy does not start on such an account while another has
	// headroom, but it does not leave one for it either: only a failure or an idle gap moves the
	// sticky choice.
	Spent bool
}

// codexPool lists the accounts the proxy may use, in exec's Codex order with current, the sticky
// account, as the account in use: rank drops benched and logged-out accounts, and a second pass
// without a ceiling adds the ones over exec's ceiling, marked Spent. An account over its reserve's
// budget is in neither pass: a reserve is never the last resort.
func codexPool(current string) ([]codexAccount, error) {
	v, err := vaultLoader()
	if err != nil {
		return nil, err
	}
	p, st := loadPrefs(), readFleet()
	o := codexPick
	o.Current = current
	fresh, _, _ := rank(v, p, &st, o)
	o.Ceiling = math.Inf(1)
	usable, _, _ := rank(v, p, &st, o)
	pool := make([]codexAccount, 0, len(usable))
	listed := map[string]bool{}
	add := func(cs []candidate, spent bool) {
		for _, c := range cs {
			if a := c.Account; !listed[a.UUID] {
				pool, listed[a.UUID] = append(pool, codexAccount{Key: a.UUID, Email: a.Email, Home: codexHome(a.Email), Spent: spent}), true
			}
		}
	}
	add(fresh, false)
	add(usable, true)
	return pool, nil
}

type codexCreds struct {
	codexAccount
	token, accountID string
}

type codexProxy struct {
	pool func(current string) ([]codexAccount, error)
	now  func() time.Time
	next http.RoundTripper

	mu      sync.Mutex
	current codexCreds // the sticky account, with its token as read at
	at      time.Time
	benched map[string]time.Time // benches this process decided on, kept even if the ledger write fails

	// The exchanges holding an account, streams included, and when the last one ended. A lock of their
	// own: the end of a stream must not wait for another request's token refresh under mu.
	activity sync.Mutex
	inFlight int
	lastEnd  time.Time

	// For the dashboard: the sticky account's email, readable while mu is held for a refresh, and
	// what to call when an exchange starts or ends.
	sticky     atomic.Pointer[string]
	onActivity func()
}

// runningCodexProxy is the Codex proxy this process serves, nil while none listens.
var runningCodexProxy atomic.Pointer[codexProxy]

// live is the sticky account, "" before the first pick or after a bench, the exchanges in flight and
// when the last one ended.
func (p *codexProxy) live() (email string, inFlight int, lastEnd time.Time) {
	if e := p.sticky.Load(); e != nil {
		email = *e
	}
	p.activity.Lock()
	defer p.activity.Unlock()
	return email, p.inFlight, p.lastEnd
}

// setCurrent makes c the sticky account. Caller holds mu.
func (p *codexProxy) setCurrent(c codexCreds) {
	p.current = c
	p.sticky.Store(&c.Email)
}

// newCodexProxy forwards to upstream with the path unchanged and swaps Authorization and
// ChatGPT-Account-Id for the pooled account's. pool and now are the seams tests replace.
func newCodexProxy(upstream *url.URL, pool func(current string) ([]codexAccount, error), now func() time.Time) http.Handler {
	h, _ := codexProxyWith(upstream, pool, now)
	return h
}

// codexProxyWith is newCodexProxy with the proxy behind the handler, for tests that wait on it.
func codexProxyWith(upstream *url.URL, pool func(current string) ([]codexAccount, error), now func() time.Time) (http.Handler, *codexProxy) {
	p := &codexProxy{pool: pool, now: now, next: http.DefaultTransport, benched: map[string]time.Time{}}
	rp := &httputil.ReverseProxy{
		FlushInterval: -1, // SSE: each event goes out the moment it arrives
		Rewrite:       func(pr *httputil.ProxyRequest) { pr.SetURL(upstream) },
		Transport:     p,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			status := http.StatusBadGateway
			if errors.Is(err, errNoCodexAccount) {
				status = http.StatusServiceUnavailable
			}
			log.Printf("vibemon codex proxy: %s %s %d (%v)", r.Method, r.URL.Path, status, err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": "vibemon: " + err.Error()}})
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Any page in the browser can reach a loopback port, and this one spends a subscription: a
		// Host that is not ours is DNS rebinding.
		if !loopbackHost(r.Host, codexProxyAddr()) {
			http.Error(w, "unexpected Host", http.StatusForbidden)
			return
		}
		// A WebSocket stays on the account it opened with and carries a limit inside its frames,
		// where no switch can reach it. 426 is the answer codex takes as "use HTTP" for the rest of
		// the session (core/src/client.rs), and over HTTP every turn is a request of its own.
		if r.Header.Get("Upgrade") != "" {
			log.Printf("vibemon codex proxy: %s %s %d (WebSocket refused, codex falls back to HTTP)", r.Method, r.URL.Path, http.StatusUpgradeRequired)
			http.Error(w, "use HTTP", http.StatusUpgradeRequired)
			return
		}
		rp.ServeHTTP(w, r)
	}), p
}

// RoundTrip counts the exchange as in flight from the moment it holds an account until the
// ReverseProxy has closed its response body, streamed to the end or cut off.
func (p *codexProxy) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, end, err := p.exchange(req)
	if err != nil {
		end()
		return nil, err
	}
	resp.Body = closeHook{resp.Body, end}
	return resp, nil
}

// claim marks an exchange as one that holds an account and reports whether the proxy was idle before
// it: no other exchange holding one, and the last one over for codexIdleRepick. Caller holds p.mu, so
// the decision and the pick it leads to are one step: of two requests after a gap, the first to pick
// re-picks and the second follows it. end releases the claim, once however often it is called.
func (p *codexProxy) claim(now time.Time) (idle bool, end func()) {
	p.activity.Lock()
	defer p.activity.Unlock()
	idle = p.inFlight == 0 && !p.lastEnd.IsZero() && now.Sub(p.lastEnd) >= codexIdleRepick
	p.inFlight++
	p.active()
	return idle, sync.OnceFunc(func() {
		p.activity.Lock()
		defer p.activity.Unlock()
		p.inFlight--
		p.lastEnd = p.now()
		p.active()
	})
}

func (p *codexProxy) active() {
	if p.onActivity != nil {
		p.onActivity()
	}
}

// closeHook runs done when the body is closed.
type closeHook struct {
	io.ReadCloser
	done func()
}

func (h closeHook) Close() error {
	err := h.ReadCloser.Close()
	h.done()
	return err
}

// exchange sends one request with the sticky account, or after an idle gap with the one the pool
// ranks first (first), and, when the answer is a usage limit or a rejected token, once more with
// whatever replaces it. Every retry decision is made on the status line, before the response goes
// back to the ReverseProxy, so nothing has reached codex yet; a stream that fails after its 200 is
// codex's to handle. end releases the exchange's claim on an account.
func (p *codexProxy) exchange(req *http.Request) (resp *http.Response, end func(), err error) {
	end = func() {}
	body, replay, err := keepBody(req)
	if err != nil {
		return nil, end, err
	}
	c, end, err := p.first()
	if err != nil {
		return nil, end, err
	}
	resp, err = p.send(req, body, replay, c)
	if err != nil {
		return nil, end, err
	}
	note := ""
	var next codexCreds
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		until, reason, limited := codexLimit(resp, peekBody(resp), p.now())
		if !limited {
			break // a throttle: codex backs off and asks again by itself (rule 4)
		}
		p.bench(c.codexAccount, until, reason)
		note = fmt.Sprintf("%s: %s, benched until %s", c.Email, reason, until.Local().Format("02.01. 15:04"))
		next, err = p.creds(codexCreds{})
	case http.StatusUnauthorized:
		note = c.Email + ": token rejected"
		next, err = p.creds(c)
	}
	if note != "" {
		var again string
		var sent bool
		resp, again, sent = sendAgain(resp, replay, err, func() (*http.Response, error) { return p.send(req, body, replay, next) })
		if sent {
			c = next
		}
		note = " (" + note + again + ")"
	}
	log.Printf("vibemon codex proxy: %s %s %d as %s%s", req.Method, req.URL.Path, resp.StatusCode, c.Email, note)
	return resp, end, nil
}

func (p *codexProxy) send(req *http.Request, body []byte, replay bool, c codexCreds) (*http.Response, error) {
	out := outgoing(req, body, replay)
	out.Header.Set("Authorization", "Bearer "+c.token)
	out.Header.Set("ChatGPT-Account-Id", c.accountID)
	return p.next.RoundTrip(out)
}

// first is the account an exchange starts on, picked afresh when the proxy was idle (claim).
func (p *codexProxy) first() (codexCreds, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	idle, end := p.claim(now)
	c, err := p.credsLocked(codexCreds{}, idle, now)
	return c, end, err
}

// creds is the account to send again with after a limit or a rejected token.
func (p *codexProxy) creds(rejected codexCreds) (codexCreds, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.credsLocked(rejected, false, p.now())
}

// credsLocked returns the account to send with. rejected, when set, is what upstream has just
// answered 401 to: that account is refreshed (or picks up what codex refreshed meanwhile) before it
// is used again. repick drops the sticky account's claim to go first (order). p.mu is held across
// the reads and a refresh on purpose: a burst waits for one keychain read and one refresh instead of
// starting one each.
func (p *codexProxy) credsLocked(rejected codexCreds, repick bool, now time.Time) (codexCreds, error) {
	if !repick && rejected.token == "" && p.current.token != "" && now.Sub(p.at) < proxyTokenTTL && !codexTokenStale(p.current.token, now) {
		return p.current, nil
	}
	pool, err := p.pool(p.current.Key)
	if err != nil {
		return codexCreds{}, err
	}
	for _, a := range p.order(pool, now, repick) {
		stale := ""
		if a.Key == rejected.Key {
			stale = rejected.token
		}
		c, err := p.load(a, stale, now)
		if errors.Is(err, errNeedsReauth) {
			log.Printf("vibemon codex proxy: %s needs a new login: %v", a.Email, err)
			p.benchLocked(a, now.Add(24*time.Hour), "login rejected: vibemon codex add "+a.Email)
			continue
		}
		if err != nil {
			return codexCreds{}, err
		}
		if repick && p.current.Key != "" && p.current.Key != a.Key {
			log.Printf("vibemon codex proxy: idle for %s, moving from %s to %s", codexIdleRepick, p.current.Email, a.Email)
		}
		p.setCurrent(c)
		p.at = now
		return c, nil
	}
	return codexCreds{}, errNoCodexAccount
}

// order puts the sticky account first, then the rest with headroom, then the spent ones, which still
// beat refusing the request outright. After an idle gap (repick) the sticky account has no place of
// its own: the pool's order holds, where rank keeps it first unless another account is clearly
// further behind its schedule (stayPut).
func (p *codexProxy) order(pool []codexAccount, now time.Time, repick bool) []codexAccount {
	var first, rest, spent []codexAccount
	for _, a := range pool {
		switch until, ok := p.benched[a.Key]; {
		case ok && now.Before(until):
		case a.Key == p.current.Key && !repick:
			first = append(first, a)
		case a.Spent:
			spent = append(spent, a)
		default:
			rest = append(rest, a)
		}
	}
	return append(append(first, rest...), spent...)
}

// load reads an account's token and refreshes it when it is about to expire or is the one upstream
// just rejected.
func (p *codexProxy) load(a codexAccount, rejected string, now time.Time) (codexCreds, error) {
	auth, err := readCodexAuth(a.Home)
	if err == nil && (auth.Tokens.AccessToken == rejected || codexTokenStale(auth.Tokens.AccessToken, now)) {
		auth, err = refreshCodexAuth(a.Home, auth.Tokens.AccessToken, now)
	}
	if err != nil {
		return codexCreds{}, err
	}
	return codexCreds{codexAccount: a, token: auth.Tokens.AccessToken, accountID: auth.Tokens.AccountID}, nil
}

func (p *codexProxy) bench(a codexAccount, until time.Time, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.benchLocked(a, until, reason)
}

// benchLocked records a bench the same way exec does, so pick, exec and the panel see it too, and
// drops the sticky choice if it was this account.
func (p *codexProxy) benchLocked(a codexAccount, until time.Time, reason string) {
	p.benched[a.Key] = until
	benchAccount(a.Key, until, reason)
	if p.current.Key == a.Key {
		p.setCurrent(codexCreds{})
	}
}

// codexLimit reads a 429 the way codex does (codex-api/src/api_bridge.rs, codex 0.163.0): an error
// of type usage_limit_reached names its reset as resets_at in unix seconds. Any 429 is a limit
// except a plain throttle, which codex backs off from by itself and which says nothing about the
// account's headroom. The bench runs as limitBench says.
func codexLimit(resp *http.Response, body []byte, now time.Time) (until time.Time, reason string, ok bool) {
	if resp.StatusCode != http.StatusTooManyRequests {
		return time.Time{}, "", false
	}
	var e struct {
		Error struct {
			Type     string `json:"type"`
			Code     string `json:"code"`
			ResetsAt int64  `json:"resets_at"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	if e.Error.Type == "rate_limit_exceeded" || e.Error.Code == "rate_limit_exceeded" {
		return time.Time{}, "", false
	}
	switch errorCode(body) {
	case "usage_not_included":
		reason = "usage not included in the plan"
	case "insufficient_quota":
		reason = "no quota left"
	default:
		reason = "usage limit"
	}
	return limitBench(e.Error.ResetsAt, resp, now), reason, true
}

// peekBody reads the start of a response body for classification and leaves the whole body in
// place for codex, which shows the error's own message.
func peekBody(resp *http.Response) []byte {
	head, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), resp.Body), resp.Body}
	return head
}

// serveCodexProxy runs the Codex auth proxy until its listener fails.
func serveCodexProxy() error {
	ln, err := net.Listen("tcp", codexProxyAddr())
	if err != nil {
		return fmt.Errorf("codex auth proxy not started: %w", err)
	}
	log.Printf("vibemon: codex auth proxy on http://%s", ln.Addr())
	h, p := codexProxyWith(chatgptAPI, codexPool, time.Now)
	p.onActivity = webWake
	runningCodexProxy.Store(p)
	defer runningCodexProxy.Store(nil)
	if err := http.Serve(ln, h); err != nil {
		return fmt.Errorf("codex auth proxy stopped: %w", err)
	}
	return nil
}
