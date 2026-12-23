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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The auth proxy: Claude Code sessions started with ANTHROPIC_BASE_URL=http://127.0.0.1:6661 send
// every API request through here, and each one leaves with the active account's token. Claude Code
// memoizes its token in-process and re-reads the keychain only on its own refresh, a 401 or a
// credentials-file change, so without the proxy a switch never reaches a session already running.
// When upstream refuses the active account for a usage limit, the proxy benches it, makes the next
// account in the order the active one and sends the request again, before the session sees anything.

const defaultProxyAddr = "127.0.0.1:6661"

func proxyAddr() string {
	if a := os.Getenv("VIBEMON_PROXY_ADDR"); a != "" {
		return a
	}
	return defaultProxyAddr
}

var anthropicAPI = &url.URL{Scheme: "https", Host: "api.anthropic.com"}

// A request burst (a turn fans out into several calls) shares one keychain read; a switch reaches
// the next request after at most this long. A var for tests.
var proxyTokenTTL = 5 * time.Second

type proxyCreds struct {
	token string
	email string // for the log line
	uuid  string // the account, so a limit on it can be told from one on a token refreshed since
	// parked: a session's account that is not the active login, its token from the vault. A limit on
	// it benches it and leaves the keychain alone.
	parked bool
}

// activeCreds reads the token Claude Code is logged in with. Read-only (rule 3): an expired token
// goes out as it is, upstream answers 401, the session refreshes it and writes the keychain, and the
// cache drops it on that same 401.
//
// A switch writes the keychain first and patches ~/.claude.json, which names the token's account,
// second, and nothing here takes its lock. So the identity is read before and after the token: when
// both agree, the token is at least as new as the identity, and a read that straddled a switch
// (token of the old account, identity of the new one, which would bench the new account for the old
// one's limit) is read again.
func activeCreds() (proxyCreds, error) {
	for range 3 {
		before := claudeIdentity()
		o, err := ccOAuth()
		if err != nil {
			return proxyCreds{}, err
		}
		if id := claudeIdentity(); id == before {
			return proxyCreds{token: o.AccessToken, email: id.Email, uuid: id.UUID}, nil
		}
	}
	return proxyCreds{}, errors.New("Claude Code's account changed during every read")
}

type identity struct {
	Email string `json:"emailAddress"`
	UUID  string `json:"accountUuid"`
}

func claudeIdentity() identity {
	var id identity
	_, raw := readClaudeJSONIdentity()
	_ = json.Unmarshal(raw, &id)
	return id
}

// ttlCache keeps what read returned for proxyTokenTTL.
type ttlCache[T any] struct {
	read func() (T, error)
	mu   sync.Mutex
	v    T
	at   time.Time // zero while empty
}

// get holds the lock across the read on purpose: a burst waits for one security(1) call instead of
// starting one each.
func (c *ttlCache[T]) get() (T, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < proxyTokenTTL {
		return c.v, nil
	}
	v, err := c.read()
	if err != nil {
		var zero T
		return zero, err
	}
	c.v, c.at = v, time.Now()
	return v, nil
}

func (c *ttlCache[T]) invalidate() {
	c.mu.Lock()
	c.at = time.Time{}
	c.mu.Unlock()
}

// moveOnFunc is what the proxy does once upstream refuses limited, the active account, for a usage
// limit: bench it until the reset and make another account the active one (moveOffLimit), or say
// why not. earlier are the accounts this request was refused on before; they are not switched to
// again, whatever their benches say by now.
type moveOnFunc func(limited proxyCreds, earlier []proxyCreds, until time.Time, reason string) error

