package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAssignSession(t *testing.T) {
	// pool builds runnable accounts a, b, c, ... in rank order; a pace written as negative marks an
	// account named in the list rather than placed by the auto slot.
	pool := func(paces ...float64) []candidate {
		var out []candidate
		for i, p := range paces {
			out = append(out, candidate{Account: &Account{UUID: string(rune('a' + i))}, Pooled: p > 0, standing: standing{Pace: max(p, -p)}})
		}
		return out
	}
	cases := []struct {
		name string
		pool []candidate
		live map[string]int
		want string
	}{
		{"nothing runnable", nil, nil, ""},
		{"equal accounts: the first", pool(1, 1), nil, "a"},
		{"equal accounts: the one with fewer sessions", pool(1, 1), map[string]int{"a": 1}, "b"},
		{"within the margin counts as equal", pool(1.2, 1), map[string]int{"a": 2, "b": 1}, "b"},
		{"outside it does not", pool(1.3, 1), map[string]int{"a": 5}, "a"},
		{"the run stops at the first account outside the margin", pool(1.2, 0.9, 1.0), map[string]int{"a": 1, "b": 1}, "a"},
		{"an account named ahead of the slot is taken in list order", pool(-0.5, 2, 2), map[string]int{"a": 3}, "a"},
		{"so is an explicit list without the slot", pool(-1, -1), map[string]int{"a": 9}, "a"},
		{"an account named after the slot gets no share of the spread", pool(1, 1, -1), map[string]int{"a": 1, "b": 1}, "a"},
		{"it is reached only when nothing before it runs", pool(-1), nil, "a"},
	}
	for _, tc := range cases {
		if got := assignSession(tc.pool, tc.live); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// sessionRig is the auth proxy with session affinity on the sandbox's files, with no 5 s caching:
// a is Claude Code's login (OLD-ACCESS in the keychain, a stale copy in the vault), b and c are
// parked with tokens good for a day, nothing has usage numbers. Upstream records every request as
// token:body, refuses the refused tokens for their weekly limit the way the real 429 of 31.10.2026
// did, answers the rejected ones 401 and echoes the rest. moved counts the switches of the login.
type sessionRig struct {
	base string
	v    Vault
	book *sessionBook

	mu                         sync.Mutex
	requests                   []string
	moved                      int
	notices, refused, rejected []string
	rejectOnce                 bool // a rejected token is answered 401 once, then served again
}

func (r *sessionRig) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

// set changes the rig while the proxy may be reading it.
func (r *sessionRig) set(change func(r *sessionRig)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change(r)
}

func (r *sessionRig) seenNotices() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.notices)
}

func (r *sessionRig) moves() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.moved
}

