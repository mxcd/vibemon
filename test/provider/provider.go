// Package provider stands in for the providers of the process tests: it rotates tokens, records every
// use of a login, and holds a call where a test wants to strike. The tests of test/replicas serve it
// from their own process, the cluster test from a pod, which drives it over the routes under /test/.
// Every account, address and token it hands out is made up.
package provider

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Barrier holds whoever arrives at it until it is released.
type Barrier struct {
	reached, released  chan struct{}
	arrived, releasing sync.Once
}

func NewBarrier() *Barrier {
	return &Barrier{reached: make(chan struct{}), released: make(chan struct{})}
}

// Wait arrives and stays until the barrier is released.
func (b *Barrier) Wait() {
	b.arrived.Do(func() { close(b.reached) })
	<-b.released
}

// Reached is closed at the first arrival.
func (b *Barrier) Reached() <-chan struct{} { return b.reached }

// Release lets go of everyone who waits and of everyone who arrives later.
func (b *Barrier) Release() { b.releasing.Do(func() { close(b.released) }) }

// The places at which the provider holds a call.
const (
	Accepted = "accepted" // the login is received and will be used
	Rotated  = "rotated"  // the new pair exists, the answer is not sent
	Usage    = "usage"    // a Claude usage poll, of any account: Hold(Usage, "")
	Models   = "models"   // the model list of ChatGPT, of any account: Hold(Models, "")
)

type made struct {
	generation      int // of the pair that works
	access, refresh string
	revoked         bool
	codex           bool // a ChatGPT login
}

// Call is one request the provider received: the digest of the token it brought, never the token.
type Call struct {
	Path   string    `json:"path"`
	Digest string    `json:"digest"`
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"` // zero while it runs
}

// Provider is the stand-in. It is an http.Handler.
type Provider struct {
	mu       sync.Mutex
	accounts map[string]*made
	uses     map[string]int    // token calls by the refresh token they brought
	served   map[string]string // by X-Test-Id: the account that answered
	accepted map[string]int    // by X-Test-Id: the inference calls accepted
	holds    map[string]*Barrier
	calls    []*Call
	faults   []string
	secrets  []string // every token that exists: none may show up in a log
	nextID   int
	think    time.Duration     // before the headers of an answer, unless a request says otherwise
	redirect map[string]string // by account: where its next token call is sent on to
	throttle map[string]bool   // by account: its next token call is answered 429
}

func New() *Provider {
	return &Provider{accounts: map[string]*made{}, uses: map[string]int{}, served: map[string]string{}, accepted: map[string]int{}, holds: map[string]*Barrier{},
		redirect: map[string]string{}, throttle: map[string]bool{}}
}

// Think sets how long the provider takes before the headers of an answer, as a real one does: for
// every request that does not say itself in X-Test-Think (a Go duration, "0s" for at once).
func (p *Provider) Think(d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.think = d
}

// thinkingOn is how long the provider takes to the headers of r's answer.
func (p *Provider) thinkingOn(r *http.Request) time.Duration {
	if said, err := time.ParseDuration(r.Header.Get("X-Test-Think")); err == nil {
		return said
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.think
}

// Close releases every barrier, so that no call waits for ever.
func (p *Provider) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, b := range p.holds {
		b.Release()
	}
}

// Faults are the uses of a login that sign a person out, and the requests that were sent twice.
func (p *Provider) Faults() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.faults...)
}

// Secrets are all tokens that ever existed and the secrets kept with KeepSecret.
func (p *Provider) Secrets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.secrets...)
}

// Calls are the requests received so far, in the order of their arrival.
func (p *Provider) Calls() []Call {
	p.mu.Lock()
	defer p.mu.Unlock()
	calls := make([]Call, len(p.calls))
	for i, call := range p.calls {
		calls[i] = *call
	}
	return calls
}

// SignIn gives name a new pair, as a person signing in does, and returns the .credentials.json.
func (p *Provider) SignIn(name string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.accounts[name]
	if a == nil {
		a = &made{}
		p.accounts[name] = a
	}
	p.renewLocked(name, a)
	blob, _ := json.Marshal(map[string]any{"claudeAiOauth": map[string]any{
		"accessToken": a.access, "refreshToken": a.refresh, "expiresAt": time.Now().Add(8 * time.Hour).UnixMilli(),
		"scopes": []string{"user:inference"},
	}})
	return string(blob)
}

func (p *Provider) renewLocked(name string, a *made) {
	p.nextID++
	a.generation++
	a.access = fmt.Sprintf("made-up-access-%s-%d", name, p.nextID)
	a.refresh = fmt.Sprintf("made-up-refresh-%s-%d", name, p.nextID)
	if a.codex {
		// An access token of ChatGPT is a JWT: vibemon reads its expiry, which lies far away here.
		claims, _ := json.Marshal(map[string]any{"exp": time.Now().Add(24 * time.Hour).Unix()})
		a.access += "." + base64.RawURLEncoding.EncodeToString(claims) + ".made-up"
	}
	a.revoked = false
	p.secrets = append(p.secrets, a.access, a.refresh)
}

