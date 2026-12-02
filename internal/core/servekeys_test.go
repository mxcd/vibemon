package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// keyAdmission admits the keys of users: "vmk_ada" (an admin, every account), "vmk_bob" (b@x.io
// only), "vmk_read" (no inference) and "vmk_dead" (refused); usableReads counts the lookups.
func keyAdmission(usableReads *atomic.Int32, bobAccounts map[string]bool) *KeyAdmission {
	return &KeyAdmission{
		LooksLikeKey: func(text string) bool { return strings.HasPrefix(text, "vmk_") },
		Resolve: func(_ context.Context, text string) (string, string, error) {
			switch text {
			case "vmk_ada":
				return "user-ada", "key-ada", nil
			case "vmk_bob":
				return "user-bob", "key-bob", nil
			case "vmk_read":
				return "", "", ErrKeyNotForInference
			}
			return "", "", ErrKeyRefused
		},
		Usable: func(_ context.Context, userID string) (map[string]bool, error) {
			usableReads.Add(1)
			if userID == "user-ada" {
				return nil, nil
			}
			return bobAccounts, nil
		},
	}
}

func sendWithKey(s *server, key, session string) *httptest.ResponseRecorder {
	return call(s, "POST", "/v1/messages", "", func(r *http.Request) {
		r.Header.Set("X-Api-Key", key)
		if session != "" {
			r.Header.Set("X-Claude-Code-Session-Id", session)
		}
	})
}

// A user's key sends on the user's accounts only, its sessions keep their accounts, and the key never
// goes upstream; an admin's key uses the whole order.
func TestServeKeysSendOnTheUsersAccounts(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, map[string]bool{"u-b@x.io": true})
	for _, session := range []string{"s1", "s2", "s1", ""} {
		if w := sendWithKey(s, "vmk_bob", session); w.Code != 200 {
			t.Fatalf("bob's key, session %q: %d %s", session, w.Code, w.Body)
		}
	}
	if w := sendWithKey(s, "vmk_ada", "s1"); w.Code != 200 {
		t.Fatalf("ada's key: %d %s", w.Code, w.Body)
	}
	var got []string
	for _, r := range stub.requests() {
		got = append(got, credOf(r))
		if strings.HasPrefix(r.Header.Get("X-Api-Key"), "vmk_") || strings.Contains(r.Header.Get("Authorization"), "vmk_") {
			t.Fatal("a user's key went upstream")
		}
	}
	if strings.Join(got, " ") != "tok-b@x.io tok-b@x.io tok-b@x.io tok-b@x.io tok-a@x.io" {
		t.Fatalf("credentials upstream: %v", got)
	}
	runs := (&Serve{server: s}).Runs()
	sessions := 0
	for _, r := range runs {
		if r.UserID == "user-bob" {
			sessions++
			if r.APIKeyID != "key-bob" || r.Account != "u-b@x.io" || r.InFlight != 0 {
				t.Errorf("bob's run: %+v", r)
			}
		}
	}
	if sessions != 3 {
		t.Fatalf("bob's key ran %d sessions, want s1, s2 and default: %+v", sessions, runs)
	}
	if reads.Load() > 2 {
		t.Errorf("the usable accounts were read %d times within their cache", reads.Load())
	}
}

// A limit moves a key's run only within the user's accounts; with none left (b is benched by the
// limit) the request is refused with the time one comes back, never sent on an account the user may
// not use.
func TestServeKeysStayOnTheUsersAccountsWhenLimited(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io", "b@x.io", "c@x.io"), ordered(nil, "a@x.io", "b@x.io", "c@x.io"),
		map[string]http.HandlerFunc{"tok-b@x.io": limit429})
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, map[string]bool{"u-b@x.io": true, "u-c@x.io": true})
	if w := sendWithKey(s, "vmk_bob", "s1"); w.Code != 200 {
		t.Fatalf("after the limit: %d %s", w.Code, w.Body)
	}
	var got []string
	for _, r := range stub.requests() {
		got = append(got, credOf(r))
	}
	if strings.Join(got, " ") != "tok-b@x.io tok-c@x.io" {
		t.Fatalf("credentials upstream: %v", got)
	}
	s.keys = keyAdmission(&reads, map[string]bool{"u-b@x.io": true})
	s.usable = map[string]usableAccounts{}
	if w := sendWithKey(s, "vmk_bob", "s2"); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "comes back") {
		t.Fatalf("with every usable account limited: %d %s", w.Code, w.Body)
	}
	if n := len(stub.requests()); n != 2 {
		t.Fatalf("%d requests upstream, want the first two only", n)
	}
}

