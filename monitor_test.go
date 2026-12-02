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

// autoRotate on the sandbox's files: it switches only when armed and the active account is not
// first, never inside the cooldown, and a switch made by hand holds until that account drops out.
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
	m := &monitor{vault: v}

	if m.autoRotate("uuid-a", order("uuid-b", "uuid-a"), usable) || active() != "uuid-a" {
		t.Fatal("disarmed, it must not switch")
	}
	m.autoSwitch = true
	if m.autoRotate("uuid-a", order("uuid-a", "uuid-b"), usable) || active() != "uuid-a" {
		t.Fatal("the active account is first: nothing to do")
	}
	if !m.autoRotate("uuid-a", order("uuid-b", "uuid-a"), usable) || active() != "uuid-b" {
		t.Fatalf("b is first and must take over, active is %s", active())
	}
	if !strings.Contains(m.state.Notice, "Auto-switched to b@x.io") {
		t.Errorf("notice: %q", m.state.Notice)
	}
	if m.autoRotate("uuid-b", order("uuid-a", "uuid-b"), usable) || active() != "uuid-b" {
		t.Fatal("inside the cooldown nothing switches")
	}

	// By hand back to a (the next poll sees a, which it did not make active): a holds while it is
	// usable, even though b ranks first and even when the order does not list a, and is left once
	// it is not usable.
	m.lastAutoSwitch = time.Time{}
	if err := switchTo(v, "uuid-a"); err != nil {
		t.Fatal(err)
	}
	if m.autoRotate("uuid-a", order("uuid-b", "uuid-a"), usable) || active() != "uuid-a" {
		t.Fatal("a switch made by hand must hold while its account is usable")
	}
	if m.autoRotate("uuid-a", order("uuid-b"), usable) || active() != "uuid-a" {
		t.Fatal("a usable account held by hand must hold although the order does not list it")
	}
	ok["uuid-a"] = false
	if !m.autoRotate("uuid-a", order("uuid-b"), usable) || active() != "uuid-b" {
		t.Fatalf("a is no longer usable, b must take over, active is %s", active())
	}

	// Nothing usable: say so, switch nothing. An account vibemon has not captured is never left.
	m.lastAutoSwitch = time.Time{}
	if m.autoRotate("uuid-b", nil, usable) || !strings.Contains(m.state.Notice, "No Claude account is usable") {
		t.Errorf("no account: notice %q", m.state.Notice)
	}
	m.lastActive = ""
	if m.autoRotate("", order("uuid-a"), usable) || active() != "uuid-b" {
		t.Error("an uncaptured login must never be switched away from")
	}
}

// A switch away from an account that could go on only balances the usage: such switches are
// balanceDwell apart, while an account that can not go on is left after autoSwitchCooldown.
func TestAutoRotateDwellsBetweenBalanceSwitches(t *testing.T) {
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
	usable := func(string) bool { return true }
	m := &monitor{vault: v, autoSwitch: true, lastActive: "uuid-a", lastAutoSwitch: time.Now().Add(-10 * time.Minute)}

	if m.autoRotate("uuid-a", order("uuid-b", "uuid-a"), usable) {
		t.Fatal("a can go on: ten minutes after the last switch is too soon to balance")
	}
	if !m.autoRotate("uuid-a", order("uuid-b"), usable) {
		t.Fatal("a can not go on: the cooldown is over, b must take over")
	}
	m.lastAutoSwitch = time.Now().Add(-16 * time.Minute)
	v["uuid-a"].OAuth.ExpiresAt = later // the switch re-captured a's live token from the fixture
	if !m.autoRotate("uuid-b", order("uuid-a", "uuid-b"), usable) {
		t.Fatal("b can go on, but the dwell is over: a, first in the order, must take over")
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