func sessionProxy(t *testing.T, refused ...string) *sessionRig {
	t.Helper()
	r := &sessionRig{refused: refused}
	_, _, _, r.v = switchFixture(t)
	old := proxyTokenTTL
	proxyTokenTTL = 0
	t.Cleanup(func() { proxyTokenTTL = old })
	later := time.Now().Add(24 * time.Hour).UnixMilli()
	r.v["uuid-b"].OAuth.ExpiresAt = later
	r.v["uuid-c"] = &Account{UUID: "uuid-c", Email: "c@x.io", OAuth: OAuth{AccessToken: "C-ACCESS", ExpiresAt: later},
		OAuthAccount: json.RawMessage(`{"accountUuid":"uuid-c","emailAddress":"c@x.io"}`)}
	if err := saveVault(r.v); err != nil {
		t.Fatal(err)
	}
	reset := time.Now().Add(5 * time.Hour)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		tok := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		r.mu.Lock()
		r.requests = append(r.requests, tok+":"+string(b))
		limited, rejected := slices.Contains(r.refused, tok), slices.Contains(r.rejected, tok)
		if rejected && r.rejectOnce {
			r.rejected = slices.DeleteFunc(r.rejected, func(x string) bool { return x == tok })
		}
		r.mu.Unlock()
		switch {
		case limited:
			h := w.Header()
			h.Set("Anthropic-Ratelimit-Unified-Status", "rejected")
			h.Set("Anthropic-Ratelimit-Unified-Reset", fmt.Sprint(reset.Unix()))
			h.Set("Anthropic-Ratelimit-Unified-Representative-Claim", "seven_day")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"limit"}}`)
		case rejected:
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.Write(b)
		}
	}))
	t.Cleanup(up.Close)
	u, _ := url.Parse(up.URL)
	r.book = loadSessionBook(sessionsPath(), time.Now())
	hooks := proxyHooks{
		moveOn: func(limited proxyCreds, earlier []proxyCreds, until time.Time, reason string) error {
			r.set(func(r *sessionRig) { r.moved++ })
			return moveOnLimit(limited, earlier, until, reason)
		},
		notify: func(msg string) { r.set(func(r *sessionRig) { r.notices = append(r.notices, msg) }) },
	}
	p := httptest.NewServer(newAuthProxy(u, activeCreds, hooks, r.book))
	t.Cleanup(p.Close)
	r.base = p.URL
	return r
}

// postFull sends one request of session id, "" for none, and returns the whole answer.
func postFull(t *testing.T, base, id string) (int, http.Header, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", base+"/v1/messages", strings.NewReader(id))
	if id != "" {
		req.Header.Set("X-Claude-Code-Session-Id", id)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

// postSession sends one request of session id, with the id as its body so upstream's record names
// the session beside the token.
func postSession(t *testing.T, base, id string) int {
	t.Helper()
	req, _ := http.NewRequest("POST", base+"/v1/messages", strings.NewReader(id))
	if id != "" {
		req.Header.Set("X-Claude-Code-Session-Id", id)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func setUsage(t *testing.T, u map[string]Usage) {
	t.Helper()
	if _, err := updateFleet(func(st *fleetState) {
		for k, x := range u {
			st.Usage[k] = x
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func keychainToken(t *testing.T) string {
	t.Helper()
	o, err := ccOAuth()
	if err != nil {
		t.Fatal(err)
	}
	return o.AccessToken
}

// A session stays on its account while another account falls further behind its schedule; a new
// session goes to that one, and the keychain is never written for either.
func TestSessionKeepsItsAccount(t *testing.T) {
	r := sessionProxy(t)
	base, seen := r.base, r.seen
	half := time.Now().Add(84 * time.Hour)
	setUsage(t, map[string]Usage{"uuid-a": weekly(50, &half), "uuid-b": weekly(50, &half), "uuid-c": weekly(60, &half)})

	postSession(t, base, "s1")
	setUsage(t, map[string]Usage{"uuid-b": weekly(10, &half)}) // b's pace rises to 1.8
	postSession(t, base, "s1")
	postSession(t, base, "s2")

	if want := "OLD-ACCESS:s1 OLD-ACCESS:s1 B-ACCESS:s2"; strings.Join(seen(), " ") != want {
		t.Errorf("upstream saw %v, want %s", seen(), want)
	}
	if tok := keychainToken(t); tok != "OLD-ACCESS" {
		t.Errorf("the keychain was written: %s", tok)
	}
}

// Parallel sessions spread over the auto slot's accounts before any usage number has moved; an
// account named after the slot gets none while the slot's can run, and an explicit list is taken in
// its order.
func TestNewSessionsSpread(t *testing.T) {
	r := sessionProxy(t)
	base, seen := r.base, r.seen
	if err := savePrefs(prefs{Order: []string{"auto", "uuid-c"}}); err != nil {
		t.Fatal(err)
	}
	postSession(t, base, "s1")
	postSession(t, base, "s2")
	postSession(t, base, "s3")
	postSession(t, base, "s1")
	if want := "OLD-ACCESS:s1 B-ACCESS:s2 OLD-ACCESS:s3 OLD-ACCESS:s1"; strings.Join(seen(), " ") != want {
		t.Errorf("[auto, c]: upstream saw %v, want %s", seen(), want)
	}
	if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-a"}}); err != nil {
		t.Fatal(err)
	}
	postSession(t, base, "e1")
	postSession(t, base, "e2")
	if got := strings.Join(seen()[4:], " "); got != "B-ACCESS:e1 B-ACCESS:e2" {
		t.Errorf("[b, a]: upstream saw %s, want both on b", got)
	}
}

// A limit on a parked account benches it and moves the session on; the login is not switched and
// the keychain is not touched.
func TestSessionLimitOnAParkedAccount(t *testing.T) {
	r := sessionProxy(t, "B-ACCESS")
	base, book, seen := r.base, r.book, r.seen
	if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-c"}}); err != nil {
		t.Fatal(err)
	}
	if status := postSession(t, base, "s1"); status != 200 {
		t.Fatalf("status %d, want c's answer", status)
	}
	if want := "B-ACCESS:s1 C-ACCESS:s1"; strings.Join(seen(), " ") != want {
		t.Errorf("upstream saw %v, want %s", seen(), want)
	}
	if st := readFleet(); st.Bench["uuid-b"].Until.IsZero() {
		t.Error("b must be benched")
	}
	if r.moves() != 0 || keychainToken(t) != "OLD-ACCESS" {
		t.Errorf("the login moved (%d) or the keychain changed (%s)", r.moves(), keychainToken(t))
	}
	if n := book.counts(time.Now().Add(-time.Minute)); n["uuid-c"] != 1 || n["uuid-b"] != 0 {
		t.Errorf("the session must be on c now: %v", n)
	}
}

// A limit on the active account still switches the login, and the session goes along to whatever
// it is placed on next, read from the keychain once that account is the active one.
func TestSessionLimitOnTheActiveAccount(t *testing.T) {
	r := sessionProxy(t, "OLD-ACCESS")
	base, seen := r.base, r.seen
	if err := savePrefs(prefs{Order: []string{"uuid-a", "uuid-b"}}); err != nil {
		t.Fatal(err)
	}
	if status := postSession(t, base, "s1"); status != 200 {
		t.Fatalf("status %d", status)
	}
	if want := "OLD-ACCESS:s1 B-ACCESS:s1"; strings.Join(seen(), " ") != want {
		t.Errorf("upstream saw %v, want %s", seen(), want)
	}
	if r.moves() != 1 || keychainToken(t) != "B-ACCESS" {
		t.Errorf("the login must move to b: moves %d, keychain %s", r.moves(), keychainToken(t))
	}
	if st := readFleet(); st.Bench["uuid-a"].Until.IsZero() {
		t.Error("a must be benched")
	}
}

// The reserve is hard: a running session leaves its account on the next request once the account
// is at its budget.
func TestSessionMovesAtTheReserve(t *testing.T) {
	r := sessionProxy(t)
	base, seen := r.base, r.seen
	if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-c"}, Reserve: map[string]float64{"uuid-b": 30}}); err != nil {
		t.Fatal(err)
	}
	half := time.Now().Add(84 * time.Hour)
	setUsage(t, map[string]Usage{"uuid-b": weekly(60, &half)})
	postSession(t, base, "s1")
	setUsage(t, map[string]Usage{"uuid-b": weekly(70, &half)})
	postSession(t, base, "s1")
	if want := "B-ACCESS:s1 C-ACCESS:s1"; strings.Join(seen(), " ") != want {
		t.Errorf("upstream saw %v, want %s", seen(), want)
	}
}

// A session keeps its account however long it was silent and however far behind another account's
// schedule is: its thinking belongs to the organization that wrote it. Only an account that cannot
// run moves it, and it stays where it moved to, even once the old account is back.
func TestSessionStaysPutWhateverItsSilence(t *testing.T) {
	r := sessionProxy(t)
	base, book, seen := r.base, r.book, r.seen
	half := time.Now().Add(84 * time.Hour)
	setUsage(t, map[string]Usage{"uuid-a": weekly(50, &half), "uuid-b": weekly(55, &half), "uuid-c": weekly(55, &half)})
	postSession(t, base, "s1") // a, pace 1
	silent := func(d time.Duration) {
		book.mu.Lock()
		e := book.entries["s1"]
		e.Seen = time.Now().Add(-d)
		book.entries["s1"] = e
		book.mu.Unlock()
	}
	setUsage(t, map[string]Usage{"uuid-b": weekly(2, &half)}) // b's pace 1.96, twice a's
	for _, d := range []time.Duration{59 * time.Minute, 61 * time.Minute, 3 * time.Hour, 3 * 24 * time.Hour} {
		silent(d)
		postSession(t, base, "s1")
	}
	if want := "OLD-ACCESS:s1 OLD-ACCESS:s1 OLD-ACCESS:s1 OLD-ACCESS:s1 OLD-ACCESS:s1"; strings.Join(seen(), " ") != want {
		t.Errorf("upstream saw %v, want a throughout", seen())
	}

	// Three days silent and its account benched meanwhile: placed anew, and kept there once a is back.
	silent(3 * 24 * time.Hour)
	benchAccount("uuid-a", time.Now().Add(time.Hour), "weekly limit")
	postSession(t, base, "s1")
	if _, err := updateFleet(func(st *fleetState) { delete(st.Bench, "uuid-a") }); err != nil {
		t.Fatal(err)
	}
	postSession(t, base, "s1")
	if got := strings.Join(seen()[5:], " "); got != "B-ACCESS:s1 B-ACCESS:s1" {
		t.Errorf("after the bench: %s, want b, and b again once a is back", got)
	}
}

// A request without a session id goes out as the active login, whatever the pool would pick.
func TestRequestWithoutASessionUsesTheActiveLogin(t *testing.T) {
	r := sessionProxy(t)
	base, seen := r.base, r.seen
	if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-c"}}); err != nil {
		t.Fatal(err)
	}
	postSession(t, base, "")
	if want := "OLD-ACCESS:"; strings.Join(seen(), " ") != want {
		t.Errorf("upstream saw %v, want %s", seen(), want)
	}
}

// The token of a session's account comes from the keychain whenever that account is the active
// login (here Claude Code has refreshed it since the switch), from the vault otherwise.
func TestSessionOnTheActiveAccountReadsTheKeychain(t *testing.T) {
	r := sessionProxy(t)
	base, v, seen := r.base, r.v, r.seen
	if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-a"}}); err != nil {
		t.Fatal(err)
	}
	postSession(t, base, "s1") // b, parked: the vault's B-ACCESS
	if err := switchTo(v, "uuid-b"); err != nil {
		t.Fatal(err)
	}
	v["uuid-a"].OAuth.ExpiresAt = time.Now().Add(24 * time.Hour).UnixMilli() // the fixture's token is long expired
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	blob, err := readCCBlob()
	if err != nil {
		t.Fatal(err)
	}
	next, err := swapOAuth(blob, OAuth{AccessToken: "B-LIVE", RefreshToken: "B-LIVE-R"})
	if err != nil {
		t.Fatal(err)
	}
	if err := secrets.write(ccService, string(next)); err != nil {
		t.Fatal(err)
	}
	postSession(t, base, "s1")
	if err := savePrefs(prefs{Order: []string{"uuid-a"}}); err != nil {
		t.Fatal(err)
	}
	postSession(t, base, "s2") // a, parked now: the vault's copy, which the switch re-captured
	if want := "B-ACCESS:s1 B-LIVE:s1 OLD-ACCESS:s2"; strings.Join(seen(), " ") != want {
		t.Errorf("upstream saw %v, want %s", seen(), want)
	}
}

// A parked account's token about to expire is refreshed into the vault before it goes out; the
// active account's never is (rule 3), whatever its stale vault copy says.
func TestSessionRefreshesOnlyAParkedToken(t *testing.T) {
	r := sessionProxy(t)
	base, v, seen := r.base, r.v, r.seen
	fakeTokens(t)
	v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(time.Minute).UnixMilli()
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if err := savePrefs(prefs{Order: []string{"auto", "uuid-c"}}); err != nil {
		t.Fatal(err)
	}
	postSession(t, base, "s1") // a: STALE-A in the vault has no expiry, OLD-ACCESS goes out
	postSession(t, base, "s2") // b: refreshed first
	if want := "OLD-ACCESS:s1 B-FRESH:s2"; strings.Join(seen(), " ") != want {
		t.Errorf("upstream saw %v, want %s", seen(), want)
	}
	stored, err := loadVault()
	if err != nil {
		t.Fatal(err)
	}
	if stored["uuid-b"].OAuth.RefreshToken != "B-REFRESH-2" || stored["uuid-a"].OAuth.AccessToken != "STALE-A" {
		t.Errorf("vault: b %q, a %q", stored["uuid-b"].OAuth.RefreshToken, stored["uuid-a"].OAuth.AccessToken)
	}
}

// Assignments survive a restart with the time each session was last seen, written when an
// assignment changes and at most every sessionSeenWrite otherwise, and go once not seen for 30 days.
func TestSessionBookPersists(t *testing.T) {
	sandbox(t)
	now := time.Now()
	run := []candidate{{Account: &Account{UUID: "a"}, Pooled: true, standing: standing{Pace: 1}}, {Account: &Account{UUID: "b"}, Pooled: true, standing: standing{Pace: 1}}}
	book := loadSessionBook(sessionsPath(), now)
	book.place("s1", run, nil, now.Add(-10*time.Minute))
	book.place("s2", run, nil, now)

	if err := os.Remove(sessionsPath()); err != nil {
		t.Fatal(err)
	}
	book.place("s2", run, nil, now.Add(time.Minute))
	if _, err := os.Stat(sessionsPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a request within sessionSeenWrite of the last write must not write")
	}
	book.place("s3", run, nil, now.Add(time.Minute))

	again := loadSessionBook(sessionsPath(), now.Add(time.Hour))
	if e := again.entries["s1"]; e.Account != "a" || !e.Seen.Equal(now.Add(-10*time.Minute)) {
		t.Errorf("s1 after the restart: %+v", e)
	}
	if again.entries["s2"].Account != "b" || again.entries["s3"].Account == "" {
		t.Errorf("assignments lost: %+v", again.entries)
	}
	if kept := loadSessionBook(sessionsPath(), now.Add(29*24*time.Hour)); len(kept.entries) != 3 {
		t.Errorf("29 days later every session is remembered: %+v", kept.entries)
	}
	if later := loadSessionBook(sessionsPath(), now.Add(31*24*time.Hour)); len(later.entries) != 0 {
		t.Errorf("31 days later nothing is left: %+v", later.entries)
	}
	// A session not seen for 30 days goes with the next write.
	book.mu.Lock()
	book.entries["s1"] = sessionEntry{Account: "a", Seen: now.Add(-31 * 24 * time.Hour)}
	book.mu.Unlock()
	book.place("s4", run, nil, now.Add(2*time.Minute))
	if _, ok := loadSessionBook(sessionsPath(), now.Add(3*time.Minute)).entries["s1"]; ok {
		t.Error("s1 must be dropped after 30 days unseen")
	}
}

// A restart does not make remembered sessions live: six sessions last seen 20 hours ago neither
// count as serving nor push new ones off their account. And a session that has run for more than a
// day without any other change survives a restart. (Review round 1.)
func TestSessionBookRestartKeepsTheirAge(t *testing.T) {
	sandbox(t)
	now := time.Now()
	run := []candidate{{Account: &Account{UUID: "a"}, Pooled: true, standing: standing{Pace: 1}}, {Account: &Account{UUID: "b"}, Pooled: true, standing: standing{Pace: 1}}}
	book := loadSessionBook(sessionsPath(), now.Add(-20*time.Hour))
	for i, id := range []string{"s1", "s2", "s3", "s4", "s5", "s6"} {
		book.place(id, run[:1], nil, now.Add(-20*time.Hour).Add(time.Duration(i)*time.Second))
	}
	again := loadSessionBook(sessionsPath(), now)
	if n := again.counts(now.Add(-activePollInterval)); len(n) != 0 {
		t.Errorf("serving after the restart: %v", n)
	}
	var got []string
	for _, id := range []string{"n1", "n2", "n3"} {
		got = append(got, again.place(id, run, nil, now))
	}
	if strings.Join(got, "") != "aba" {
		t.Errorf("three new sessions went to %v, want a, b, a", got)
	}

	long := loadSessionBook(sessionsPath(), now)
	for at := now; at.Before(now.Add(25 * time.Hour)); at = at.Add(30 * time.Minute) {
		long.place("marathon", run, nil, at)
	}
	end := now.Add(25 * time.Hour)
	if e, ok := loadSessionBook(sessionsPath(), end).entries["marathon"]; !ok || end.Sub(e.Seen) > sessionSeenWrite+30*time.Minute {
		t.Errorf("a session running for 25 hours must survive a restart: %+v, %v", e, ok)
	}
}

// The reserve is hard on the proxy too: with every account at its limit or its reserve and the login
// held back only by its reserve, the proxy answers itself, in Anthropic's error shape, saying when
// the first account comes back. Accounts simply at their limit go upstream as before, and so does a
// login switched to by hand, which runs to its real limit.
func TestSessionReserveIsHard(t *testing.T) {
	r := sessionProxy(t)
	half := time.Now().Add(84 * time.Hour)
	at := func(pct float64, reserve float64) {
		t.Helper()
		if err := savePrefs(prefs{Reserve: map[string]float64{"uuid-a": reserve, "uuid-b": reserve, "uuid-c": reserve}}); err != nil {
			t.Fatal(err)
		}
		setUsage(t, map[string]Usage{"uuid-a": weekly(pct, &half), "uuid-b": weekly(pct, &half), "uuid-c": weekly(pct, &half)})
	}
	post := func(id string) (int, string) {
		t.Helper()
		status, _, body := postFull(t, r.base, id)
		return status, body
	}

	at(80, 25)
	want := "every Claude account is at its limit or its reserve; the first one comes back " + half.Local().Format("02.01.2006 15:04")
	for _, id := range []string{"s1", ""} {
		status, h, body := postFull(t, r.base, id)
		var e struct {
			Type  string `json:"type"`
			Error struct{ Type, Message string }
		}
		if err := json.Unmarshal([]byte(body), &e); err != nil || status != 429 || e.Type != "error" || e.Error.Type != "rate_limit_error" || !strings.Contains(e.Error.Message, want) {
			t.Errorf("session %q at the reserve: %d %s", id, status, body)
		}
		// A usage refusal as Claude Code reads one, so it shows it instead of retrying a throttle.
		if h.Get("Anthropic-Ratelimit-Unified-Status") != "rejected" || h.Get("Anthropic-Ratelimit-Unified-Reset") != fmt.Sprint(half.Unix()) ||
			h.Get("Anthropic-Ratelimit-Unified-Representative-Claim") != "seven_day" || h.Get("Retry-After") != "" {
			t.Errorf("session %q: refusal headers %v", id, h)
		}
		if _, _, limited := claudeLimit(&http.Response{StatusCode: status, Header: h}, time.Now()); !limited {
			t.Errorf("session %q: claudeLimit does not read the proxy's own 429 as a usage refusal", id)
		}
	}
	if len(r.seen()) != 0 {
		t.Errorf("nothing may reach upstream past a reserve: %v", r.seen())
	}
	if st := readFleet(); len(st.Bench) != 0 {
		t.Errorf("the proxy's own answer benched %v", st.Bench)
	}
	if n := r.seenNotices(); len(n) != 1 || !strings.Contains(n[0], want) {
		t.Errorf("one notice for the panel: %q", n)
	}

	recordLogin("uuid-a", true) // what vibemon switch, the panel or the tray write
	if status, _ := post("s1"); status != 200 || strings.Join(r.seen(), " ") != "OLD-ACCESS:s1" {
		t.Errorf("a login held by hand runs to its real limit: %d, upstream %v", status, r.seen())
	}
	releaseHold()
	at(100, 0)
	if post("s2"); strings.Join(r.seen()[1:], " ") != "OLD-ACCESS:s2" {
		t.Errorf("no reserve involved: the request goes upstream as before, upstream saw %v", r.seen())
	}
}

// tokenEndpoint answers every refresh with status (and Retry-After, when set) and counts the calls.
func tokenEndpoint(t *testing.T, status int, retryAfter string) *atomic.Int32 {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
		io.WriteString(w, `{"error":"no"}`)
	}))
	t.Cleanup(srv.Close)
	old := tokenURL
	tokenURL = srv.URL
	t.Cleanup(func() { tokenURL = old })
	return &hits
}

// A refresh the token endpoint throttles is not asked again before its Retry-After: the token, still
// good for minutes, goes out meanwhile, and a throttle never reads as a dead login (rule 4).
func TestSessionRefreshBacksOff(t *testing.T) {
	r := sessionProxy(t)
	hits := tokenEndpoint(t, http.StatusTooManyRequests, "600")
	r.v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(4 * time.Minute).UnixMilli()
	if err := saveVault(r.v); err != nil {
		t.Fatal(err)
	}
	if err := savePrefs(prefs{Order: []string{"uuid-b"}}); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		postSession(t, r.base, "s1")
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("%d refresh attempts for 10 requests against a 429 with Retry-After 600, want 1", n)
	}
	if got := r.seen(); len(got) != 10 || got[9] != "B-ACCESS:s1" {
		t.Errorf("the unexpired token must go out meanwhile: %v", got)
	}
	if stored, _ := loadVault(); stored["uuid-b"].NeedsReauth {
		t.Error("a throttle must never flag a dead login")
	}
}

// An expired token whose refresh failed for a passing reason keeps its account from being placed
// until the next try; a refresh the token endpoint rejects flags the login as dead, as the monitor's
// parked path does.
func TestSessionExpiredTokenWaitsOrDies(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		dead   bool
	}{{"server fault", http.StatusServiceUnavailable, false}, {"rejected grant", http.StatusBadRequest, true}} {
		t.Run(tc.name, func(t *testing.T) {
			r := sessionProxy(t)
			hits := tokenEndpoint(t, tc.status, "")
			r.v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(-time.Minute).UnixMilli()
			if err := saveVault(r.v); err != nil {
				t.Fatal(err)
			}
			if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-c"}}); err != nil {
				t.Fatal(err)
			}
			postSession(t, r.base, "s1")
			postSession(t, r.base, "s2")
			if got := strings.Join(r.seen(), " "); got != "C-ACCESS:s1 C-ACCESS:s2" {
				t.Errorf("b cannot serve: upstream saw %s", got)
			}
			if n := hits.Load(); n != 1 {
				t.Errorf("%d refresh attempts, want 1", n)
			}
			if stored, _ := loadVault(); stored["uuid-b"].NeedsReauth != tc.dead {
				t.Errorf("NeedsReauth = %v, want %v", stored["uuid-b"].NeedsReauth, tc.dead)
			}
		})
	}
}

// setKeychainToken stands in for Claude Code refreshing its own token: the keychain item's access
// token changes, everything else in it stays.
func setKeychainToken(t *testing.T, token string) {
	t.Helper()
	blob, err := readCCBlob()
	if err != nil {
		t.Fatal(err)
	}
	next, err := swapOAuth(blob, OAuth{AccessToken: token, RefreshToken: token + "-R", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()})
	if err != nil {
		t.Fatal(err)
	}
	if err := secrets.write(ccService, string(next)); err != nil {
		t.Fatal(err)
	}
}

// staleCaches lets the proxy keep what it has read for an hour from here on, as if a switch landed
// inside its 5 s caches.
func staleCaches(t *testing.T) {
	t.Helper()
	old := proxyTokenTTL
	proxyTokenTTL = time.Hour
	t.Cleanup(func() { proxyTokenTTL = old })
}

// Rule 3 behind a stale cache: a session placed on b, whose vault token is about to expire, after b
// became Claude Code's login while the proxy still holds a as active. The check under vault.lock
// finds b active: nothing is refreshed, and the keychain's token goes out.
func TestSessionNeverRefreshesAnAccountThatBecameActive(t *testing.T) {
	r := sessionProxy(t)
	hits := tokenEndpoint(t, http.StatusOK, "")
	r.v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(4 * time.Minute).UnixMilli()
	if err := saveVault(r.v); err != nil {
		t.Fatal(err)
	}
	postSession(t, r.base, "s1") // a, and both caches filled
	staleCaches(t)
	unlock := lockVault()
	v, _ := loadVault()
	if err := switchTo(v, "uuid-b"); err != nil {
		t.Fatal(err)
	}
	unlock()
	setKeychainToken(t, "B-LIVE")
	postSession(t, r.base, "s2") // b by the spread, with a still active in the cache
	if n := hits.Load(); n != 0 {
		t.Errorf("the active account's token was refreshed %d times", n)
	}
	if got := strings.Join(r.seen(), " "); got != "OLD-ACCESS:s1 B-LIVE:s2" {
		t.Errorf("upstream saw %s, want b's keychain token for s2", got)
	}
}

// Rule 3 with the keychain unreadable: which account is active cannot be told, so nothing is
// refreshed; the parked token, not yet expired, goes out as it is.
func TestSessionRefreshesNothingWithoutTheKeychain(t *testing.T) {
	r := sessionProxy(t)
	hits := tokenEndpoint(t, http.StatusOK, "")
	r.v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(4 * time.Minute).UnixMilli()
	if err := saveVault(r.v); err != nil {
		t.Fatal(err)
	}
	postSession(t, r.base, "s1")
	staleCaches(t)
	if err := secrets.write(ccService, "not json"); err != nil {
		t.Fatal(err)
	}
	postSession(t, r.base, "s2")
	if n := hits.Load(); n != 0 {
		t.Errorf("%d refreshes with the keychain unreadable", n)
	}
	if got := strings.Join(r.seen(), " "); got != "OLD-ACCESS:s1 B-ACCESS:s2" {
		t.Errorf("upstream saw %s", got)
	}
}

// A 401 on a parked account's token, which no refresh renews (the token endpoint is out of reach), is
// tried once more on the same account, then moves the request on once, to the next account, without a
// bench: a rejected token says nothing about the account's quota.
func TestSessionRejectedParkedTokenMovesOnce(t *testing.T) {
	r := sessionProxy(t)
	r.set(func(r *sessionRig) { r.rejected = []string{"B-ACCESS", "C-ACCESS"} })
	if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-c", "uuid-a"}}); err != nil {
		t.Fatal(err)
	}
	if status := postSession(t, r.base, "s1"); status != http.StatusUnauthorized {
		t.Errorf("status %d: the second 401 must go back, not be chased", status)
	}
	if got := strings.Join(r.seen(), " "); got != "B-ACCESS:s1 B-ACCESS:s1 C-ACCESS:s1" {
		t.Errorf("upstream saw %s, want b twice, then c once", got)
	}
	if st := readFleet(); len(st.Bench) != 0 {
		t.Errorf("a rejected token benched %v", st.Bench)
	}
	r.set(func(r *sessionRig) { r.rejected = []string{"B-ACCESS"} })
	if status := postSession(t, r.base, "s2"); status != 200 {
		t.Errorf("s2: status %d", status)
	}
	if got := strings.Join(r.seen()[3:], " "); got != "B-ACCESS:s2 B-ACCESS:s2 C-ACCESS:s2" {
		t.Errorf("s2 after the 401 on b: %s", got)
	}
}

// A read between a switch's keychain write and its ~/.claude.json patch, against a view older than
// the switch's refresh of the new token: the token matches nothing in the view, the identity still
// names a. Taken as it reads, a's session would leave with b's token; read again, the token decides.
func TestSessionTornSwitchRead(t *testing.T) {
	r := sessionProxy(t)
	r.v["uuid-a"].OAuth.ExpiresAt = time.Now().Add(24 * time.Hour).UnixMilli()
	if err := saveVault(r.v); err != nil {
		t.Fatal(err)
	}
	if err := savePrefs(prefs{Order: []string{"uuid-a", "uuid-c"}}); err != nil {
		t.Fatal(err)
	}
	postSession(t, r.base, "s0")
	stale, err := readPoolView()
	if err != nil {
		t.Fatal(err)
	}
	var served atomic.Bool
	poolReader = func() (poolView, error) { // the next read is the view from before the switch
		if served.CompareAndSwap(false, true) {
			return stale, nil
		}
		return readPoolView()
	}
	t.Cleanup(func() { poolReader = readPoolView })
	unlock := lockVault()
	v, _ := loadVault()
	v["uuid-b"].OAuth.AccessToken = "B-NEW" // takeOver refreshed b before switching to it
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	unlock()
	setKeychainToken(t, "B-NEW") // the keychain is written, ~/.claude.json still names a
	postSession(t, r.base, "s1")
	if got := r.seen()[1]; got != "STALE-A:s1" {
		t.Errorf("a's session left as %s, want a's own token from the vault", got)
	}
}

// A session id is a client header kept in memory and on disk: one longer than 128 bytes or with
// anything but printable ASCII is no session id, and the request goes out as the active login.
func TestSessionIDIsChecked(t *testing.T) {
	r := sessionProxy(t)
	if err := savePrefs(prefs{Order: []string{"uuid-b"}}); err != nil {
		t.Fatal(err)
	}
	ok := strings.Repeat("x", 128)
	for _, id := range []string{strings.Repeat("x", 129), "s\u00fc1", "s\t1", ok} {
		postSession(t, r.base, id)
	}
	got := r.seen()
	for i, want := range []string{"OLD-ACCESS", "OLD-ACCESS", "OLD-ACCESS", "B-ACCESS"} {
		if !strings.HasPrefix(got[i], want+":") {
			t.Errorf("request %d went out as %s, want %s", i, strings.SplitN(got[i], ":", 2)[0], want)
		}
	}
	if n := r.book.counts(time.Now().Add(-time.Minute)); n["uuid-b"] != 1 || len(n) != 1 {
		t.Errorf("only the well-formed id may be kept: %v", n)
	}
}

// A limit on an account that left parked and has become the login since: the login is switched, as
// for any limit on the login, not just the account benched. (Review round 1.)
func TestSessionLimitOnAnAccountThatBecameTheLogin(t *testing.T) {
	r := sessionProxy(t)
	if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-c"}}); err != nil {
		t.Fatal(err)
	}
	postSession(t, r.base, "s0") // b, and the proxy holds a as the login
	staleCaches(t)
	r.set(func(r *sessionRig) { r.refused = []string{"B-ACCESS"} })
	unlock := lockVault()
	v, _ := loadVault()
	if err := switchTo(v, "uuid-b"); err != nil {
		t.Fatal(err)
	}
	unlock()
	if status := postSession(t, r.base, "s1"); status != 200 {
		t.Errorf("status %d", status)
	}
	if r.moves() != 1 || keychainToken(t) != "C-ACCESS" {
		t.Errorf("the login must move off b: moves %d, keychain %s", r.moves(), keychainToken(t))
	}
}

// A burst of parallel requests on one account whose token is about to expire asks the token endpoint
// once: the rest queue on vault.lock and find the backoff the first one's failure set. (Review
// round 2: 12 requests made 8 attempts, each counted as a failure.)
func TestSessionBurstRefreshesOnce(t *testing.T) {
	r := sessionProxy(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		time.Sleep(30 * time.Millisecond)
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	old := tokenURL
	tokenURL = srv.URL
	t.Cleanup(func() { tokenURL = old })
	r.v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(4 * time.Minute).UnixMilli()
	if err := saveVault(r.v); err != nil {
		t.Fatal(err)
	}
	if err := savePrefs(prefs{Order: []string{"uuid-b"}}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() { defer wg.Done(); postSession(t, r.base, fmt.Sprintf("s%d", i)) }()
	}
	wg.Wait()
	if n := hits.Load(); n != 1 {
		t.Errorf("%d refresh attempts for one throttled burst, want 1", n)
	}
}

// The refresh backoff doubles with each failure and starts over once a refresh works. (Review round
// 2: after waits of 2, 4 and 8 minutes and a success, the next failure waited 16.)
func TestSessionRefreshBackoffStartsOverAfterASuccess(t *testing.T) {
	_, _, _, v := switchFixture(t)
	status := http.StatusServiceUnavailable
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		io.WriteString(w, `{"access_token":"B2","refresh_token":"B2-R","expires_in":120}`)
	}))
	t.Cleanup(srv.Close)
	old := tokenURL
	tokenURL = srv.URL
	t.Cleanup(func() { tokenURL = old })
	v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(4 * time.Minute).UnixMilli()
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	p := &authProxy{}
	load := func() *Account { v, _ := loadVault(); return v["uuid-b"] }
	wait := func() time.Duration {
		p.refreshMu.Lock()
		defer p.refreshMu.Unlock()
		s := p.refreshWait["uuid-b"]
		d := time.Until(s.until).Round(time.Minute)
		s.until = time.Now().Add(-time.Second) // let the next request try again
		p.refreshWait["uuid-b"] = s
		return d
	}
	setStatus := func(s int) { mu.Lock(); status = s; mu.Unlock() }
	var waits []time.Duration
	for range 3 {
		p.parkedCreds(load())
		waits = append(waits, wait())
	}
	setStatus(http.StatusOK)
	if c, err := p.parkedCreds(load()); err != nil || c.token != "B2" {
		t.Fatalf("the refresh that works: %+v %v", c, err)
	}
	setStatus(http.StatusServiceUnavailable)
	p.parkedCreds(load()) // B2 expires in two minutes: refreshed again, fails once
	waits = append(waits, wait())
	want := []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 2 * time.Minute}
	if fmt.Sprint(waits) != fmt.Sprint(want) {
		t.Errorf("waits %v, want %v", waits, want)
	}
}

// The proxy's own refusal names the window that comes back first, as the API's refusals do.
func TestFirstReturn(t *testing.T) {
	now := time.Now()
	in := func(d time.Duration) time.Time { return now.Add(d) }
	cases := []struct {
		name    string
		skipped []candidate
		until   time.Time
		claim   string
	}{
		{"nothing known", []candidate{{}}, time.Time{}, "seven_day"},
		{"a session window first", []candidate{{Until: in(80 * time.Hour), window: "seven_day"}, {Until: in(2 * time.Hour), window: "five_hour"}}, in(2 * time.Hour), "five_hour"},
		{"a week first", []candidate{{Until: in(80 * time.Hour), window: "seven_day"}}, in(80 * time.Hour), "seven_day"},
		{"a short bench reads as the session's", []candidate{{Until: in(3 * time.Hour)}}, in(3 * time.Hour), "five_hour"},
		{"a long one as the week's", []candidate{{Until: in(30 * time.Hour)}}, in(30 * time.Hour), "seven_day"},
	}
	for _, tc := range cases {
		if until, claim := firstReturn(tc.skipped, now); !until.Equal(tc.until) || claim != tc.claim {
			t.Errorf("%s: %v %s, want %v %s", tc.name, until, claim, tc.until, tc.claim)
		}
	}
}

// A request without a session id runs on the login, so the login is judged itself: past its reserve
// it gets the proxy's 429 although other accounts could run. (Review round 2.)
func TestRequestWithoutASessionRespectsTheLoginsReserve(t *testing.T) {
	r := sessionProxy(t)
	if err := savePrefs(prefs{Reserve: map[string]float64{"uuid-a": 25}}); err != nil {
		t.Fatal(err)
	}
	half := time.Now().Add(84 * time.Hour)
	setUsage(t, map[string]Usage{"uuid-a": weekly(80, &half)})
	if status, _, body := postFull(t, r.base, ""); status != 429 || !strings.Contains(body, "reserve") || len(r.seen()) != 0 {
		t.Errorf("a at 80%% of a 75%% budget: %d %s, upstream %v", status, body, r.seen())
	}
	if status := postSession(t, r.base, "s1"); status != 200 || r.seen()[0] != "B-ACCESS:s1" {
		t.Errorf("a session still runs on b: %d %v", status, r.seen())
	}
}

// The login's reserve holds whether the order lists the login or not. (Review round 2: an unlisted
// login at 80% of a 75% budget served the session once the listed accounts were spent.)
func TestUnlistedLoginKeepsItsReserve(t *testing.T) {
	r := sessionProxy(t)
	if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-c"}, Reserve: map[string]float64{"uuid-a": 25}}); err != nil {
		t.Fatal(err)
	}
	half := time.Now().Add(84 * time.Hour)
	setUsage(t, map[string]Usage{"uuid-a": weekly(80, &half), "uuid-b": weekly(100, &half), "uuid-c": weekly(100, &half)})
	if status, _, body := postFull(t, r.base, "s1"); status != 429 || len(r.seen()) != 0 {
		t.Errorf("the unlisted login past its reserve served the session: %d %s, upstream %v", status, body, r.seen())
	}
}

// A limit on the session's account with only the login left, held back by its reserve: the answer is
// the proxy's own refusal with its message and notice, not the first account's 429. (Review round 2.)
func TestSessionLimitEndingAtAReservedLogin(t *testing.T) {
	r := sessionProxy(t, "B-ACCESS")
	if err := savePrefs(prefs{Order: []string{"uuid-b"}, Reserve: map[string]float64{"uuid-a": 25}}); err != nil {
		t.Fatal(err)
	}
	half := time.Now().Add(84 * time.Hour)
	setUsage(t, map[string]Usage{"uuid-a": weekly(80, &half)})
	status, h, body := postFull(t, r.base, "s1")
	if status != 429 || !strings.Contains(body, "at its limit or its reserve") || h.Get("Anthropic-Ratelimit-Unified-Status") != "rejected" {
		t.Errorf("%d %v %s", status, h, body)
	}
	if got := strings.Join(r.seen(), " "); got != "B-ACCESS:s1" {
		t.Errorf("upstream saw %s", got)
	}
	if n := r.seenNotices(); len(n) != 1 {
		t.Errorf("notices %q", n)
	}
	if st := readFleet(); st.Bench["uuid-b"].Until.IsZero() || len(st.Bench) != 1 {
		t.Errorf("b, refused upstream, must be benched, and nothing else: %v", st.Bench)
	}
}

// A login the vault does not hold (keychain token and ~/.claude.json name no stored account) cannot
// be told from a parked account: nothing is refreshed, and the parked token, not yet expired, goes
// out as it is. (Review round 2: removing this refusal left the suite green.)
func TestSessionRefreshesNothingForALoginTheVaultDoesNotHold(t *testing.T) {
	r := sessionProxy(t)
	hits := tokenEndpoint(t, http.StatusOK, "")
	r.v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(4 * time.Minute).UnixMilli()
	if err := saveVault(r.v); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeJSONPath(), []byte(`{"oauthAccount":{"accountUuid":"uuid-z","emailAddress":"z@x.io"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := savePrefs(prefs{Order: []string{"uuid-b"}}); err != nil {
		t.Fatal(err)
	}
	postSession(t, r.base, "s1")
	if n := hits.Load(); n != 0 {
		t.Errorf("%d refreshes with a login the vault does not hold", n)
	}
	if got := strings.Join(r.seen(), " "); got != "B-ACCESS:s1" {
		t.Errorf("upstream saw %s", got)
	}
}

// The upgrade: sessions.json as 110f3ac wrote it (id to account and last seen) loads as it is, and
// each session runs on its account again, however long ago it was seen within the 30 days.
func TestSessionBookLoadsTheFormerFormat(t *testing.T) {
	r := sessionProxy(t)
	seen := func(ago time.Duration) string { return time.Now().Add(-ago).UTC().Format(time.RFC3339Nano) }
	written := `{"s-recent":{"account":"uuid-b","seen":"` + seen(5*time.Minute) + `"},` +
		`"s-old":{"account":"uuid-c","seen":"` + seen(23*time.Hour) + `"}}`
	if err := os.WriteFile(sessionsPath(), []byte(written), 0o600); err != nil {
		t.Fatal(err)
	}
	book := loadSessionBook(sessionsPath(), time.Now())
	if len(book.entries) != 2 || book.entries["s-recent"].Account != "uuid-b" || book.entries["s-old"].Account != "uuid-c" ||
		time.Since(book.entries["s-old"].Seen) < 23*time.Hour {
		t.Fatalf("loaded %+v", book.entries)
	}
	r.book.mu.Lock()
	r.book.entries = book.entries
	r.book.mu.Unlock()
	postSession(t, r.base, "s-old")
	postSession(t, r.base, "s-recent")
	if got := strings.Join(r.seen(), " "); got != "C-ACCESS:s-old B-ACCESS:s-recent" {
		t.Errorf("upstream saw %s", got)
	}
}

// Past sessionBookCap the least recently seen sessions go, so a client inventing ids cannot grow the
// book without bound.
func TestSessionBookIsCapped(t *testing.T) {
	sandbox(t)
	now := time.Now()
	book := loadSessionBook(sessionsPath(), now)
	for i := range sessionBookCap + 5 {
		book.entries[fmt.Sprintf("s%05d", i)] = sessionEntry{Account: "a", Seen: now.Add(time.Duration(i) * time.Second)}
	}
	book.mu.Lock()
	book.saveLocked(now)
	book.mu.Unlock()
	again := loadSessionBook(sessionsPath(), now)
	if len(again.entries) != sessionBookCap {
		t.Fatalf("%d entries, want %d", len(again.entries), sessionBookCap)
	}
	for i := range 5 {
		if _, ok := again.entries[fmt.Sprintf("s%05d", i)]; ok {
			t.Errorf("s%05d, among the least recently seen, must go", i)
		}
	}
}

// A 401 on a parked account's token does not move the session: the token is refreshed once and the
// request goes out again on the same account, which keeps the session. Only a dead login, or the
// new token rejected too, moves it. (Review of session-stays-put, round 1: one 401 moved it for good.)
func TestSessionRejectedTokenIsRenewedFirst(t *testing.T) {
	t.Run("renewed", func(t *testing.T) {
		r := sessionProxy(t)
		fakeTokens(t)
		if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-c"}}); err != nil {
			t.Fatal(err)
		}
		postSession(t, r.base, "s1")
		r.set(func(r *sessionRig) { r.rejected = []string{"B-ACCESS"} })
		if status := postSession(t, r.base, "s1"); status != 200 {
			t.Errorf("status %d", status)
		}
		postSession(t, r.base, "s1")
		postSession(t, r.base, "s2")
		if got := strings.Join(r.seen(), " "); got != "B-ACCESS:s1 B-ACCESS:s1 B-FRESH:s1 B-FRESH:s1 B-FRESH:s2" {
			t.Errorf("upstream saw %s", got)
		}
	})
	t.Run("a 401 that passes", func(t *testing.T) {
		r := sessionProxy(t) // the token endpoint is out of reach: nothing renews the token
		if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-c"}}); err != nil {
			t.Fatal(err)
		}
		postSession(t, r.base, "s1")
		r.set(func(r *sessionRig) { r.rejected, r.rejectOnce = []string{"B-ACCESS"}, true })
		postSession(t, r.base, "s1")
		postSession(t, r.base, "s2")
		if got := strings.Join(r.seen(), " "); got != "B-ACCESS:s1 B-ACCESS:s1 B-ACCESS:s1 B-ACCESS:s2" {
			t.Errorf("upstream saw %s, want s1 kept on b", got)
		}
	})
	t.Run("rejected again", func(t *testing.T) {
		r := sessionProxy(t)
		fakeTokens(t)
		if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-c"}}); err != nil {
			t.Fatal(err)
		}
		r.set(func(r *sessionRig) { r.rejected = []string{"B-ACCESS", "B-FRESH"} })
		if status := postSession(t, r.base, "s1"); status != 200 {
			t.Errorf("status %d", status)
		}
		if got := strings.Join(r.seen(), " "); got != "B-ACCESS:s1 B-FRESH:s1 C-ACCESS:s1" {
			t.Errorf("upstream saw %s", got)
		}
	})
	t.Run("dead login", func(t *testing.T) {
		r := sessionProxy(t)
		tokenEndpoint(t, http.StatusBadRequest, "")
		if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-c"}}); err != nil {
			t.Fatal(err)
		}
		r.set(func(r *sessionRig) { r.rejected = []string{"B-ACCESS"} })
		postSession(t, r.base, "s1")
		postSession(t, r.base, "s1")
		if got := strings.Join(r.seen(), " "); got != "B-ACCESS:s1 C-ACCESS:s1 C-ACCESS:s1" {
			t.Errorf("upstream saw %s", got)
		}
		if stored, _ := loadVault(); !stored["uuid-b"].NeedsReauth {
			t.Error("a refresh the token endpoint rejects flags the login as dead")
		}
	})
}

