package core

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// autoRotate on the sandbox's files: armed, it leaves the login only when the login cannot go on
// (goesOn), never inside the cooldown, records its own switches as not made by hand, and a login
// made by hand holds until that account drops out, when the hold ends whether a switch follows or not.
func TestAutoRotateFollowsTheOrderAndHoldsAManualSwitch(t *testing.T) {
	_, _, _, v := switchFixture(t)
	later := time.Now().Add(24 * time.Hour).UnixMilli()
	v["uuid-a"].OAuth.ExpiresAt, v["uuid-b"].OAuth.ExpiresAt = later, later
	v["uuid-a"].OAuthAccount = json.RawMessage(`{"accountUuid":"uuid-a","emailAddress":"a@x.io"}`)
	order := func(keys ...string) []candidate {
		var out []candidate
		for _, k := range keys {
			out = append(out, candidate{Account: v[k]})
		}
		return out
	}
	active := func() string {
		c, _ := activeCreds()
		return c.uuid
	}
	goes := map[string]bool{"uuid-a": true, "uuid-b": true} // under the budget
	ok := map[string]bool{"uuid-a": true, "uuid-b": true}   // up to the real limit
	goesOn := func(k string) bool { return goes[k] }
	usable := func(k string) bool { return ok[k] }
	login := func() *loginRecord { return readFleet().Login }
	m := &monitor{vault: v}

	goes["uuid-a"] = false
	if m.autoRotate("uuid-a", nil, order("uuid-b"), goesOn, usable) || active() != "uuid-a" {
		t.Fatal("disarmed, it must not switch")
	}
	m.autoSwitch = true
	goes["uuid-a"] = true
	if m.autoRotate("uuid-a", nil, order("uuid-b", "uuid-a"), goesOn, usable) || active() != "uuid-a" {
		t.Fatal("a can go on: it stays, whoever ranks first")
	}
	goes["uuid-a"] = false
	if !m.autoRotate("uuid-a", nil, order("uuid-b"), goesOn, usable) || active() != "uuid-b" {
		t.Fatalf("a cannot go on, b must take over, active is %s", active())
	}
	if !strings.Contains(m.state.Notice, "Auto-switched to b@x.io") {
		t.Errorf("notice: %q", m.state.Notice)
	}
	if l := login(); l == nil || l.Account != "uuid-b" || l.ByHand {
		t.Errorf("auto-switch must record b as not made by hand: %+v", l)
	}
	goes["uuid-b"], goes["uuid-a"] = false, true
	v["uuid-a"].OAuth.ExpiresAt = later // the switch re-captured a's live token from the fixture
	if m.autoRotate("uuid-b", login(), order("uuid-a"), goesOn, usable) || active() != "uuid-b" {
		t.Fatal("b cannot go on either, but inside the cooldown nothing switches")
	}

	// By hand back to a: a holds while it is usable by hand, past its budget and whether the order
	// lists it or not, and is left once it is not usable, which ends the hold.
	m.lastAutoSwitch = time.Time{}
	if err := switchTo(v, "uuid-a"); err != nil {
		t.Fatal(err)
	}
	recordLogin("uuid-a", true)
	goes["uuid-a"], goes["uuid-b"] = false, true
	if m.autoRotate("uuid-a", login(), order("uuid-b"), goesOn, usable) || active() != "uuid-a" {
		t.Fatal("a usable account held by hand must hold although it is over its budget")
	}
	ok["uuid-a"] = false
	if !m.autoRotate("uuid-a", login(), order("uuid-b"), goesOn, usable) || active() != "uuid-b" {
		t.Fatalf("a is no longer usable, b must take over, active is %s", active())
	}
	if l := login(); l.Account != "uuid-b" || l.ByHand {
		t.Errorf("the hold must end with the move: %+v", l)
	}

	// Held, no longer usable, and nothing to take over: the hold ends all the same, and the panel says
	// why nothing switched. An account vibemon has not captured is never left.
	m.lastAutoSwitch = time.Time{}
	recordLogin("uuid-b", true)
	goes["uuid-b"], ok["uuid-b"] = false, false
	if m.autoRotate("uuid-b", login(), nil, goesOn, usable) || !strings.Contains(m.state.Notice, "No Claude account is usable") {
		t.Errorf("no account: notice %q", m.state.Notice)
	}
	if l := login(); l.Account != "uuid-b" || l.ByHand {
		t.Errorf("a held login that cannot go on must lose its hold: %+v", l)
	}
	if m.autoRotate("", login(), order("uuid-a"), goesOn, usable) || active() != "uuid-b" {
		t.Error("an uncaptured login must never be switched away from")
	}
}

