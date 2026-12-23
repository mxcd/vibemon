package replicas_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// barrier holds whoever arrives at it until it is released. reached is closed at the first arrival.
type barrier struct {
	reached, released  chan struct{}
	arrived, releasing sync.Once
}

func newBarrier() *barrier {
	return &barrier{reached: make(chan struct{}), released: make(chan struct{})}
}

func (b *barrier) wait() {
	b.arrived.Do(func() { close(b.reached) })
	<-b.released
}

func (b *barrier) release() { b.releasing.Do(func() { close(b.released) }) }

func (b *barrier) await(t *testing.T) {
	t.Helper()
	select {
	case <-b.reached:
	case <-time.After(30 * time.Second):
		t.Fatal("the barrier is never reached")
	}
}

// The places at which the provider holds a refresh.
const (
	accepted = "accepted" // the login is received and will be used
	rotated  = "rotated"  // the new pair exists, the answer is not sent
)

type made struct {
	generation      int // of the pair that works
	access, refresh string
	revoked         bool
}

// provider stands in for the providers: it rotates tokens and records every use of a login.
type provider struct {
	server *httptest.Server

	mu       sync.Mutex
	accounts map[string]*made
	calls    map[string]int    // token calls by the refresh token they brought
	served   map[string]string // by X-Test-Id: the account that answered
	holds    map[string]*barrier
	faults   []string
	secrets  []string // every token that exists: none may show up in a log
	nextID   int
}

func newProvider(t *testing.T) *provider {
	p := &provider{accounts: map[string]*made{}, calls: map[string]int{}, served: map[string]string{}, holds: map[string]*barrier{}}
	p.server = httptest.NewServer(p)
	t.Cleanup(func() {
		p.mu.Lock()
		for _, b := range p.holds {
			b.release()
		}
		p.mu.Unlock()
		p.server.Close()
	})
	return p
}

// signIn gives name a new pair, as a person signing in does, and returns the .credentials.json.
func (p *provider) signIn(name string) string {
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

func (p *provider) renewLocked(name string, a *made) {
	p.nextID++
	a.generation++
	a.access = fmt.Sprintf("made-up-access-%s-%d", name, p.nextID)
	a.refresh = fmt.Sprintf("made-up-refresh-%s-%d", name, p.nextID)
	a.revoked = false
	p.secrets = append(p.secrets, a.access, a.refresh)
}

// revoke ends name's access token: the next request with it is answered 401, and only a refresh helps.
func (p *provider) revoke(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.accounts[name].revoked = true
}

// hold arms a barrier for the next token call of name at place.
func (p *provider) hold(place, name string) *barrier {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := newBarrier()
	p.holds[place+" "+name] = b
	return b
}

func (p *provider) holding(place, name string) {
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
	b.wait()
}

// refreshes is how often name's logins were brought to the token endpoint.
func (p *provider) refreshes(name string) (n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for token, calls := range p.calls {
		if strings.HasPrefix(token, "made-up-refresh-"+name+"-") {
			n += calls
		}
	}
	return n
}

func (p *provider) answeredBy(id string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.served[id]
}

func (p *provider) byAccessLocked(r *http.Request) (string, *made) {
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

func (p *provider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/claude/token":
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
		window := map[string]any{"utilization": 1, "resets_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
		answer(w, http.StatusOK, map[string]any{"five_hour": window, "seven_day": window})
	case "/v1/messages":
		p.message(w, r)
	default:
		http.NotFound(w, r)
	}
}

// token rotates a login. A login is good for one call: a second one, at the same time or later, is the
// fault that signs a person out.
func (p *provider) token(w http.ResponseWriter, r *http.Request) {
	var grant map[string]string
	_ = json.NewDecoder(r.Body).Decode(&grant)
	token := grant["refresh_token"]
	p.mu.Lock()
	name := ""
	for n, a := range p.accounts {
		if a.refresh == token {
			name = n
		}
	}
	p.calls[token]++
	if p.calls[token] > 1 {
		p.faults = append(p.faults, "a second call with the login "+token)
	}
	p.mu.Unlock()
	if name == "" {
		refused(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	p.holding(accepted, name)
	p.mu.Lock()
	a := p.accounts[name]
	if a.refresh != token { // a person signed in anew meanwhile
		p.mu.Unlock()
		refused(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	p.renewLocked(name, a)
	pair := map[string]any{"access_token": a.access, "refresh_token": a.refresh, "expires_in": 8 * 3600}
	p.mu.Unlock()
	p.holding(rotated, name)
	answer(w, http.StatusOK, pair)
}

// message answers a request that brings the access token that works; X-Test-Hold names a barrier it
// waits at with its headers sent, as a long answer does.
func (p *provider) message(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	name, a := p.byAccessLocked(r)
	works := a != nil && !a.revoked && r.Header.Get("Authorization") == "Bearer "+a.access
	var held *barrier
	if works {
		p.served[r.Header.Get("X-Test-Id")] = name
		held = p.holds["message "+r.Header.Get("X-Test-Hold")]
	}
	p.mu.Unlock()
	if !works {
		refused(w, http.StatusUnauthorized, "authentication_error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if held != nil {
		_ = http.NewResponseController(w).Flush()
		held.wait()
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "message", "model": "claude-sonnet-5-5", "usage": map[string]any{"input_tokens": 10, "output_tokens": 5},
	})
}

// holdMessage arms a barrier for the requests that name it in X-Test-Hold.
func (p *provider) holdMessage(name string) *barrier {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := newBarrier()
	p.holds["message "+name] = b
	return b
}

// keepSecret adds a secret of the test's own to those no log may hold.
func (p *provider) keepSecret(secret string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.secrets = append(p.secrets, secret)
}