type authProxy struct {
	cache  *ttlCache[proxyCreds]
	moveOn moveOnFunc
	next   http.RoundTripper
	hooks  proxyHooks
	// sessions keeps each Claude Code session on one account (sessions.go); nil serves every request
	// as the active login. pool is what it assigns from.
	sessions *sessionBook
	pool     *ttlCache[poolView]
	// refreshWait holds back a parked token's refresh after one failed (rule 4): the unexpired token
	// is sent meanwhile, and an expired one keeps its account from being placed until then.
	refreshMu   sync.Mutex
	refreshWait backoffs
	// unknownToken is the last keychain token the vault held for no account, checked once against a
	// fresh view (activeKey).
	unknownMu    sync.Mutex
	unknownToken string
	// lastNotice keeps a refusal from posting the same notice for every request.
	noticeMu   sync.Mutex
	lastNotice string
	noticeAt   time.Time
	// moving lets one request at a time act on a limit: requests refused together all carry the
	// same account, and only the first may move off it.
	moving sync.Mutex
}

// proxyHooks is what the auth proxy asks of a monitor in the same process: what a limit on the login
// does (moveOn) and where a notice goes. Either may be nil.
type proxyHooks struct {
	moveOn moveOnFunc
	notify func(string)
	// watch sees every request pass, for the dashboard's live sessions; nil watches nothing.
	watch *sessionWatch
}

// newAuthProxy forwards everything to upstream unchanged except the credentials: Authorization
// becomes the active account's token and x-api-key goes, because it would outrank the bearer.
// anthropic-beta stays as sent; Claude Code adds the oauth beta itself. read and hooks are the seams
// tests replace; sessions turns session affinity on.
func newAuthProxy(upstream *url.URL, read func() (proxyCreds, error), hooks proxyHooks, sessions *sessionBook) http.Handler {
	p := &authProxy{cache: &ttlCache[proxyCreds]{read: read}, moveOn: hooks.moveOn, hooks: hooks, next: http.DefaultTransport,
		sessions: sessions, pool: &ttlCache[poolView]{read: func() (poolView, error) { return poolReader() }}}
	rp := &httputil.ReverseProxy{
		FlushInterval: -1, // SSE: each event goes out the moment it arrives
		Rewrite:       func(pr *httputil.ProxyRequest) { pr.SetURL(upstream) },
		Transport:     p,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			var ans proxyAnswer
			if errors.As(err, &ans) {
				log.Printf("vibemon proxy: %s %s %d (%v)", r.Method, r.URL.Path, ans.status(), err)
				if _, full := ans.(*allReservedError); full {
					p.notice(err.Error())
				}
				ans.write(w)
				return
			}
			log.Printf("vibemon proxy: %s %s %d (%v)", r.Method, r.URL.Path, http.StatusBadGateway, err)
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	watched := hooks.watch.wrap(rp)
	// Any page in the browser can reach a loopback port, and this one spends a subscription: a Host
	// that is not ours is DNS rebinding.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host, proxyAddr()) {
			http.Error(w, "unexpected Host", http.StatusForbidden)
			return
		}
		watched.ServeHTTP(w, r)
	})
}

