package core

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// poolBase stands in for the database behind named pools: what each key grants, and which accounts each
// pool holds. Pool ids are "id-<name>". As the database does, it answers a pool's accounts only to who
// is authorized on it at that moment.
type poolBase struct {
	mu      sync.Mutex
	grants  map[string]KeyGrant
	members map[string]map[string]bool
	closed  map[string]bool // pools closed to leases
	reads   int
	before  func() // runs ahead of a read of a pool's accounts
}

// accounts answers the pool's accounts to whoever allowed says may use it, else refusal.
func (p *poolBase) accounts(id string, allowed func() bool, refusal error) (map[string]bool, error) {
	if p.before != nil {
		p.before()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads++
	if !allowed() {
		return nil, refusal
	}
	members := map[string]bool{}
	for k := range p.members[id] {
		members[k] = true
	}
	return members, nil
}

func pool(name string) PoolRef { return PoolRef{ID: "id-" + name, Name: name} }

// admitPools gives s the keys of grants ("vmk_<key id>"), each of a user of its own.
func admitPools(s *server, grants map[string][]string) *poolBase {
	p := &poolBase{grants: map[string]KeyGrant{}, members: map[string]map[string]bool{}, closed: map[string]bool{}}
	for key, pools := range grants {
		g := KeyGrant{UserID: "user-" + key, KeyID: key, Pooled: true}
		for _, name := range pools {
			g.Pools = append(g.Pools, pool(name))
		}
		p.grants["vmk_"+key] = g
	}
	s.keys = withLeases(&KeyAdmission{
		LooksLikeKey: func(text string) bool { return strings.HasPrefix(text, "vmk_") },
		Resolve: func(_ context.Context, text string) (KeyGrant, error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			if g, ok := p.grants[text]; ok {
				return g, nil
			}
			return KeyGrant{}, ErrKeyRefused
		},
		Usable: func(context.Context, string) (map[string]bool, error) {
			return nil, errors.New("a pooled request must not ask what its user may use")
		},
		KeyPoolAccounts: func(_ context.Context, id, keyID string) (map[string]bool, error) {
			return p.accounts(id, func() bool {
				return slices.ContainsFunc(p.grants["vmk_"+keyID].Pools, func(r PoolRef) bool { return r.ID == id })
			}, ErrPoolClosed)
		},
		LeasePoolAccounts: func(_ context.Context, id, _ string) (map[string]bool, error) {
			return p.accounts(id, func() bool { return !p.closed[id] }, ErrLeasePool)
		},
	}, time.Now)
	return p
}

// hold puts the current filings of the vault keys, and nothing else, into the pool.
func (p *poolBase) hold(t *testing.T, name string, keys ...string) {
	t.Helper()
	members := map[string]bool{}
	for _, key := range keys {
		members[filingID(t, key)] = true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.members["id-"+name] = members
}

func filingID(t *testing.T, key string) string {
	t.Helper()
	v, err := loadVault()
	if err != nil || v[key] == nil || v[key].ID == "" {
		t.Fatalf("no filing of %s (%v)", key, err)
	}
	return v[key].ID
}

// refile replaces the entry under key by a new filing of it, as removing and adding it again does.
func refile(t *testing.T, key string, edit func(a *Account)) {
	t.Helper()
	v, err := loadVault()
	if err != nil {
		t.Error(err)
		return
	}
	a := *v[key]
	a.ID = ""
	edit(&a)
	v[key] = &a
	if err := saveVault(v); err != nil {
		t.Error(err)
	}
}

func ask(s *server, key, kind string, edit func(r *http.Request)) *httptest.ResponseRecorder {
	path := "/v1/messages"
	if kind == kindCodex {
		path = "/backend-api/codex/responses"
	}
	return call(s, "POST", path, "vmk_"+key, edit)
}

func inPool(name string) func(r *http.Request) {
	return func(r *http.Request) { r.Header.Set(poolHeader, name) }
}

func sent(stub *upstreamStub) []string {
	var got []string
	for _, r := range stub.requests() {
		got = append(got, credOf(r))
	}
	return got
}

func status401(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }

// A limit or a dead credential moves a pooled run within its pool only, and with the pool exhausted
// the answer is that no account can answer, never the provider's 429 or 401.
func TestPooledKeyStaysInItsPools(t *testing.T) {
	for name, refusal := range map[string]http.HandlerFunc{"limit": limit429, "dead login": status401} {
		t.Run(name, func(t *testing.T) {
			s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io", "c@x.io", "d@x.io"),
				ordered(nil, "a@x.io", "b@x.io", "c@x.io", "d@x.io"),
				map[string]http.HandlerFunc{"tok-b@x.io": refusal, "tok-c@x.io": refusal, "FRESH1": refusal, "FRESH2": refusal})
			claudeTokenEndpoint(t)
			p := admitPools(s, map[string][]string{"k": {"fast"}})
			p.hold(t, "fast", "u-b@x.io", "u-c@x.io")
			w := ask(s, "k", kindClaude, nil)
			if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "no account can answer") {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			got := sent(stub)
			for _, c := range got {
				if !slices.Contains([]string{"tok-b@x.io", "tok-c@x.io", "FRESH1", "FRESH2"}, c) {
					t.Fatalf("outside the pool: %v", got)
				}
			}
			if !slices.Contains(got, "tok-b@x.io") || !slices.Contains(got, "tok-c@x.io") {
				t.Fatalf("both accounts of the pool are tried: %v", got)
			}
			// The next request finds nothing either, and sends nothing.
			if w := ask(s, "k", kindClaude, nil); w.Code != http.StatusServiceUnavailable || len(stub.requests()) != len(got) {
				t.Fatalf("%d, %v", w.Code, sent(stub))
			}
		})
	}
}

// A throttle is not the pool running out: it passes as for everybody.
func TestPooledThrottlePassesThrough(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io"), prefs{}, map[string]http.HandlerFunc{
		"tok-a@x.io": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }})
	admitPools(s, map[string][]string{"k": {"fast"}}).hold(t, "fast", "u-a@x.io")
	if w := ask(s, "k", kindClaude, nil); w.Code != http.StatusTooManyRequests {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// Section 3 of the plan: which pool a request with a key runs in.
func TestPoolOfKey(t *testing.T) {
	none := KeyGrant{}
	gone := KeyGrant{Pooled: true}
	one := KeyGrant{Pooled: true, Pools: []PoolRef{pool("fast")}}
	two := KeyGrant{Pooled: true, Pools: []PoolRef{pool("fast"), pool("large")}}
	for _, c := range []struct {
		grant        KeyGrant
		named        string
		pool, reason string
	}{
		{none, "", "", ""}, {none, "fast", "", "pool"},
		{gone, "", "", "pool"}, {gone, "fast", "", "pool"},
		{one, "", "fast", ""}, {one, "fast", "fast", ""}, {one, "large", "", "pool"},
		{two, "", "", "pool-unnamed"}, {two, "large", "large", ""}, {two, "none", "", "pool"},
		{KeyGrant{Pools: []PoolRef{pool("fast")}}, "fast", "", "pool"}, // pools on a key without pools open nothing
	} {
		got, reason, _ := poolOfKey(c.grant, c.named)
		name := ""
		if got != nil {
			name = got.Name
		}
		if name != c.pool || reason != c.reason {
			t.Errorf("%+v named %q: pool %q, refusal %q", c.grant, c.named, name, reason)
		}
	}
}

func TestPoolRefusals(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io"), prefs{}, nil)
	p := admitPools(s, map[string][]string{"gone": nil, "one": {"fast"}, "two": {"fast", "large"}})
	p.hold(t, "fast", "u-a@x.io")
	p.hold(t, "other", "u-a@x.io") // exists, open to nobody here
	if w := ask(s, "gone", kindClaude, nil); w.Code != http.StatusForbidden {
		t.Errorf("a key whose last pool is gone: %d %s", w.Code, w.Body)
	}
	unknown, forbidden := ask(s, "one", kindClaude, inPool("nothing")), ask(s, "one", kindClaude, inPool("other"))
	if unknown.Code != http.StatusForbidden || forbidden.Code != unknown.Code || forbidden.Body.String() != unknown.Body.String() {
		t.Errorf("unknown %d %s, forbidden %d %s", unknown.Code, unknown.Body, forbidden.Code, forbidden.Body)
	}
	if w := ask(s, "two", kindClaude, nil); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "X-Vibemon-Pool: fast, large") {
		t.Errorf("several pools unnamed: %d %s", w.Code, w.Body)
	}
	if w := ask(s, "two", kindClaude, func(r *http.Request) { r.Header.Add(poolHeader, "fast"); r.Header.Add(poolHeader, "large") }); w.Code != http.StatusBadRequest {
		t.Errorf("two headers: %d %s", w.Code, w.Body)
	}
	if n := len(stub.requests()); n != 0 || p.reads != 0 {
		t.Fatalf("%d requests upstream, %d pools read", n, p.reads)
	}
}