// SignInCodex gives name a new ChatGPT login and returns its auth.json.
func (p *Provider) SignInCodex(name string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.accounts[name]
	if a == nil {
		a = &made{}
		p.accounts[name] = a
	}
	a.codex = true
	p.renewLocked(name, a)
	blob, _ := json.Marshal(map[string]any{"tokens": map[string]any{
		"id_token": "made-up-id", "access_token": a.access, "refresh_token": a.refresh, "account_id": "made-up-" + name,
	}})
	return string(blob)
}

// Redirect answers name's next token call with a 307 to location.
func (p *Provider) Redirect(name, location string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.redirect[name] = location
}

// Throttle answers name's next token call with a 429: the login is not used, and may be brought again.
func (p *Provider) Throttle(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.throttle[name] = true
}

// Revoke ends name's access token: the next request with it is answered 401, and only a refresh helps.
func (p *Provider) Revoke(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accounts[name].revoked = true
}

// Hold arms a barrier for the next token call of name at place.
func (p *Provider) Hold(place, name string) *Barrier {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := NewBarrier()
	p.holds[place+" "+name] = b
	return b
}

func (p *Provider) holding(place, name string) {
	p.mu.Lock()
	b := p.holds[place+" "+name]
	delete(p.holds, place+" "+name)
	p.mu.Unlock()
	if b == nil {
		return
	}
	p.mu.Lock()
	p.holds["held "+place+" "+name] = b
	p.mu.Unlock()
	b.Wait()
}

// Refreshes is how often name's logins were brought to the token endpoint.
func (p *Provider) Refreshes(name string) (n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for token, calls := range p.uses {
		if strings.HasPrefix(token, "made-up-refresh-"+name+"-") {
			n += calls
		}
	}
	return n
}

func (p *Provider) AnsweredBy(id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.served[id]
}

func (p *Provider) byAccessLocked(r *http.Request) (string, *made) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	for name, a := range p.accounts {
		if strings.HasPrefix(token, "made-up-access-"+name+"-") {
			return name, a
		}
	}
	return "", nil
}

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func refused(w http.ResponseWriter, status int, code string) {
	answer(w, status, map[string]any{"error": map[string]any{"type": code}})
}

// arrived records a call and returns what marks its end.
func (p *Provider) arrived(path, token string) (done func()) {
	digest := sha256.Sum256([]byte(token))
	call := &Call{Path: path, Digest: hex.EncodeToString(digest[:]), Start: time.Now()}
	p.mu.Lock()
	p.calls = append(p.calls, call)
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		call.End = time.Now()
		p.mu.Unlock()
	}
}

// control serves a test that does not share the provider's process: POST /test/signin?name=a signs an
// account in and answers its .credentials.json, GET /test/report answers the faults, the calls
// and how many requests with an id were accepted.
func (p *Provider) control(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/test/signin":
		name := r.URL.Query().Get("name")
		if r.Method != http.MethodPost || name == "" {
			refused(w, http.StatusBadRequest, "name_missing")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(p.SignIn(name)))
	case "/test/report":
		answer(w, http.StatusOK, map[string]any{"faults": p.Faults(), "calls": p.Calls(), "accepted": p.AcceptedRequests()})
	default:
		http.NotFound(w, r)
	}
}

func (p *Provider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/test/") {
		p.control(w, r)
		return
	}
	if r.URL.Path != "/claude/token" && r.URL.Path != "/codex/token" { // token records its own call: the login is in the body
		defer p.arrived(r.URL.Path, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))()
	}
	switch r.URL.Path {
	case "/claude/token", "/codex/token":
		p.token(w, r)
	case "/claude/profile":
		p.mu.Lock()
		name, _ := p.byAccessLocked(r)
		p.mu.Unlock()
		answer(w, http.StatusOK, map[string]any{
			"account":      map[string]any{"uuid": name, "email": name + "@example.com"},
			"organization": map[string]any{"rate_limit_tier": "default_claude_max_5x", "organization_type": "claude_max"},
		})
	case "/claude/usage":
		p.holding(Usage, "")
		window := map[string]any{"utilization": 1, "resets_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
		answer(w, http.StatusOK, map[string]any{"five_hour": window, "seven_day": window})
	case "/v1/messages":
		p.message(w, r)
	case "/codex/usage":
		p.mu.Lock()
		name, _ := p.byAccessLocked(r)
		p.mu.Unlock()
		// A weekly window that has not started: nothing used, and the whole week ahead.
		week := int64(7 * 24 * 60 * 60)
		answer(w, http.StatusOK, map[string]any{"email": name + "@example.com", "plan_type": "plus", "rate_limit": map[string]any{
			"allowed": true, "primary_window": map[string]any{"used_percent": 0, "limit_window_seconds": week, "reset_after_seconds": week},
		}})
	case "/backend-api/codex/models":
		p.holding(Models, "")
		answer(w, http.StatusOK, map[string]any{"models": []any{map[string]any{"slug": "made-up-model"}}})
	case "/backend-api/codex/responses":
		p.message(w, r)
	default:
		http.NotFound(w, r)
	}
}