// RoundTrip sends one request with its account's token, the session's (sessionCreds) or, without a
// session id, the active login's, and each time upstream refuses that account for a usage limit,
// again on the account that replaces it, until one answers or none is left. Every pass benches one
// account and an account refused once is not tried again, so there are at most as many passes as
// accounts (moveOffLimit stops at that count as well). A 401 on a parked account's token gets that
// account a new token once, or the same one again when none comes of it (renewRejected), and the
// request goes out again on it; only a login the refresh finds dead, or a second 401 on that account,
// moves the request on, once, without a bench. The decision is made on the status line, before
// the response goes back to the ReverseProxy, so nothing has reached the session yet. When the
// keychain read fails, the client's own credentials go out and nothing is retried.
//
// Inside the proxy the active login is its token, never the uuid ~/.claude.json gives it: a read
// can pair the keychain's new token with the identity of the account before (activeCreds), and only
// the token says what upstream refused. A token Claude Code refreshed meanwhile then reads as
// another account, which the next pass attributes by token again.
func (p *authProxy) RoundTrip(req *http.Request) (*http.Response, error) {
	body, replay, err := keepBody(req)
	if err != nil {
		return nil, err
	}
	id := ""
	if p.sessions != nil {
		id = sessionID(req)
	}
	// The model decides which per-model window gates the request. A body too large to keep names
	// none here, and every such window gates, as before.
	model := modelFamily(requestModel(body))
	c, readErr := p.creds(id, model)
	var ans proxyAnswer
	if errors.As(readErr, &ans) {
		return nil, readErr
	}
	resp, err := p.send(req, body, replay, c)
	if err != nil {
		return nil, err
	}
	note := ""
	var refused []proxyCreds
	renewed, moved := map[string]bool{}, false
attempts:
	for readErr == nil {
		var next proxyCreds
		var err error
		sameAccount := false // a rejected token renewed, the request goes out on the same account again
		switch until, reason, limited := claudeLimit(resp, time.Now()); {
		case limited:
			note += fmt.Sprintf("; %s: %s, benched until %s", c.email, reason, until.Local().Format("02.01. 15:04"))
			next, err = p.afterLimit(id, model, c, refused, until, reason)
		case resp.StatusCode == http.StatusUnauthorized && c.parked && !moved:
			p.cache.invalidate()
			p.pool.invalidate()
			note += "; " + c.email + ": token rejected"
			if !renewed[c.uuid] {
				renewed[c.uuid] = true
				if next, sameAccount = p.renewRejected(c); sameAccount {
					break // out of the switch: the request goes out again on the same account
				}
			}
			moved = true
			next, err = p.sessionCreds(id, model, keysOf(append(refused, c)))
		case resp.StatusCode == http.StatusUnauthorized:
			p.cache.invalidate()
			p.pool.invalidate()
			break attempts
		default:
			break attempts
		}
		if !sameAccount {
			refused = append(refused, c)
		}
		if errors.As(err, &ans) {
			// The proxy answers itself (the login held back by its reserve, or the session's account
			// out of sight for a moment), not with the 429 of the account refused before.
			resp.Body.Close()
			log.Printf("vibemon proxy: %s %s: %s", req.Method, req.URL.Path, strings.TrimPrefix(note, "; "))
			return nil, err
		}
		if err == nil && !sameAccount && slices.ContainsFunc(refused, func(r proxyCreds) bool { return r.token == next.token }) {
			err = fmt.Errorf("%s was refused already", next.email)
		}
		var again string
		var sent bool
		resp, again, sent = sendAgain(resp, replay, err, func() (*http.Response, error) { return p.send(req, body, replay, next) })
		note += again
		if !sent {
			break
		}
		c = next
	}
	if note != "" {
		note = " (" + strings.TrimPrefix(note, "; ") + ")"
	}
	who := "as " + c.email
	switch {
	case readErr != nil:
		who = fmt.Sprintf("with the client's own credentials (%v)", readErr)
	case c.email == "":
		who = "as the active account"
	}
	if id != "" {
		who += " for session " + shortID(id)
	}
	log.Printf("vibemon proxy: %s %s %d %s%s", req.Method, req.URL.Path, resp.StatusCode, who, note)
	return resp, nil
}

// send makes one attempt. Zero creds (the keychain read failed) leave the client's own in place.
func (p *authProxy) send(req *http.Request, body []byte, replay bool, c proxyCreds) (*http.Response, error) {
	out := outgoing(req, body, replay)
	if c.token != "" {
		out.Header.Set("Authorization", "Bearer "+c.token)
		out.Header.Del("X-Api-Key")
	}
	return p.next.RoundTrip(out)
}

// creds is what a request for model goes out with: its session's account, or for a request without
// a session id the active login, which its reserve may forbid (loginCreds).
func (p *authProxy) creds(session, model string) (proxyCreds, error) {
	if session != "" {
		return p.sessionCreds(session, model, nil)
	}
	active, err := p.cache.get()
	if err != nil || p.sessions == nil {
		return active, err
	}
	view, err := p.pool.get()
	if err != nil {
		return active, nil
	}
	return p.loginCreds(active, holder(view.v, active), view.forModel(model))
}