// The header that names the pool stays here, also on the second attempt after a move, and each pool
// of a key is a run of its own.
func TestPoolHeaderDoesNotLeaveAndRunsArePerPool(t *testing.T) {
	v := claudeLogins("a@x.io", "b@x.io", "c@x.io")
	for k, a := range codexVault() {
		v[k] = a
	}
	s, stub := proxyServe(t, v, prefs{Order: []string{"u-a@x.io", "u-b@x.io", "u-c@x.io"}, CodexOrder: []string{"codex:key:o1"}},
		map[string]http.HandlerFunc{"tok-a@x.io": limit429})
	p := admitPools(s, map[string][]string{"k": {"fast", "large"}})
	p.hold(t, "fast", "u-a@x.io", "u-b@x.io", "codex:key:o1")
	p.hold(t, "large", "u-c@x.io", "codex:key:o1")
	for _, c := range []struct{ kind, pool string }{{kindClaude, "fast"}, {kindClaude, "large"}, {kindCodex, "fast"}, {kindCodex, "large"}} {
		if w := ask(s, "k", c.kind, inPool(c.pool)); w.Code != 200 {
			t.Fatalf("%s in %s: %d %s", c.kind, c.pool, w.Code, w.Body)
		}
	}
	if got := strings.Join(sent(stub), " "); got != "tok-a@x.io tok-b@x.io tok-c@x.io sk-proj-o sk-proj-o" {
		t.Fatalf("sent %s", got)
	}
	for _, r := range stub.requests() {
		if _, left := r.Header[poolHeader]; left {
			t.Fatalf("%s reached upstream", poolHeader)
		}
	}
	// codex names no session: both pools would be the key's "default" run.
	runs := map[string]string{}
	for _, r := range (&Serve{server: s}).Runs() {
		runs[r.ID] = r.Pool
	}
	want := map[string]string{keyWorker("k", "") + ":id-fast": "fast", keyWorker("k", "") + ":id-large": "large"}
	if len(runs) != 2 || runs[keyWorker("k", "")+":id-fast"] != "fast" || runs[keyWorker("k", "")+":id-large"] != "large" {
		t.Fatalf("runs %v, want %v", runs, want)
	}
}

