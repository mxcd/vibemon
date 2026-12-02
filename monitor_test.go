package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// autoRotate on the sandbox's files: armed, it leaves the login only when the login cannot go on
// (not in ranked), never inside the cooldown, records its own switches as not made by hand, and a
// login made by hand holds until that account drops out.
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
	ok := map[string]bool{"uuid-a": true, "uuid-b": true}
	usable := func(k string) bool { return ok[k] }
	login := func() *loginRecord { return readFleet().Login }
	m := &monitor{vault: v}

	if m.autoRotate("uuid-a", nil, order("uuid-b"), usable) || active() != "uuid-a" {
		t.Fatal("disarmed, it must not switch")
	}
	m.autoSwitch = true
	if m.autoRotate("uuid-a", nil, order("uuid-b", "uuid-a"), usable) || active() != "uuid-a" {
		t.Fatal("a can go on: it stays, whoever ranks first")
	}
	if !m.autoRotate("uuid-a", nil, order("uuid-b"), usable) || active() != "uuid-b" {
		t.Fatalf("a cannot go on, b must take over, active is %s", active())
	}
	if !strings.Contains(m.state.Notice, "Auto-switched to b@x.io") {
		t.Errorf("notice: %q", m.state.Notice)
	}
	if l := login(); l == nil || l.Account != "uuid-b" || l.ByHand {
		t.Errorf("auto-switch must record b as not made by hand: %+v", l)
	}
	if m.autoRotate("uuid-b", login(), order("uuid-a"), usable) || active() != "uuid-b" {
		t.Fatal("inside the cooldown nothing switches")
	}

	// By hand back to a: a holds while it is usable by hand, past its budget and whether the order
	// lists it or not, and is left once it is not usable, which ends the hold.
	m.lastAutoSwitch = time.Time{}
	if err := switchTo(v, "uuid-a"); err != nil {
		t.Fatal(err)
	}
	recordLogin("uuid-a", true)
	if m.autoRotate("uuid-a", login(), order("uuid-b"), usable) || active() != "uuid-a" {
		t.Fatal("a usable account held by hand must hold although the pool has no place for it")
	}
	ok["uuid-a"] = false
	if !m.autoRotate("uuid-a", login(), order("uuid-b"), usable) || active() != "uuid-b" {
		t.Fatalf("a is no longer usable, b must take over, active is %s", active())
	}
	if l := login(); l.Account != "uuid-b" || l.ByHand {
		t.Errorf("the hold must end with the move: %+v", l)
	}

	// Nothing usable: say so, switch nothing. An account vibemon has not captured is never left.
	m.lastAutoSwitch = time.Time{}
	if m.autoRotate("uuid-b", login(), nil, usable) || !strings.Contains(m.state.Notice, "No Claude account is usable") {
		t.Errorf("no account: notice %q", m.state.Notice)
	}
	if m.autoRotate("", login(), order("uuid-a"), usable) || active() != "uuid-b" {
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
	m := &monitor{vault: v, autoSwitch: true}
	ranked := []candidate{
		{Account: v["uuid-b"], standing: standing{Pace: 40, Headroom: 99}},
		{Account: v["uuid-a"], standing: standing{Pace: 0.05, Headroom: 3}},
	}
	for _, ago := range []time.Duration{0, time.Hour, 48 * time.Hour} {
		m.lastAutoSwitch = time.Now().Add(-ago)
		if m.autoRotate("uuid-a", nil, ranked, usable) {
			t.Fatalf("a can go on, %s after the last switch: it must stay whatever the paces", ago)
		}
	}
	if c, _ := activeCreds(); c.uuid != "uuid-a" {
		t.Fatalf("the login moved to %s", c.uuid)
	}
	m.lastAutoSwitch = time.Now().Add(-6 * time.Minute)
	if !m.autoRotate("uuid-a", nil, ranked[:1], usable) {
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