// The hold by hand lives in fleet.json, where every process reads it: vibemon switch records it,
// a switch vibemon did not make counts as by hand once a poll sees it, the first login ever seen
// holds nothing, and arming auto-switch releases it.
func TestLoginHoldIsRecorded(t *testing.T) {
	_, _, _, v := switchFixture(t)
	v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(24 * time.Hour).UnixMilli()
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if l := noteLogin("uuid-a", nil); l.ByHand || readFleet().Login.Account != "uuid-a" {
		t.Errorf("first sight: %+v", l)
	}
	captureStdout(t, func() {
		if err := cmdSwitch("b@x.io"); err != nil {
			t.Error(err)
		}
	})
	if st := readFleet(); !st.heldByHand("uuid-b") {
		t.Errorf("vibemon switch must record a hold: %+v", st.Login)
	}
	releaseHold()
	if st := readFleet(); st.heldByHand("uuid-b") || st.Login.Account != "uuid-b" {
		t.Errorf("arming auto-switch releases the hold: %+v", st.Login)
	}
	unlock := lockVault()
	v, _ = loadVault()
	if err := switchTo(v, "uuid-a"); err != nil { // as claude auth login would, unrecorded
		t.Fatal(err)
	}
	unlock()
	if l, st := noteLogin("uuid-a", readFleet().Login), readFleet(); !l.ByHand || !st.heldByHand("uuid-a") {
		t.Errorf("a login vibemon did not make counts as by hand: %+v", l)
	}
}

// No balance switch of the login: sessions off the proxy follow it, and a switch costs them their
// reasoning. However far behind its schedule another account is, a login that can go on stays; one
// that cannot is left, however long ago the last switch was beyond the cooldown.
func TestAutoRotateNeverBalancesTheLogin(t *testing.T) {
	_, _, _, v := switchFixture(t)
	later := time.Now().Add(24 * time.Hour).UnixMilli()
	v["uuid-a"].OAuth.ExpiresAt, v["uuid-b"].OAuth.ExpiresAt = later, later
	v["uuid-a"].OAuthAccount = json.RawMessage(`{"accountUuid":"uuid-a","emailAddress":"a@x.io"}`)
	usable := func(string) bool { return true }
	goes := true
	goesOn := func(k string) bool { return k == "uuid-a" && goes }
	m := &monitor{vault: v, autoSwitch: true}
	ranked := []candidate{
		{Account: v["uuid-b"], standing: standing{Pace: 40, Headroom: 99}},
		{Account: v["uuid-a"], standing: standing{Pace: 0.05, Headroom: 3}},
	}
	for _, ago := range []time.Duration{0, time.Hour, 48 * time.Hour} {
		m.lastAutoSwitch = time.Now().Add(-ago)
		if m.autoRotate("uuid-a", nil, ranked, goesOn, usable) {
			t.Fatalf("a can go on, %s after the last switch: it must stay whatever the paces", ago)
		}
	}
	if c, _ := activeCreds(); c.uuid != "uuid-a" {
		t.Fatalf("the login moved to %s", c.uuid)
	}
	m.lastAutoSwitch = time.Now().Add(-6 * time.Minute)
	goes = false
	if !m.autoRotate("uuid-a", nil, ranked[:1], goesOn, usable) {
		t.Fatal("a cannot go on: b, first in the order, must take over")
	}
}