// requestModel is the model a Messages API request body asks for, "" when it names none. The decoder
// walks the top-level keys and stops at "model", which Claude Code writes first, so a body of
// megabytes is not read to its end.
func requestModel(body []byte) string {
	dec := json.NewDecoder(bytes.NewReader(body))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return ""
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return ""
		}
		if key == "model" {
			var model string
			if dec.Decode(&model) != nil {
				return ""
			}
			return model
		}
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return ""
		}
	}
	return ""
}

// loginCreds is what a request that runs on the login goes out with (one without a session id, or a
// session with no account to be placed on): the login, judged itself, listed in the order or not,
// unless it is over its reserve's budget and not held by hand. The reserve is hard, so the proxy
// then answers the request itself. A login benched or at its real limit goes upstream as before, and
// the 429 that comes back moves it.
func (p *authProxy) loginCreds(active proxyCreds, activeKey string, view poolView) (proxyCreds, error) {
	login, reserved := view.reserveOnly(activeKey)
	if reserved && !view.st.heldByHand(activeKey) {
		until, claim := firstReturn(append(slices.Clone(view.skipped), login), time.Now())
		return proxyCreds{}, &allReservedError{until: until, claim: claim}
	}
	return active, nil
}

// firstReturn is when the first passed-over account comes back, and the window that brings it back
// in the API's terms: five_hour or seven_day. A bench names no window; one ending within five hours
// is taken for the session's.
func firstReturn(skipped []candidate, now time.Time) (until time.Time, claim string) {
	var first *candidate
	for i := range skipped {
		if c := &skipped[i]; !c.Until.IsZero() && (first == nil || c.Until.Before(first.Until)) {
			first = c
		}
	}
	if first == nil {
		return time.Time{}, "seven_day"
	}
	claim = first.window
	if claim == "" {
		claim = "seven_day"
		if first.Until.Sub(now) <= sessionLength {
			claim = "five_hour"
		}
	}
	return first.Until, claim
}

// proxyAnswer is an error the proxy answers itself, in Anthropic's error shape, instead of sending the
// request.
type proxyAnswer interface {
	error
	status() int
	write(w http.ResponseWriter)
}

// sessionUnavailableError: the account a session runs on cannot be told just now (the vault or the
// keychain could not be read). Sending the request on another account would move the session and
// take its reasoning, so the proxy answers 503, which Claude Code retries.
type sessionUnavailableError struct{ err error }

func (e *sessionUnavailableError) Error() string {
	return "vibemon: the account this session runs on cannot be read just now (" + e.err.Error() + "); try again"
}

func (e *sessionUnavailableError) status() int { return http.StatusServiceUnavailable }

func (e *sessionUnavailableError) write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error",
		"error": map[string]string{"type": "api_error", "message": e.Error()}})
}

// allReservedError: every account is at its limit or its reserve, and the login is held back by its
// reserve. claim is the window of the first return.
type allReservedError struct {
	until time.Time
	claim string
}

func (e *allReservedError) Error() string {
	msg := "vibemon: every Claude account is at its limit or its reserve"
	if !e.until.IsZero() {
		msg += "; the first one comes back " + e.until.Local().Format("02.01.2006 15:04")
	}
	return msg
}

func (e *allReservedError) status() int { return http.StatusTooManyRequests }

// write answers the way Anthropic refuses an account for a usage limit, so Claude Code shows the
// refusal instead of retrying it as a throttle (claudeLimit is how it tells them apart): 429, status
// rejected, the reset in unix seconds and the window as the representative claim, an error of type
// rate_limit_error carrying the message, and no Retry-After, which would have a client wait days.
// It goes straight to the client: the proxy never reads its own answer as an upstream refusal, so it
// benches nothing.
func (e *allReservedError) write(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
	if !e.until.IsZero() {
		h.Set("Anthropic-Ratelimit-Unified-Reset", strconv.FormatInt(e.until.Unix(), 10))
	}
	h.Set("Anthropic-Ratelimit-Unified-Representative-Claim", e.claim)
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error",
		"error": map[string]string{"type": "rate_limit_error", "message": e.Error()}})
}

