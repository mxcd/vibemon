package main

import (
	"encoding/json"
	"strings"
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