// An account serving sessions on the auth proxy is polled every tick like the active one, parked
// accounts that serve none on the slow interval; with the port held by a separate vibemon proxy, the
// book that proxy keeps on disk says which accounts serve.
func TestPollOnceFollowsServingAccounts(t *testing.T) {
	_, _, _, v := switchFixture(t)
	v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(24 * time.Hour).UnixMilli()
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	setKeychainToken(t, "OLD-ACCESS") // the fixture's token expired by the calendar; this one has not
	var mu sync.Mutex
	var polled []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		polled = append(polled, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		mu.Unlock()
		io.WriteString(w, `{"seven_day":{"utilization":10,"resets_at":"2099-01-01T00:00:00Z"}}`)
	}))
	t.Cleanup(srv.Close)
	old := usageURL
	usageURL = srv.URL
	t.Cleanup(func() { usageURL = old })
	tick := func(m *monitor) string {
		t.Helper()
		mu.Lock()
		polled = nil
		mu.Unlock()
		m.lastParkedPoll = time.Now()
		m.pollOnce(false)
		mu.Lock()
		defer mu.Unlock()
		slices.Sort(polled)
		return strings.Join(polled, " ")
	}
	run := []candidate{{Account: v["uuid-b"], Pooled: true, standing: standing{Pace: 1}}}

	m := &monitor{sessions: loadSessionBook(sessionsPath(), time.Now())}
	if got := tick(m); got != "OLD-ACCESS" {
		t.Errorf("nothing served: polled %q, want the active account only", got)
	}
	m.sessions.place("s1", run, nil, time.Now())
	if got := tick(m); got != "B-ACCESS OLD-ACCESS" {
		t.Errorf("b served a session: polled %q", got)
	}
	if m.state.Accounts[1].Sessions != 1 {
		t.Errorf("b's session count: %+v", m.state.Accounts[1])
	}

	other := &monitor{sessions: loadSessionBook(filepath.Join(t.TempDir(), "none.json"), time.Now())}
	other.proxyElsewhere.Store(true)
	if got := tick(other); got != "B-ACCESS OLD-ACCESS" {
		t.Errorf("a separate proxy's book on disk: polled %q", got)
	}
}

// The login's token in the keychain expired while Claude Code sat idle (it refreshes it with its next
// request). That is no dead login: nothing is asked with it, and no flag is raised; a session on the
// login account stays there, and auto-switch does not leave the login. (Review of session-stays-put,
// round 1, MAJOR.)
func TestExpiredLoginTokenIsNoDeadLogin(t *testing.T) {
	r := sessionProxy(t)
	if err := savePrefs(prefs{Order: []string{"uuid-a", "uuid-b"}}); err != nil {
		t.Fatal(err)
	}
	postSession(t, r.base, "s1") // on a, the login; the fixture's keychain token expired in July
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		asked = append(asked, strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "))
		if strings.HasSuffix(req.Header.Get("Authorization"), "OLD-ACCESS") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		io.WriteString(w, `{"seven_day":{"utilization":10,"resets_at":"2099-01-01T00:00:00Z"}}`)
	}))
	t.Cleanup(srv.Close)
	old := usageURL
	usageURL = srv.URL
	t.Cleanup(func() { usageURL = old })

	m := &monitor{autoSwitch: true, sessions: r.book}
	if m.pollOnce(false) || keychainToken(t) != "OLD-ACCESS" {
		t.Errorf("auto-switch left the login over an expired token: keychain %s, notice %q", keychainToken(t), m.state.Notice)
	}
	if stored, _ := loadVault(); stored["uuid-a"].NeedsReauth {
		t.Error("an expired keychain token raised the needs-login flag")
	}
	if slices.Contains(asked, "OLD-ACCESS") {
		t.Error("the usage endpoint was asked with an expired token")
	}
	setKeychainToken(t, "A-REFRESHED") // Claude Code refreshes it with the session's next request
	postSession(t, r.base, "s1")
	postSession(t, r.base, "s1")
	if got := strings.Join(r.seen(), " "); got != "OLD-ACCESS:s1 A-REFRESHED:s1 A-REFRESHED:s1" {
		t.Errorf("the session left the login account: %s", got)
	}
}

// A 401 on the active account's usage poll is a dead login only for a token that is still the
// keychain's and has not expired; one Claude Code refreshed while the poll was out says nothing.
func TestActiveUsage401FlagsOnlyAStillCurrentToken(t *testing.T) {
	_, _, _, v := switchFixture(t)
	for _, tc := range []struct {
		name    string
		refresh bool // Claude Code refreshes its token while the poll is out
		dead    bool
	}{{"the token is still current", false, true}, {"refreshed under the poll", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			setKeychainToken(t, "A-LIVE")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if tc.refresh {
					setKeychainToken(t, "A-NEWER")
				}
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(srv.Close)
			old := usageURL
			usageURL = srv.URL
			t.Cleanup(func() { usageURL = old })
			a := v["uuid-a"]
			a.NeedsReauth = false
			if _, err := usageFor(v, a, true); err == nil || a.NeedsReauth != tc.dead {
				t.Errorf("NeedsReauth %v, want %v (err %v)", a.NeedsReauth, tc.dead, err)
			}
		})
	}
}

