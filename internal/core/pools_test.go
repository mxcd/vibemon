package core

import (
	"context"
	"errors"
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
// pool holds. Pool ids are "id-<name>".
type poolBase struct {
	mu      sync.Mutex
	grants  map[string]KeyGrant
	members map[string]map[string]bool
	reads   int
}

func pool(name string) PoolRef { return PoolRef{ID: "id-" + name, Name: name} }

// admitPools gives s the keys of grants ("vmk_<key id>"), each of a user of its own.
func admitPools(s *server, grants map[string][]string) *poolBase {
	p := &poolBase{grants: map[string]KeyGrant{}, members: map[string]map[string]bool{}}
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
		PoolAccounts: func(_ context.Context, id string) (map[string]bool, error) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.reads++
			members := map[string]bool{}
			for k := range p.members[id] {
				members[k] = true
			}
			return members, nil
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

// An account removed and filed again under its name is another one: whatever the ranking still holds,
// its new credential is not sent for a pool, at the first attempt or after a refresh.
func TestAccountFiledAgainIsNotInThePool(t *testing.T) {
	far := time.Now().Add(6 * time.Hour).UnixMilli()
	for name, c := range map[string]struct {
		kind, key string
		account   *Account
		replace   func(t *testing.T, a *Account)
	}{
		"claude login": {kindClaude, "u-a@x.io", claudeLogins("a@x.io")["u-a@x.io"], func(_ *testing.T, a *Account) {
			a.OAuth = OAuth{AccessToken: "NEW", RefreshToken: "rt-new", ExpiresAt: far}
		}},
		"setup token": {kindClaude, "t@x.io", &Account{UUID: "t@x.io", Email: "t@x.io", HeadlessToken: "sk-ant-oat01-old"},
			func(_ *testing.T, a *Account) { a.HeadlessToken = "NEW" }},
		"api key": {kindClaude, "key:k1", &Account{UUID: "key:k1", Email: "k1", APIKey: "sk-ant-api03-old"},
			func(_ *testing.T, a *Account) { a.APIKey = "NEW" }},
		"codex login": {kindCodex, "codex:gpt@x.io", codexVault()["codex:gpt@x.io"], func(t *testing.T, _ *Account) {
			writeCodexAuth(t, codexHome("gpt@x.io"), "NEW")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s, stub := proxyServe(t, Vault{c.key: c.account}, prefs{Order: []string{c.key}, CodexOrder: []string{c.key}}, nil)
			codexLogins(t, map[string]string{"gpt@x.io": "CODEX-OLD"})
			p := admitPools(s, map[string][]string{"k": {"fast"}})
			p.hold(t, "fast", c.key)
			if w := ask(s, "k", c.kind, nil); w.Code != 200 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			refile(t, c.key, func(a *Account) { c.replace(t, a) }) // the ranking still holds the old filing
			w := ask(s, "k", c.kind, nil)
			if w.Code != http.StatusServiceUnavailable || len(stub.requests()) != 1 {
				t.Fatalf("%d, sent %v", w.Code, sent(stub))
			}
			// An admin who puts the new filing in the pool opens it.
			p.hold(t, "fast", c.key)
			if w := ask(s, "k", c.kind, nil); w.Code != 200 {
				t.Fatalf("the new filing in the pool: %d %s", w.Code, w.Body)
			}
		})
	}
	t.Run("after a refresh", func(t *testing.T) {
		s, stub := proxyServe(t, claudeLogins("a@x.io"), prefs{}, map[string]http.HandlerFunc{
			"tok-a@x.io": func(w http.ResponseWriter, _ *http.Request) {
				refile(t, "u-a@x.io", func(a *Account) { a.OAuth = OAuth{AccessToken: "NEW", RefreshToken: "rt-new", ExpiresAt: far} })
				w.WriteHeader(http.StatusUnauthorized)
			}})
		claudeTokenEndpoint(t)
		p := admitPools(s, map[string][]string{"k": {"fast"}})
		p.hold(t, "fast", "u-a@x.io")
		if w := ask(s, "k", kindClaude, nil); w.Code != http.StatusServiceUnavailable || len(stub.requests()) != 1 {
			t.Fatalf("%d, sent %v", w.Code, sent(stub))
		}
		st := readFleet()
		if b, benched := st.benched("u-a@x.io"); benched {
			t.Fatalf("the new filing is benched for the old one's refusal: %+v", b)
		}
	})
	t.Run("after a move", func(t *testing.T) {
		s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), map[string]http.HandlerFunc{
			"tok-a@x.io": func(w http.ResponseWriter, r *http.Request) {
				refile(t, "u-b@x.io", func(a *Account) { a.OAuth = OAuth{AccessToken: "NEW", RefreshToken: "rt-new", ExpiresAt: far} })
				limit429(w, r)
			}})
		p := admitPools(s, map[string][]string{"k": {"fast"}})
		p.hold(t, "fast", "u-a@x.io", "u-b@x.io")
		if w := ask(s, "k", kindClaude, nil); w.Code != http.StatusServiceUnavailable || len(stub.requests()) != 1 {
			t.Fatalf("%d, sent %v", w.Code, sent(stub))
		}
	})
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
	s.bench(&Account{UUID: "u-a@x.io"}, soon, "5h limit")
	s.bench(&Account{UUID: "u-b@x.io"}, later, "5h limit")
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

// What cannot be read is a 503 to send again, never a 401 that makes a harness drop its key.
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
	s.keys.PoolAccounts = func(context.Context, string) (map[string]bool, error) { return nil, away }
	check("the pool")
	s.keys.PoolAccounts = func(context.Context, string) (map[string]bool, error) { return nil, nil }
	check("a nil pool")
	s.keys.Resolve = func(context.Context, string) (KeyGrant, error) { return KeyGrant{}, away }
	check("the key")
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