// notice shows msg in the panel (or the journal), at most once a minute while it stays the same.
func (p *authProxy) notice(msg string) {
	if p.hooks.notify == nil {
		return
	}
	p.noticeMu.Lock()
	defer p.noticeMu.Unlock()
	if msg == p.lastNotice && time.Since(p.noticeAt) < time.Minute {
		return
	}
	p.lastNotice, p.noticeAt = msg, time.Now()
	p.hooks.notify(msg)
}

// afterLimit returns the account to send again with, now that limited was refused. Requests refused
// together queue here, one at a time. When limited is the active login, moveOn decides under the
// vault lock, by the refused token, whether it is still Claude Code's account: the first request
// moves off it, the rest find it moved already and only bench it again, so a burst costs one
// switch, not a walk through every account. A parked account is only benched and the keychain stays
// as it is, unless the account has become the login since the request left (loginNow). A session
// then goes to the account it is placed on next, its other sessions on their own next request.
func (p *authProxy) afterLimit(session, model string, limited proxyCreds, earlier []proxyCreds, until time.Time, reason string) (proxyCreds, error) {
	p.moving.Lock()
	defer p.moving.Unlock()
	switch {
	case limited.parked && !loginNow(limited.uuid):
		benchAccount(limited.uuid, benchFloor(until, time.Now()), reason)
	case p.moveOn == nil:
		return proxyCreds{}, errNoClaudeAccount
	default:
		if err := p.moveOn(limited, earlier, until, reason); err != nil {
			return proxyCreds{}, err
		}
		p.cache.invalidate()
	}
	if session != "" {
		p.pool.invalidate()
		return p.sessionCreds(session, model, keysOf(append(earlier, limited)))
	}
	cur, err := p.cache.get()
	if err == nil && cur.token == limited.token {
		err = errors.New("the switch did not reach Claude Code's credentials")
	}
	return cur, err
}

// loginNow reports, under vault.lock, whether key is Claude Code's login at this moment. A keychain
// that cannot be read says no: nothing could be switched then anyway.
func loginNow(key string) bool {
	unlock := lockVault()
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return false
	}
	cc, err := ccOAuth()
	return err == nil && activeKeyOf(v, cc) == key
}

// keysOf is the accounts a request went out as.
func keysOf(cs []proxyCreds) []string {
	keys := make([]string, 0, len(cs))
	for _, c := range cs {
		keys = append(keys, c.uuid)
	}
	return keys
}

// claudeLimit reads a 429 the way Claude Code does (2.1.316). Its rate limiter reports on every
// response in anthropic-ratelimit-unified-* headers: -status (allowed, allowed_warning, rejected),
// -reset (unix seconds, the binding window's reset) and -representative-claim (which window:
// five_hour, seven_day, seven_day_opus, ...). Claude Code retries a 429 only when it carries neither
// the claim nor an overage status (a throttle), and shows any other as "You've hit your weekly limit
// · resets ...", built from these headers; the body is a rate_limit_error either way. A real one, as
// a session recorded it on 31.10.2026: status rejected, reset 1793718000, claim seven_day,
// overage-status rejected, overage-disabled-reason org_level_disabled. Only status rejected moves
// the account: the limiter refuses it until the reset. Anything else is Claude Code's to handle.
func claudeLimit(resp *http.Response, now time.Time) (until time.Time, reason string, ok bool) {
	h := resp.Header
	if resp.StatusCode != http.StatusTooManyRequests || h.Get("Anthropic-Ratelimit-Unified-Status") != "rejected" {
		return time.Time{}, "", false
	}
	reset, _ := strconv.ParseFloat(h.Get("Anthropic-Ratelimit-Unified-Reset"), 64)
	return limitBench(int64(math.Round(reset)), resp, now), limitName(h.Get("Anthropic-Ratelimit-Unified-Representative-Claim")), true
}