// removeAccount drops the entry as `vibemon remove` does: the server's cached ranking still holds it.
func removeAccount(t *testing.T, key string) Vault {
	t.Helper()
	v, err := loadVault()
	if err == nil {
		err = forget(v, key)
	}
	if err == nil {
		v, err = loadVault()
	}
	if err != nil {
		t.Error(err)
		return Vault{}
	}
	return v
}

// The accounts that are removed and filed again, each as the command that files it does it. The codex
// login comes back with a token about to expire, which the proxy would refresh at once.
func fileLoginAgain(t *testing.T) {
	var profile Profile
	profile.Account.UUID, profile.Account.Email = "u-a@x.io", "a@x.io"
	if _, err := fileLogin(profile, OAuth{AccessToken: "NEW", RefreshToken: "rt-new", ExpiresAt: time.Now().Add(6 * time.Hour).UnixMilli()},
		"", nil); err != nil {
		t.Error(err)
	}
}

// refilings removes an account and files another under its name.
var refilings = map[string]func(t *testing.T){
	"claude login": func(t *testing.T) {
		removeAccount(t, "u-a@x.io")
		fileLoginAgain(t)
	},
	"setup token": func(t *testing.T) {
		if _, err := addHeadlessToken(removeAccount(t, "t@x.io"), "t@x.io", "sk-ant-oat01-new"); err != nil {
			t.Error(err)
		}
	},
	"api key": func(t *testing.T) {
		if _, err := addKey(removeAccount(t, "key:k1"), kindClaude, "k1", "sk-ant-api03-new", -1); err != nil {
			t.Error(err)
		}
	},
	"codex login": func(t *testing.T) {
		removeAccount(t, "codex:gpt@x.io")
		if _, err := adoptCodexAuth(codexAuthJSON(expiringCodexToken()), ""); err != nil {
			t.Error(err)
		}
	},
}

func expiringCodexToken() string { return fakeJWT("NEW", time.Now().Add(time.Minute)) }

func codexAuthJSON(access string) []byte {
	return []byte(`{"auth_mode":"chatgpt","tokens":{"id_token":"id-2","access_token":"` + access +
		`","refresh_token":"rt-2","account_id":"acct-2"},"last_refresh":"2026-12-01T08:00:00Z"}`)
}