// Refusals: a refused key is 401, a key without inference 403, both in the harness's error shape; a
// failing lookup of the usable accounts sends nothing.
func TestServeKeyRefusals(t *testing.T) {
	s, stub := proxyServe(t, claudeLogins("a@x.io"), ordered(nil, "a@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, nil)
	for key, want := range map[string]int{"vmk_dead": 401, "vmk_read": 403} {
		w := sendWithKey(s, key, "")
		if w.Code != want || !strings.Contains(w.Body.String(), `"type":"error"`) {
			t.Errorf("%s: %d %s", key, w.Code, w.Body)
		}
	}
	s.keys.Usable = func(context.Context, string) (map[string]bool, error) { return nil, errors.New("database down") }
	if w := sendWithKey(s, "vmk_bob", "s9"); w.Code < 500 {
		t.Errorf("an unreadable share list: %d %s", w.Code, w.Body)
	}
	if n := len(stub.requests()); n != 0 {
		t.Fatalf("%d requests went upstream", n)
	}
	// A run token still passes beside the keys.
	if w := send(s, kindClaude, 1); w.Code != 200 {
		t.Fatalf("a run token with keys admitted: %d %s", w.Code, w.Body)
	}
}

// Review round 1, finding 19: one key runs at most keyRunsMaximum sessions at once.
func TestServeKeysBoundTheirRuns(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io"), ordered(nil, "a@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, nil)
	for i := range keyRunsMaximum {
		if w := sendWithKey(s, "vmk_ada", fmt.Sprintf("session-%d", i)); w.Code != 200 {
			t.Fatalf("session %d: %d", i, w.Code)
		}
	}
	if w := sendWithKey(s, "vmk_ada", "one-too-many"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("one session above the bound: %d %s", w.Code, w.Body)
	}
	if w := sendWithKey(s, "vmk_ada", "session-3"); w.Code != 200 {
		t.Fatalf("a running session goes on: %d", w.Code)
	}
}

// Finding 20: ForgetUsable makes the next request ask which accounts the user may use.
func TestForgetUsableAsksAgain(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, map[string]bool{"u-b@x.io": true})
	sendWithKey(s, "vmk_bob", "s1")
	sendWithKey(s, "vmk_bob", "s1")
	if reads.Load() != 1 {
		t.Fatalf("read %d times within the cache", reads.Load())
	}
	(&Serve{server: s}).ForgetUsable()
	sendWithKey(s, "vmk_bob", "s1")
	if reads.Load() != 2 {
		t.Fatalf("after ForgetUsable: read %d times", reads.Load())
	}
}

// Review round 2, I: a lookup that began before ForgetUsable is not cached, so the request after the
// change asks again; and a run that went idle counts against the key's bound when it comes back.
func TestUsableLookupsOfAnOlderGenerationAreNotCached(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, map[string]bool{"u-b@x.io": true})
	usable := s.keys.Usable
	s.keys.Usable = func(ctx context.Context, userID string) (map[string]bool, error) {
		accounts, err := usable(ctx, userID)
		(&Serve{server: s}).ForgetUsable() // a share changes while this lookup runs
		return accounts, err
	}
	sendWithKey(s, "vmk_bob", "s1")
	sendWithKey(s, "vmk_bob", "s1")
	if reads.Load() != 2 {
		t.Fatalf("a lookup older than the change was cached: %d reads", reads.Load())
	}
}

func TestServeKeysBoundCountsARunComingBack(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io"), ordered(nil, "a@x.io"), nil)
	var reads atomic.Int32
	s.keys = keyAdmission(&reads, nil)
	sendWithKey(s, "vmk_ada", "old")
	s.mu.Lock()
	for _, r := range s.runs {
		r.LastAt = time.Now().Add(-2 * runIdle) // gone idle
	}
	s.mu.Unlock()
	for i := range keyRunsMaximum {
		if w := sendWithKey(s, "vmk_ada", fmt.Sprintf("new-%d", i)); w.Code != 200 {
			t.Fatalf("session %d: %d", i, w.Code)
		}
	}
	if w := sendWithKey(s, "vmk_ada", "old"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("an idle run coming back above the bound: %d", w.Code)
	}
}