// A healthy login the order does not name is not left: not being ranked is not being unable to go
// on. (Review of session-stays-put, round 1.)
func TestAutoRotateKeepsAnUnlistedHealthyLogin(t *testing.T) {
	_, _, _, v := switchFixture(t)
	v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(24 * time.Hour).UnixMilli()
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	setKeychainToken(t, "OLD-ACCESS")
	if err := savePrefs(prefs{Order: []string{"uuid-b"}, AutoSwitch: true}); err != nil {
		t.Fatal(err)
	}
	recordLogin("uuid-a", false)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		io.WriteString(w, `{"seven_day":{"utilization":10,"resets_at":"2099-01-01T00:00:00Z"}}`)
	}))
	t.Cleanup(srv.Close)
	old := usageURL
	usageURL = srv.URL
	t.Cleanup(func() { usageURL = old })
	m := &monitor{autoSwitch: true, sessions: loadSessionBook(sessionsPath(), time.Now())}
	if m.pollOnce(true) || keychainToken(t) != "OLD-ACCESS" {
		t.Errorf("the unlisted login at 10%% was left: keychain %s, notice %q", keychainToken(t), m.state.Notice)
	}
}

// A poll skipped because the login's keychain token has expired asked nothing: no backoff, so the
// first tick after Claude Code's refresh polls the login. (Review of session-stays-put, round 2: up
// to 30 minutes of "expired" in the panel.)
func TestSkippedLoginPollIsNotBackedOff(t *testing.T) {
	_, _, _, v := switchFixture(t)
	v["uuid-b"].OAuth.ExpiresAt = time.Now().Add(24 * time.Hour).UnixMilli()
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	var polled atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.Header.Get("Authorization"), "A-FRESH") {
			polled.Add(1)
		}
		io.WriteString(w, `{"seven_day":{"utilization":10,"resets_at":"2099-01-01T00:00:00Z"}}`)
	}))
	t.Cleanup(srv.Close)
	old := usageURL
	usageURL = srv.URL
	t.Cleanup(func() { usageURL = old })
	m := &monitor{sessions: loadSessionBook(sessionsPath(), time.Now())}
	for range 7 { // a night of ticks on the expired token
		m.pollOnce(false)
	}
	if _, waiting := m.benched("uuid-a"); waiting {
		t.Error("a skipped poll backed the login off")
	}
	setKeychainToken(t, "A-FRESH")
	m.pollOnce(false)
	if polled.Load() != 1 || m.state.Accounts[0].Error != "" {
		t.Errorf("the first tick after the refresh must poll the login: %d polls, shown %q", polled.Load(), m.state.Accounts[0].Error)
	}
}

// In server mode no account is active, even the one Claude Code's own login names, and that login
// is never read.
func TestMonitorServerModeHasNoActiveAccount(t *testing.T) {
	sandbox(t)
	v := claudeLogins("a@x.io")
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if err := secrets.write(ccService, `{"claudeAiOauth":{"accessToken":"tok-a@x.io","refreshToken":"rt-a@x.io"}}`); err != nil {
		t.Fatal(err)
	}
	watchCC(t)
	m := newServerMonitor()
	m.pollOnce(true)
	if len(m.state.Accounts) != 1 || m.state.Accounts[0].Active {
		t.Fatalf("accounts %+v", m.state.Accounts)
	}
}

// stop: a poll in progress ends after the account it is at, and the loop starts no tick.
func TestMonitorStopEndsAPollAfterItsAccount(t *testing.T) {
	sandbox(t)
	if err := saveVault(claudeLogins("a@x.io", "b@x.io", "c@x.io")); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			close(entered)
			<-release
		}
		io.WriteString(w, `{"five_hour":{"utilization":1},"seven_day":{"utilization":2}}`)
	}))
	defer srv.Close()
	old := usageURL
	usageURL = srv.URL
	defer func() { usageURL = old }()

	m := newServerMonitor()
	done := make(chan struct{})
	go func() { m.pollOnce(true); close(done) }()
	<-entered
	m.stop()
	close(release)
	<-done
	if calls != 1 {
		t.Fatalf("the poll went on to %d accounts after stop", calls)
	}
	m.loop() // returns at once: no tick after stop
	if calls != 1 {
		t.Fatalf("a tick started after stop: %d calls", calls)
	}
}