// A session that has an account never goes out on another one unrecorded. When the vault or the
// keychain cannot be read, it gets the proxy's 503 and runs on its account again afterwards; a new
// session goes out as before. (Review of session-stays-put, round 1.)
func TestSessionWaitsForAnUnreadableAccount(t *testing.T) {
	r := sessionProxy(t)
	if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-c"}}); err != nil {
		t.Fatal(err)
	}
	postSession(t, r.base, "s1")
	t.Cleanup(func() { poolReader = readPoolView })
	poolReader = func() (poolView, error) { return poolView{}, errors.New("keychain busy") }
	status, _, body := postFull(t, r.base, "s1")
	postSession(t, r.base, "s2") // new: goes out as the login, as before
	poolReader = readPoolView
	if status != http.StatusServiceUnavailable || !strings.Contains(body, `"api_error"`) || !strings.Contains(body, "keychain busy") {
		t.Errorf("unreadable vault: %d %s", status, body)
	}
	postSession(t, r.base, "s1")
	if got := strings.Join(r.seen(), " "); got != "B-ACCESS:s1 OLD-ACCESS:s2 B-ACCESS:s1" {
		t.Errorf("upstream saw %s", got)
	}

	if err := secrets.write(ccService, "not json"); err != nil {
		t.Fatal(err)
	}
	if status, _, body := postFull(t, r.base, "s1"); status != http.StatusServiceUnavailable {
		t.Errorf("unreadable keychain: %d %s", status, body)
	}
	if st := readFleet(); len(st.Bench) != 0 {
		t.Errorf("a 503 of the proxy's own benched %v", st.Bench)
	}
}