// token rotates a login. A login is good for one call: a second one, at the same time or later, is the
// fault that signs a person out.
func (p *Provider) token(w http.ResponseWriter, r *http.Request) {
	var grant map[string]string
	_ = json.NewDecoder(r.Body).Decode(&grant)
	token := grant["refresh_token"]
	defer p.arrived(r.URL.Path, token)()
	p.mu.Lock()
	name := ""
	for n, a := range p.accounts {
		if a.refresh == token {
			name = n
		}
	}
	p.uses[token]++
	if p.uses[token] > 1 {
		p.faults = append(p.faults, "a second call with the login "+token)
	}
	p.mu.Unlock()
	if name == "" {
		refused(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	p.holding(Accepted, name)
	p.mu.Lock()
	if location := p.redirect[name]; location != "" {
		delete(p.redirect, name)
		p.mu.Unlock()
		http.Redirect(w, r, location, http.StatusTemporaryRedirect)
		return
	}
	if p.throttle[name] {
		delete(p.throttle, name)
		p.uses[token]--
		p.mu.Unlock()
		refused(w, http.StatusTooManyRequests, "rate_limit_error")
		return
	}
	a := p.accounts[name]
	if a.refresh != token { // a person signed in anew meanwhile
		p.mu.Unlock()
		refused(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	p.renewLocked(name, a)
	pair := map[string]any{"access_token": a.access, "refresh_token": a.refresh, "expires_in": 8 * 3600}
	if a.codex {
		pair["id_token"] = "made-up-id"
	}
	p.mu.Unlock()
	p.holding(Rotated, name)
	answer(w, http.StatusOK, pair)
}

// acceptLocked counts an accepted inference call of the request id names. A second one is a fault: the
// request was sent twice, and a real provider would charge it twice. A request without an id is not
// counted, and a refused call is not an accepted one: it may be sent again.
func (p *Provider) acceptLocked(id string) {
	if id == "" {
		return
	}
	if p.accepted[id]++; p.accepted[id] == 2 {
		p.faults = append(p.faults, "a second accepted call of the request "+id)
	}
}

// AcceptedCalls is how many inference calls of the request id names were accepted.
func (p *Provider) AcceptedCalls(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.accepted[id]
}

// AcceptedRequests is how many requests with an id had an inference call accepted.
func (p *Provider) AcceptedRequests() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.accepted)
}

// message answers a request that brings the access token that works. As a long answer does, it sends
// its headers first and then waits: at the barrier X-Test-Hold names, or for the time X-Test-Delay gives.
// How long the headers take is Think's and X-Test-Think's.
func (p *Provider) message(w http.ResponseWriter, r *http.Request) {
	// An API key of the tests says by its last part who it belongs to.
	if owner, isKey := strings.CutPrefix(r.Header.Get("X-Api-Key"), "sk-ant-api03-made-up-"); isKey {
		p.mu.Lock()
		p.served[r.Header.Get("X-Test-Id")] = "key:" + owner
		p.acceptLocked(r.Header.Get("X-Test-Id"))
		p.mu.Unlock()
		answer(w, http.StatusOK, map[string]any{"type": "message", "model": "claude-sonnet-5-5", "usage": map[string]any{"input_tokens": 10, "output_tokens": 5}})
		return
	}
	p.mu.Lock()
	name, a := p.byAccessLocked(r)
	works := a != nil && !a.revoked && r.Header.Get("Authorization") == "Bearer "+a.access
	var held *Barrier
	if works {
		p.served[r.Header.Get("X-Test-Id")] = name
		p.acceptLocked(r.Header.Get("X-Test-Id"))
		held = p.holds["message "+r.Header.Get("X-Test-Hold")]
	}
	p.mu.Unlock()
	if !works {
		refused(w, http.StatusUnauthorized, "authentication_error")
		return
	}
	select {
	case <-time.After(p.thinkingOn(r)): // before the headers, as a provider that takes long to answer
	case <-r.Context().Done():
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	delay, _ := time.ParseDuration(r.Header.Get("X-Test-Delay"))
	if held != nil || delay > 0 {
		_ = http.NewResponseController(w).Flush()
	}
	if held != nil {
		held.Wait()
	}
	select {
	case <-time.After(delay):
	case <-r.Context().Done():
		return
	}
	if r.URL.Path == "/backend-api/codex/responses" {
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"model\":\"made-up-model\"," +
			"\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n"))
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "message", "model": "claude-sonnet-5-5", "usage": map[string]any{"input_tokens": 10, "output_tokens": 5},
	})
}

// HoldMessage arms a barrier for the requests that name it in X-Test-Hold.
func (p *Provider) HoldMessage(name string) *Barrier {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := NewBarrier()
	p.holds["message "+name] = b
	return b
}

// KeepSecret adds a secret of the test's own to those no log may hold.
func (p *Provider) KeepSecret(secret string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.secrets = append(p.secrets, secret)
}