// codexEndpoints stands in for the usage endpoint, which names every login gpt@x.io, and counts the
// refreshes.
func codexEndpoints(t *testing.T) *int {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"email":"gpt@x.io","plan_type":"pro","rate_limit":{}}`)
	}))
	t.Cleanup(srv.Close)
	old := codexUsageURL
	codexUsageURL = srv.URL
	t.Cleanup(func() { codexUsageURL = old })
	return tokenServer(t, http.StatusOK, `{"access_token":"`+fakeJWT("REFRESHED", time.Now().Add(time.Hour))+`","refresh_token":"rt-3"}`)
}

// An account removed and filed again under its name is another one: whatever the ranking still holds,
// its new credential is neither sent nor refreshed for a pool, at once, after a restart, or after a
// refusal or a move.
func TestAccountFiledAgainIsNotInThePool(t *testing.T) {
	for name, c := range map[string]struct {
		kind, key string
		account   *Account
	}{
		"claude login": {kindClaude, "u-a@x.io", claudeLogins("a@x.io")["u-a@x.io"]},
		"setup token":  {kindClaude, "t@x.io", &Account{UUID: "t@x.io", Email: "t@x.io", HeadlessToken: "sk-ant-oat01-old"}},
		"api key":      {kindClaude, "key:k1", &Account{UUID: "key:k1", Email: "k1", APIKey: "sk-ant-api03-old"}},
		"codex login":  {kindCodex, "codex:gpt@x.io", codexVault()["codex:gpt@x.io"]},
	} {
		t.Run(name, func(t *testing.T) {
			s, stub := proxyServe(t, Vault{c.key: c.account}, prefs{Order: []string{c.key}, CodexOrder: []string{c.key}}, nil)
			codexLogins(t, map[string]string{"gpt@x.io": "CODEX-OLD"})
			refreshes := codexEndpoints(t)
			p := admitPools(s, map[string][]string{"k": {"fast"}})
			p.hold(t, "fast", c.key)
			if w := ask(s, "k", c.kind, nil); w.Code != 200 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			old := filingID(t, c.key)
			refilings[name](t)
			if filingID(t, c.key) == old {
				t.Fatal("filed again under its old id")
			}
			restarted := newServer(s.cfg)
			restarted.keys, restarted.upstream = s.keys, s.upstream
			for what, server := range map[string]*server{"running": s, "restarted": restarted} {
				if what == "restarted" {
					if err := restarted.loadState(); err != nil {
						t.Fatal(err)
					}
				}
				if w := ask(server, "k", c.kind, nil); w.Code != http.StatusServiceUnavailable || len(stub.requests()) != 1 || *refreshes != 0 {
					t.Fatalf("%s: %d, sent %v, %d refreshes", what, w.Code, sent(stub), *refreshes)
				}
			}
			// An admin who puts the new filing in the pool opens it.
			p.hold(t, "fast", c.key)
			if w := ask(restarted, "k", c.kind, nil); w.Code != 200 {
				t.Fatalf("the new filing in the pool: %d %s", w.Code, w.Body)
			}
		})
	}
	for name, c := range map[string]struct {
		key     string
		account *Account
		sent    string
	}{
		"refused after a login was sent":    {"u-a@x.io", claudeLogins("a@x.io")["u-a@x.io"], "tok-a@x.io"},
		"refused after an API key was sent": {"key:k1", &Account{UUID: "key:k1", Email: "k1", APIKey: "sk-ant-api03-old"}, "sk-ant-api03-old"},
	} {
		t.Run(name, func(t *testing.T) {
			refiling := "claude login"
			if c.key == "key:k1" {
				refiling = "api key"
			}
			s, stub := proxyServe(t, Vault{c.key: c.account}, prefs{Order: []string{c.key}}, map[string]http.HandlerFunc{
				c.sent: func(w http.ResponseWriter, _ *http.Request) {
					refilings[refiling](t)
					w.WriteHeader(http.StatusUnauthorized)
				}})
			claudeRefreshes := claudeTokenEndpoint(t)
			p := admitPools(s, map[string][]string{"k": {"fast"}})
			p.hold(t, "fast", c.key)
			if w := ask(s, "k", kindClaude, nil); w.Code != http.StatusServiceUnavailable || len(stub.requests()) != 1 || *claudeRefreshes != 0 {
				t.Fatalf("%d, sent %v, %d refreshes", w.Code, sent(stub), *claudeRefreshes)
			}
			st := readFleet()
			if b, benched := st.benched(c.key); benched || !s.benchedHere[c.key].IsZero() {
				t.Fatalf("the new filing is benched for the old one's refusal: %+v %v", b, s.benchedHere[c.key])
			}
		})
	}
	t.Run("after a move", func(t *testing.T) {
		s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), map[string]http.HandlerFunc{
			"tok-a@x.io": func(w http.ResponseWriter, r *http.Request) {
				refile(t, "u-b@x.io", func(a *Account) {
					a.OAuth = OAuth{AccessToken: "NEW", RefreshToken: "rt-new", ExpiresAt: time.Now().Add(6 * time.Hour).UnixMilli()}
				})
				limit429(w, r)
			}})
		p := admitPools(s, map[string][]string{"k": {"fast"}})
		p.hold(t, "fast", "u-a@x.io", "u-b@x.io")
		if w := ask(s, "k", kindClaude, nil); w.Code != http.StatusServiceUnavailable || len(stub.requests()) != 1 {
			t.Fatalf("%d, sent %v", w.Code, sent(stub))
		}
	})
}

// Without a pool too, the login of an account filed anew is not refreshed for the old filing: the run
// moves on.
func TestFiledAgainIsNotRefreshedWithoutAPool(t *testing.T) {
	v := codexVault()
	v["codex:two@x.io"] = &Account{UUID: "codex:two@x.io", Email: "two@x.io", Kind: kindCodex}
	s, stub := proxyServe(t, v, prefs{CodexOrder: []string{"codex:gpt@x.io", "codex:two@x.io"}}, nil)
	codexLogins(t, map[string]string{"gpt@x.io": "CODEX-OLD", "two@x.io": "CODEX-TWO"})
	refreshes := codexEndpoints(t)
	if w := send(s, kindCodex, 1); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	refilings["codex login"](t)
	if w := send(s, kindCodex, 1); w.Code != 200 || *refreshes != 0 {
		t.Fatalf("%d %s, %d refreshes", w.Code, w.Body, *refreshes)
	}
	if got := strings.Join(sent(stub), " "); got != "CODEX-OLD CODEX-TWO" {
		t.Fatalf("sent %s", got)
	}
}

// The same comparison guards a claude refresh, the weekly window's prompt and what is written about an
// answer.
func TestFiledAgainIsLeftAlone(t *testing.T) {
	s, stub := proxyServe(t, Vault{
		"u-a@x.io":       claudeLogins("a@x.io")["u-a@x.io"],
		"t@x.io":         {UUID: "t@x.io", Email: "t@x.io", HeadlessToken: "sk-ant-oat01-old"},
		"codex:gpt@x.io": codexVault()["codex:gpt@x.io"],
	}, prefs{}, nil)
	codexLogins(t, map[string]string{"gpt@x.io": "CODEX-OLD"})
	codexRefreshes := codexEndpoints(t)
	claudeRefreshes := claudeTokenEndpoint(t)
	picked, err := loadVault()
	if err != nil {
		t.Fatal(err)
	}
	for _, refiling := range []string{"claude login", "setup token", "codex login"} {
		refilings[refiling](t)
	}

	login := picked["u-a@x.io"]
	if _, err := freshOAuth(login.UUID, login.ID, "NEW", true); !errors.Is(err, errFiledAnew) || *claudeRefreshes != 0 {
		t.Errorf("a claude refresh: %v, %d refreshes", err, *claudeRefreshes)
	}
	if err := s.startWindow(context.Background(), picked["codex:gpt@x.io"]); !errors.Is(err, errFiledAnew) || len(stub.requests()) != 0 || *codexRefreshes != 0 {
		t.Errorf("a window's prompt: %v, sent %v", err, sent(stub))
	}
	s.bench(login, time.Now().Add(time.Hour), "5h limit")
	answer := &http.Response{Header: http.Header{"Anthropic-Ratelimit-Unified-5h-Utilization": {"1"}}}
	s.standingFromHeaders(picked["t@x.io"], answer)
	st := readFleet()
	if b, benched := st.benched("u-a@x.io"); benched || !s.benchedHere["u-a@x.io"].IsZero() {
		t.Errorf("benched: %+v", b)
	}
	if u, written := st.Usage["t@x.io"]; written {
		t.Errorf("a standing written: %+v", u)
	}
}

// Who loses the pool between the first resolution of the request and the read of its accounts is
// answered nothing of it, whatever is put in meanwhile.
func TestPoolWithdrawnBeforeItsAccountsAreRead(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), nil)
	p := admitPools(s, map[string][]string{"k": {"fast"}})
	p.hold(t, "fast", "u-a@x.io")
	added := filingID(t, "u-b@x.io")
	withdraw := func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.grants["vmk_k"] = KeyGrant{UserID: "user-k", KeyID: "k", Pooled: true}
		p.closed["id-fast"] = true
		p.members["id-fast"] = map[string]bool{added: true}
	}
	p.before = withdraw
	if w := ask(s, "k", kindClaude, nil); w.Code != http.StatusForbidden || len(stub.requests()) != 0 {
		t.Errorf("a key: %d %s, sent %v", w.Code, w.Body, sent(stub))
	}
	fast := pool("fast")
	s.keys.ResolveLease = func(context.Context, string) (LeaseGrant, error) {
		return LeaseGrant{UserID: "user-lease", TokenID: "one", Until: time.Now().Add(time.Hour), Pool: &fast}, nil
	}
	w := call(s, "POST", "/v1/messages", "vmt_one", nil)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "the lease's pool may not be used any more") || len(stub.requests()) != 0 {
		t.Errorf("a lease: %d %s, sent %v", w.Code, w.Body, sent(stub))
	}
}

// A lease revoked after its second resolution and before its pool's accounts are read sends nothing,
// also with an account put into the pool meanwhile.
func TestLeaseRevokedBeforeItsAccountsAreRead(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io"), prefs{}, nil)
	p := admitPools(s, nil)
	p.hold(t, "fast", "u-a@x.io")
	fast, revoked, resolved := pool("fast"), false, 0
	s.keys.ResolveLease = func(context.Context, string) (LeaseGrant, error) {
		resolved++
		return LeaseGrant{UserID: "user-lease", TokenID: "one", Until: time.Now().Add(time.Hour), Pool: &fast}, nil
	}
	s.keys.LeasePoolAccounts = func(_ context.Context, id, lease string) (map[string]bool, error) {
		// Only the lease's own id finds its revocation; asked for its user, the pool would still be open.
		return p.accounts(id, func() bool { return lease != "one" || !revoked }, ErrLeasePool)
	}
	p.before = func() { revoked = true }
	w := call(s, "POST", "/v1/messages", "vmt_one", nil)
	if w.Code != http.StatusUnauthorized || !revoked || resolved != 2 || len(stub.requests()) != 0 {
		t.Fatalf("%d %s after %d resolutions, sent %v", w.Code, w.Body, resolved, sent(stub))
	}
}

// A ':' in the address of a token-only entry would make it the entry of a ChatGPT login, and a login
// never takes over an entry of another kind: either way the filing, with its named pools, would pass to
// another account.
func TestKindsDoNotTakeOverAnEntry(t *testing.T) {
	sandbox(t)
	codexHomes(t)
	codexEndpoints(t)
	load := func() Vault {
		t.Helper()
		v, err := loadVault()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if _, err := addHeadlessToken(load(), "codex:gpt@x.io", "sk-ant-oat01-a"); err == nil {
		t.Error("a token entry under a codex key, the token first")
	}
	// An entry filed before that was refused.
	v := load()
	v["codex:gpt@x.io"] = &Account{UUID: "codex:gpt@x.io", Email: "codex:gpt@x.io", HeadlessToken: "sk-ant-oat01-a"}
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	id := filingID(t, "codex:gpt@x.io")
	auth := codexAuthJSON(fakeJWT("a", time.Now().Add(time.Hour)))
	for name, check := range map[string]Admit{"the CLI's way": nil, "the server's way": func(string, bool) error { return nil }} {
		if _, err := adoptCodexAuthAs(auth, "", check, nil); err == nil {
			t.Errorf("%s: a login took over a token entry", name)
		}
		if _, err := os.Stat(codexHome("gpt@x.io")); !os.IsNotExist(err) {
			t.Errorf("%s: the home was written: %v", name, err)
		}
	}
	writeCodexAuth(t, codexHome("gpt@x.io"), "CODEX-A")
	if _, _, err := registerCodex(load(), codexHome("gpt@x.io")); err == nil {
		t.Error("codex add took over a token entry")
	}
	if got := load()["codex:gpt@x.io"]; got.ID != id || got.Kind == kindCodex {
		t.Errorf("the token entry was changed: %+v", got.Kind)
	}

	removeAccount(t, "codex:gpt@x.io")
	if _, _, err := registerCodex(load(), codexHome("gpt@x.io")); err != nil {
		t.Fatal(err)
	}
	login := filingID(t, "codex:gpt@x.io")
	if _, err := addHeadlessToken(load(), "codex:gpt@x.io", "sk-ant-oat01-b"); err == nil || load()["codex:gpt@x.io"].HeadlessToken != "" {
		t.Error("a token entry over a codex login, the login first")
	}
	// A second sign-in of a filed login keeps its filing.
	if _, _, err := registerCodex(load(), codexHome("gpt@x.io")); err != nil {
		t.Fatal(err)
	}
	if got := filingID(t, "codex:gpt@x.io"); got != login {
		t.Errorf("a second codex sign-in: %s, was %s", got, login)
	}
}

// A codex run keeps its sort, login or key, only while its account may still be used.
func TestCodexRunWhosePoolChangesSort(t *testing.T) {
	s, stub := proxyServe(t, codexVault(), prefs{CodexOrder: []string{"codex:gpt@x.io", "codex:key:o1"}}, nil)
	codexLogins(t, map[string]string{"gpt@x.io": "CODEX-A"})
	p := admitPools(s, map[string][]string{"k": {"fast"}})
	p.hold(t, "fast", "codex:gpt@x.io")
	if w := ask(s, "k", kindCodex, nil); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	p.hold(t, "fast", "codex:key:o1")
	if w := ask(s, "k", kindCodex, nil); w.Code != 200 {
		t.Fatalf("with the key alone left: %d %s", w.Code, w.Body)
	}
	if got := strings.Join(sent(stub), " "); got != "CODEX-A sk-proj-o" {
		t.Fatalf("sent %s", got)
	}
}

// The time a refusal names is when an account of the pool comes back, not any account.
func TestNoAccountUntilOfThePool(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), nil)
	p := admitPools(s, map[string][]string{"k": {"fast"}})
	p.hold(t, "fast", "u-b@x.io")
	soon, later := time.Now().Add(time.Hour), time.Now().Add(5*time.Hour)
	v, err := loadVault()
	if err != nil {
		t.Fatal(err)
	}
	s.bench(v["u-a@x.io"], soon, "5h limit")
	s.bench(v["u-b@x.io"], later, "5h limit")
	w := ask(s, "k", kindClaude, nil)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), later.UTC().Format("2006-01-02 15:04 UTC")) {
		t.Fatalf("%d %s, want %s", w.Code, w.Body, later.UTC().Format("15:04"))
	}
}

// A lease's pool is that of the second resolution, after the request counts as in flight.
func TestLeasePool(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), nil)
	p := admitPools(s, nil)
	p.hold(t, "fast", "u-a@x.io")
	p.hold(t, "large", "u-b@x.io")
	fast, large := pool("fast"), pool("large")
	var answers []LeaseGrant
	var errs []error
	s.keys.ResolveLease = func(context.Context, string) (LeaseGrant, error) {
		g, err := answers[0], errs[0]
		answers, errs = answers[1:], errs[1:]
		return g, err
	}
	in := func(pool *PoolRef) LeaseGrant {
		return LeaseGrant{UserID: "user-lease", TokenID: "one", Until: time.Now().Add(time.Hour), Pool: pool}
	}
	for _, c := range []struct {
		name          string
		first, second LeaseGrant
		secondErr     error
		named         string
		code          int
		sent          string
	}{
		{"its pool", in(&large), in(&large), nil, "", 200, "tok-b@x.io"},
		{"its pool named", in(&large), in(&large), nil, "large", 200, "tok-b@x.io"},
		{"the second answer decides", in(&large), in(&fast), nil, "", 200, "tok-a@x.io"},
		{"closed between the two", in(&fast), LeaseGrant{}, ErrLeasePool, "", 401, ""},
		{"another pool named", in(&fast), in(&fast), nil, "large", 403, ""},
		{"a pool named on a lease without one", in(nil), in(nil), nil, "fast", 403, ""},
	} {
		answers, errs = []LeaseGrant{c.first, c.second}, []error{nil, c.secondErr}
		before := len(stub.requests())
		w := call(s, "POST", "/v1/messages", "vmt_one", func(r *http.Request) {
			if c.named != "" {
				r.Header.Set(poolHeader, c.named)
			}
		})
		got := strings.Join(sent(stub)[before:], " ")
		if w.Code != c.code || got != c.sent || s.inflightOfRun("one") != 0 {
			t.Errorf("%s: %d %s, sent %q", c.name, w.Code, w.Body, got)
		}
		delete(s.runs, "one")
	}
	answers, errs = []LeaseGrant{{}}, []error{ErrLeasePool}
	if w := call(s, "POST", "/v1/messages", "vmt_one", nil); w.Code != 401 || !strings.Contains(w.Body.String(), "the lease's pool may not be used any more") {
		t.Errorf("a closed pool: %d %s", w.Code, w.Body)
	}
}

// What cannot be read is a 503 to send again, never a 401 that makes a harness drop its key. Before a
// credential checked out, the log names nothing the client sent.
func TestPoolDatabaseAwayIsNot401(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io"), prefs{}, nil)
	admitPools(s, map[string][]string{"k": {"fast"}})
	away := errors.New("database down")
	check := func(what string) {
		t.Helper()
		w := ask(s, "k", kindClaude, nil)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "1" || len(stub.requests()) != 0 {
			t.Errorf("%s: %d %s", what, w.Code, w.Body)
		}
	}
	s.keys.KeyPoolAccounts = func(context.Context, string, string) (map[string]bool, error) { return nil, away }
	check("the pool")
	s.keys.KeyPoolAccounts = func(context.Context, string, string) (map[string]bool, error) { return nil, nil }
	check("a nil pool")
	s.keys.Resolve = func(context.Context, string) (KeyGrant, error) { return KeyGrant{}, away }
	s.keys.ResolveLease = func(context.Context, string) (LeaseGrant, error) { return LeaseGrant{}, away }
	check("the key")
	var logged strings.Builder
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	call(s, "PATCH", "/v1/typed-by-a-stranger", "vmk_k", nil)
	call(s, "PATCH", "/v1/typed-by-a-stranger", "vmt_one", nil)
	if got := logged.String(); strings.Count(got, "database down") != 2 || strings.Contains(got, "typed-by-a-stranger") || strings.Contains(got, "PATCH") {
		t.Errorf("logged: %s", got)
	}
}

// Ready is what the metric vibemon_account_usable says, under the filing id.
func TestReady(t *testing.T) {
	v := claudeLogins("ok@x.io", "benched@x.io", "spent@x.io", "parked@x.io", "out@x.io")
	v["u-out@x.io"].NeedsReauth = true
	v["key:over"] = &Account{UUID: "key:over", Email: "over", APIKey: "sk-ant-api03-a", BudgetUSD: 1}
	s := pickServe(t, v, ordered(nil, "ok@x.io", "benched@x.io", "spent@x.io", "out@x.io"))
	order := loadPrefs()
	order.Order = append(order.Order, "key:over")
	if err := savePrefs(order); err != nil {
		t.Fatal(err)
	}
	s.bench(v["u-benched@x.io"], time.Now().Add(time.Hour), "5h limit")
	cacheUsage(map[string]Usage{"u-spent@x.io": {Weekly: Gauge{Percent: 100}, FetchedAt: time.Now()}})
	s.spend["key:over"] = monthSpend{Month: month(s.now()), MicroUSD: 2e6}
	filings, err := (&Serve{server: s}).Filings()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range filings {
		got[f.Key] = f.Ready
		if f.ID != filingID(t, f.Key) || f.Kind != kindClaude || f.Name == "" {
			t.Errorf("%+v", f)
		}
	}
	want := map[string]bool{"u-ok@x.io": true, "u-benched@x.io": false, "u-spent@x.io": false,
		"u-parked@x.io": false, "u-out@x.io": false, "key:over": false}
	for key, ready := range want {
		if ready != got[key] {
			t.Errorf("%s ready %v, want %v", key, got[key], ready)
		}
	}
	if len(got) != len(want) {
		t.Errorf("filings %v", got)
	}
}

// The filing id: a new entry gets one, a login or key replaced under its entry keeps it, one removed
// and filed again gets another.
func TestEntryKeepsItsID(t *testing.T) {
	sandbox(t)
	load := func() Vault {
		t.Helper()
		v, err := loadVault()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	profile := func(uuid, email string) Profile {
		var p Profile
		p.Account.UUID, p.Account.Email = uuid, email
		return p
	}
	login := OAuth{AccessToken: "one", RefreshToken: "r", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}

	if _, err := addHeadlessToken(load(), "a@x.io", "sk-ant-oat01-a"); err != nil {
		t.Fatal(err)
	}
	stub := filingID(t, "a@x.io")
	if _, err := fileLogin(profile("u-a", "a@x.io"), login, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := filingID(t, "u-a"); got != stub {
		t.Errorf("a login over its token-only entry: %s, was %s", got, stub)
	}
	if _, err := fileLogin(profile("u-a", "a@x.io"), login, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := filingID(t, "u-a"); got != stub {
		t.Errorf("a second sign-in: %s, was %s", got, stub)
	}
	// A token-only entry beside a login filed before is merged into it: the login's filing goes on.
	v := load()
	v["spare@x.io"] = &Account{UUID: "spare@x.io", Email: "a@x.io", HeadlessToken: "sk-ant-oat01-b"}
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if _, err := fileLogin(profile("u-a", "a@x.io"), login, "", nil); err != nil {
		t.Fatal(err)
	}
	if got := filingID(t, "u-a"); got != stub || load()["spare@x.io"] != nil {
		t.Errorf("a merged stub: %s, was %s", got, stub)
	}

	if _, err := addKey(load(), kindClaude, "ci", "sk-ant-api03-a", -1); err != nil {
		t.Fatal(err)
	}
	first := filingID(t, "key:ci")
	if _, err := addKey(load(), kindClaude, "ci", "sk-ant-api03-b", -1); err != nil {
		t.Fatal(err)
	}
	if got := filingID(t, "key:ci"); got != first {
		t.Errorf("a key replaced under its name: %s, was %s", got, first)
	}
	if err := forget(load(), "key:ci"); err != nil {
		t.Fatal(err)
	}
	if _, err := addKey(load(), kindClaude, "ci", "sk-ant-api03-b", -1); err != nil {
		t.Fatal(err)
	}
	if got := filingID(t, "key:ci"); got == first {
		t.Error("a key removed and added again keeps its id")
	}
}

// Entries from before filing ids get theirs when the server starts, and keep them.
func TestServeStartGivesEveryEntryAnID(t *testing.T) {
	s, _ := testServe(t)
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := secrets.write(vaultService, `{"u-a":{"uuid":"u-a","email":"a@x.io"}}`); err != nil {
		t.Fatal(err)
	}
	if err := s.loadState(); err != nil {
		t.Fatal(err)
	}
	first := filingID(t, "u-a")
	if err := s.loadState(); err != nil {
		t.Fatal(err)
	}
	if got := filingID(t, "u-a"); got != first || len(first) != 36 {
		t.Errorf("id %q, then %q", first, got)
	}
}