// limitName says which window a claim is, the way the panel names them. The claim is the provider's text: one that
// is not listed here is not repeated.
func limitName(claim string) string {
	switch claim {
	case "five_hour":
		return "5h limit"
	case "seven_day":
		return "weekly limit"
	case "seven_day_opus", "seven_day_sonnet":
		return claim + " limit"
	}
	return "usage limit"
}

// moveOffLimit benches the Claude account upstream has just refused for a limit (limited, the
// credentials the request went out with) and, when it is still Claude Code's account, makes the
// first account the order ranks usable the active one (switchPick, takeOver: rules 1 to 3 hold
// through switchTo). It refuses to leave a login the vault does not hold, whose refresh token would
// be lost. notice says what happened, for the panel or the log; to is nil when nothing was switched.
//
// Which account was refused is decided here, under the vault lock every switch holds, so the
// keychain and ~/.claude.json agree: Claude Code's current token, else the vault account holding
// that token (switchTo re-captured it when it moved off), else the account limited names. Only the
// first is still active; the others were moved off already and are benched all the same, so the
// order does not offer them again before the next poll shows them spent.
//
// This token decision is what catches the read activeCreds cannot: the keychain's new token with
// ~/.claude.json still naming the account before. It is not redundant with the uuid.
//
// earlier, the accounts the same request was refused on before, are never switched to again. A
// request refused on as many accounts as there are stops here even when the tokens it saw were
// all different (Claude Code refreshing in between), which keeps the proxy's loop bounded.
func moveOffLimit(limited proxyCreds, earlier []proxyCreds, until time.Time, reason string) (to *Account, notice string, err error) {
	unlock := lockVault()
	defer unlock()
	until = benchFloor(until, time.Now()) // after the wait for the lock, which a poll can hold for long
	v, err := loadVault()
	if err != nil {
		return nil, "", err
	}
	cc, err := ccOAuth()
	if err != nil {
		return nil, "", err
	}
	active, refused := activeUUID(v), holder(v, limited)
	switch {
	case limited.token != cc.AccessToken && (refused == "" || refused != active):
		if refused != "" {
			benchAccount(refused, until, reason)
		}
		claude := 0
		for _, a := range v {
			if a.kind() == kindClaude {
				claude++
			}
		}
		if len(earlier) >= claude {
			return nil, "", errNoClaudeAccount
		}
		return nil, "", nil
	case active == "":
		err = errors.New("the active login is not captured (vibemon capture), switching away would lose it")
		return nil, fmt.Sprintf("%s hit its %s: %v.", limited.email, reason, err), err
	}
	from := v[active]
	benchAccount(active, until, reason)
	head := fmt.Sprintf("%s hit its %s (benched until %s)", from.Email, reason, until.Local().Format("02.01. 15:04"))
	o := switchPick
	for _, c := range earlier {
		if k := holder(v, c); k != "" {
			o.Exclude = append(o.Exclude, v[k].Email)
		}
	}
	st := readFleet()
	ranked, _, _ := rank(v, loadPrefs(), &st, o)
	// The refused account never takes over from itself, whatever the ledger write did.
	run := slices.DeleteFunc(ranked, func(c candidate) bool { return c.Account.UUID == active })
	if to, err = takeOver(v, active, run); err == nil && to == nil {
		err = errNoClaudeAccount
	}
	if err != nil {
		return nil, fmt.Sprintf("%s and could not be switched away from: %v.", head, err), err
	}
	return to, fmt.Sprintf("%s: switched to %s. %s", head, to.Email, switchHint), nil
}

// holder is the vault account a request's credentials belong to: the one holding that token
// (switchTo re-captured it when it moved off), else the one c names, else none.
func holder(v Vault, c proxyCreds) string {
	for k, a := range v {
		if a.OAuth.AccessToken == c.token {
			return k
		}
	}
	if _, ok := v[c.uuid]; ok {
		return c.uuid
	}
	return ""
}