// With nothing in the pool to place it on, a session goes out on the login, and that is a move like
// any other: recorded, and the session stays on the login once its old account is back. (Review of
// session-stays-put, round 1: it returned, two unrecorded changes of account.)
func TestSessionOnTheLoginStaysThere(t *testing.T) {
	r := sessionProxy(t)
	if err := savePrefs(prefs{Order: []string{"uuid-b"}}); err != nil {
		t.Fatal(err)
	}
	postSession(t, r.base, "s1")
	benchAccount("uuid-b", time.Now().Add(time.Hour), "5h limit")
	postSession(t, r.base, "s1")
	if _, err := updateFleet(func(st *fleetState) { delete(st.Bench, "uuid-b") }); err != nil {
		t.Fatal(err)
	}
	postSession(t, r.base, "s1")
	postSession(t, r.base, "s2")
	if got := strings.Join(r.seen(), " "); got != "B-ACCESS:s1 OLD-ACCESS:s1 OLD-ACCESS:s1 B-ACCESS:s2" {
		t.Errorf("upstream saw %s", got)
	}
	if n := r.book.counts(time.Now().Add(-time.Minute)); n["uuid-a"] != 1 {
		t.Errorf("s1 must be recorded on the login: %v", n)
	}
}

// An API key in the vault is vibemon serve's alone: a session on the proxy is never placed on it,
// even with the key named first in the order, and when every login is benched the last resort is
// Claude Code's login, not the key. The key is neither refreshed, benched nor flagged on the way.
func TestSessionNeverRunsOnAnAPIKey(t *testing.T) {
	r := sessionProxy(t)
	refreshes := tokenEndpoint(t, http.StatusBadRequest, "")
	const key = "key:anthropic-1"
	r.v[key] = &Account{UUID: key, Email: "anthropic-1", Label: "anthropic-1", APIKey: "sk-ant-api03-k"}
	if err := saveVault(r.v); err != nil {
		t.Fatal(err)
	}
	if err := savePrefs(prefs{Order: []string{key, "uuid-b", autoSlot}}); err != nil {
		t.Fatal(err)
	}
	postSession(t, r.base, "s1")
	for _, k := range []string{"uuid-a", "uuid-b", "uuid-c"} {
		benchAccount(k, time.Now().Add(time.Hour), "5h limit")
	}
	postSession(t, r.base, "s1")
	postSession(t, r.base, "s2")
	if got := strings.Join(r.seen(), " "); got != "B-ACCESS:s1 OLD-ACCESS:s1 OLD-ACCESS:s2" {
		t.Errorf("upstream saw %s, want b, then the login for both", got)
	}
	if n := r.book.counts(time.Now().Add(-time.Minute)); n[key] != 0 || n["uuid-a"] != 2 {
		t.Errorf("sessions by account: %v, want both on the login", n)
	}
	if n := refreshes.Load(); n != 0 {
		t.Errorf("the token endpoint was asked %d times", n)
	}
	if b, benched := readFleet().Bench[key]; benched {
		t.Errorf("the key was benched: %+v", b)
	}
	v, err := loadVault()
	if err != nil {
		t.Fatal(err)
	}
	if a := v[key]; a == nil || a.NeedsReauth || a.APIKey != "sk-ant-api03-k" {
		t.Errorf("the key's entry changed: %+v", a)
	}
}