// moveOnLimit is moveOffLimit for a proxy with no monitor in the process (vibemon proxy): the
// notice goes to the log.
func moveOnLimit(limited proxyCreds, earlier []proxyCreds, until time.Time, reason string) error {
	_, notice, err := moveOffLimit(limited, earlier, until, reason)
	if notice != "" {
		log.Printf("vibemon proxy: %s", notice)
	}
	return err
}

// viaProxy reports whether a base URL routes through the proxy listening on addr.
func viaProxy(base, addr string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	_, port, _ := net.SplitHostPort(addr)
	return u.Port() == port && loopbackHost(u.Host, addr)
}

// serveProxy runs the auth proxy until its listener fails. hooks connect it to a monitor in the same
// process; sessions keeps each session on its account.
func serveProxy(hooks proxyHooks, sessions *sessionBook) error {
	ln, err := net.Listen("tcp", proxyAddr())
	if err != nil {
		return fmt.Errorf("auth proxy not started: %w", err)
	}
	log.Printf("vibemon: auth proxy on http://%s", ln.Addr())
	if err := http.Serve(ln, newAuthProxy(anthropicAPI, activeCreds, hooks, sessions)); err != nil {
		return fmt.Errorf("auth proxy stopped: %w", err)
	}
	return nil
}

// --- shared by both proxies: one request sent again on another account --------------------------

// A request body up to this size is kept for a second attempt on another account. codex sends its
// context zstd-compressed, and the Messages API refuses a request above 32 MB, so a body beyond it
// is rare. A var for tests.
var retryBodyMax int64 = 32 << 20

// keepBody reads a request body into memory so it can be sent a second time. Above retryBodyMax it
// puts back a reader that streams the rest instead, and replay is false.
func keepBody(req *http.Request) (body []byte, replay bool, err error) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, true, nil
	}
	body, err = io.ReadAll(io.LimitReader(req.Body, retryBodyMax+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(body)) > retryBodyMax {
		req.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), req.Body), req.Body}
		return nil, false, nil
	}
	req.Body.Close()
	return body, true, nil
}

// outgoing is one attempt at req: a copy carrying the kept body, so the same request can go out
// twice.
func outgoing(req *http.Request, body []byte, replay bool) *http.Request {
	out := req.Clone(req.Context())
	if replay {
		out.Body, out.ContentLength, out.TransferEncoding = nil, int64(len(body)), nil
		if body != nil {
			out.Body = io.NopCloser(bytes.NewReader(body))
		}
	}
	return out
}

// sendAgain replaces first, an answer nothing has read yet, with a second attempt when there can be
// one: the body was kept, and err, the search for what to send it with, came back empty. again is
// what happened, for the log line; sent says whether the second answer is the one going back.
func sendAgain(first *http.Response, replay bool, err error, send func() (*http.Response, error)) (resp *http.Response, again string, sent bool) {
	switch {
	case !replay:
		return first, "; body too large to send again", false
	case err != nil:
		return first, "; " + err.Error(), false
	}
	retry, err := send()
	if err != nil {
		return first, "; sending again failed: " + err.Error(), false
	}
	first.Body.Close()
	return retry, "; sent again", true
}

// limitBench is when an account a usage limit refused may be tried again: the reset upstream names
// (unix seconds) plus exec's two minutes of slack for clock skew, else Retry-After, else exec's hour,
// and never sooner than benchFloor.
func limitBench(reset int64, resp *http.Response, now time.Time) time.Time {
	switch ra := retryAfter(resp); {
	case reset > 0:
		return benchFloor(time.Unix(reset, 0).Add(2*time.Minute), now)
	case ra > 0:
		return benchFloor(now.Add(ra), now)
	}
	return now.Add(time.Hour)
}

// minLimitBench is the shortest bench a usage limit gets.
const minLimitBench = time.Minute

// benchFloor keeps a bench in the future. A reset already past (clock skew, or a window that closed
// while the request was in flight) would make a bench that is over before it is written, and leave
// an account that was refused just now first in the order.
func benchFloor(until, now time.Time) time.Time {
	if floor := now.Add(minLimitBench); until.Before(floor) {
		return floor
	}
	return until
}