func TestModelFamily(t *testing.T) {
	for id, want := range map[string]string{
		"claude-fable-5-2": "fable", "claude-sonnet-5-5": "sonnet", "claude-opus-5-5[1m]": "opus",
		"claude-haiku-5-5-20261101": "haiku", "CLAUDE-FABLE-5-2": "fable", "fable": "fable",
		"claude-mythos-5-2": "", "": "", "claude-fabled-1": "",
	} {
		if got := modelFamily(id); got != want {
			t.Errorf("%q: %q, want %q", id, got, want)
		}
	}
}

func TestRequestModel(t *testing.T) {
	for body, want := range map[string]string{
		`{"model":"claude-fable-5-2","messages":[]}`:                                   "claude-fable-5-2",
		`{"max_tokens":10,"messages":[{"content":"model"}],"model":"claude-opus-5-5"}`: "claude-opus-5-5",
		`{"messages":[]}`: "",
		`{"model":7}`:     "",
		`not json`:        "",
		``:                "",
	} {
		if got := requestModel([]byte(body)); got != want {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
}

// A full per-model window stops only the requests for that model: with b's Fable window at 100% and
// its week at 10%, a session on b stays there for Sonnet and moves for Fable, and a model the proxy
// does not know is judged as before, every per-model window gating. (Review of session-stays-put,
// round 1: every session of the account moved.)
func TestSessionJudgedByTheRequestsModel(t *testing.T) {
	r := sessionProxy(t)
	if err := savePrefs(prefs{Order: []string{"uuid-b", "uuid-c"}}); err != nil {
		t.Fatal(err)
	}
	post := func(id, model string) string {
		t.Helper()
		req, _ := http.NewRequest("POST", r.base+"/v1/messages", strings.NewReader(`{"model":"`+model+`","id":"`+id+`"}`))
		req.Header.Set("X-Claude-Code-Session-Id", id)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		got := r.seen()
		return strings.SplitN(got[len(got)-1], ":", 2)[0]
	}
	post("s1", "claude-sonnet-5-5")
	post("s2", "claude-sonnet-5-5")
	half := time.Now().Add(84 * time.Hour)
	u := weekly(10, &half)
	u.Scoped = &Gauge{Label: "Fable", Percent: 100, ResetsAt: &half}
	setUsage(t, map[string]Usage{"uuid-b": u})
	if got := post("s1", "claude-sonnet-5-5"); got != "B-ACCESS" {
		t.Errorf("Sonnet on b with b's Fable window full: went out as %s", got)
	}
	if got := post("s3", "claude-sonnet-5-5"); got != "B-ACCESS" {
		t.Errorf("a new Sonnet session must still be placed on b: %s", got)
	}
	if got := post("s1", "claude-fable-5-2"); got != "C-ACCESS" {
		t.Errorf("Fable on b with b's Fable window full: went out as %s", got)
	}
	if got := post("s2", "claude-mythos-5-2"); got != "C-ACCESS" {
		t.Errorf("a model the proxy does not know is judged as no model named: %s", got)
	}
}

// The login placed as the last resort is named, not the slot's: a login held by hand past its
// reserve takes no new session while b and c can run. (Review of session-stays-put, round 2.)
func TestHeldLoginTakesNoShareOfTheSpread(t *testing.T) {
	r := sessionProxy(t)
	if err := savePrefs(prefs{Reserve: map[string]float64{"uuid-a": 25}}); err != nil {
		t.Fatal(err)
	}
	recordLogin("uuid-a", true)
	half := time.Now().Add(84 * time.Hour)
	setUsage(t, map[string]Usage{"uuid-a": weekly(80, &half), "uuid-b": weekly(76, &half), "uuid-c": weekly(76, &half)})
	for _, id := range []string{"s1", "s2", "s3"} {
		postSession(t, r.base, id)
	}
	if got := strings.Join(r.seen(), " "); got != "B-ACCESS:s1 C-ACCESS:s2 B-ACCESS:s3" {
		t.Errorf("upstream saw %s, want b and c only", got)
	}
}

// The reserve of the login and its real limit are judged for the same model: a login past its
// reserve stays refused for Sonnet when its Fable window fills up. (Review of session-stays-put,
// round 2: 429, then 200.)
func TestLoginReserveJudgedForTheRequestsModel(t *testing.T) {
	r := sessionProxy(t)
	if err := savePrefs(prefs{Order: []string{"uuid-a"}, Reserve: map[string]float64{"uuid-a": 25}}); err != nil {
		t.Fatal(err)
	}
	half := time.Now().Add(84 * time.Hour)
	u := weekly(80, &half)
	post := func() int {
		t.Helper()
		req, _ := http.NewRequest("POST", r.base+"/v1/messages", strings.NewReader(`{"model":"claude-sonnet-5-5"}`))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	setUsage(t, map[string]Usage{"uuid-a": u})
	before := post()
	u.Scoped = &Gauge{Label: "Fable", Percent: 100, ResetsAt: &half}
	setUsage(t, map[string]Usage{"uuid-a": u})
	if after := post(); before != 429 || after != 429 || len(r.seen()) != 0 {
		t.Errorf("Sonnet past a's reserve: %d, then with its Fable window full %d; upstream %v", before, after, r.seen())
	}
}
