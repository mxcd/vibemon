package core

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"
)

// idleWeek is what wham/usage says of an account no weekly window runs on; runningWeek of one whose
// window resets in resetsIn.
func idleWeek(now time.Time) Usage {
	reset := now.Add(weekLength)
	return Usage{Weekly: Gauge{Label: "Weekly", WindowSeconds: weekSeconds, ResetsAt: &reset}, FetchedAt: now}
}

func runningWeek(now time.Time, resetsIn time.Duration, percent float64) Usage {
	reset := now.Add(resetsIn)
	return Usage{Weekly: Gauge{Label: "Weekly", Percent: percent, WindowSeconds: weekSeconds, ResetsAt: &reset}, FetchedAt: now}
}

func TestWeeklyIdle(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		u    Usage
		want bool
	}{
		"a whole window from the poll":    {idleWeek(now), true},
		"a window three minutes old":      {runningWeek(now, weekLength-3*time.Minute, 0), false},
		"a running window":                {runningWeek(now, 3*24*time.Hour, 40), false},
		"no weekly window (a 5 h one)":    {Usage{Weekly: Gauge{WindowSeconds: 18000, ResetsAt: ptr(now.Add(5 * time.Hour))}, FetchedAt: now}, false},
		"Claude: no window length at all": {Usage{Weekly: Gauge{ResetsAt: ptr(now.Add(weekLength))}, FetchedAt: now}, false},
	} {
		if got := weeklyIdle(&tc.u); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

func TestPlanStart(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	h := func(n float64) time.Time { return now.Add(time.Duration(n * float64(time.Hour))) }
	for name, tc := range map[string]struct {
		others []time.Time
		seats  int
		want   time.Time
	}{
		"the only window starts at once":        {nil, 3, now},
		"one seat is never held":                {[]time.Time{h(1)}, 1, now},
		"the second of three waits a third":     {[]time.Time{h(168)}, 3, h(56)}, // the first started now: it resets in a week
		"the third of three waits two thirds":   {[]time.Time{h(168), h(56)}, 3, h(112)},
		"apart already: at once":                {[]time.Time{h(56), h(112)}, 3, now},
		"a reset that just passed counts too":   {[]time.Time{h(-1), h(60)}, 3, h(112)}, // 116 h is out of reach
		"bunched on one morning":                {[]time.Time{h(168 + 1.25), h(168 + 3)}, 3, h(59)},
		"nothing better within reach: at once":  {[]time.Time{h(42), h(98)}, 3, now},
		"a little later is a little better":     {[]time.Time{h(56), h(126)}, 3, h(7)},
		"never held longer than the last waits": {[]time.Time{h(168 + 2)}, 2, h(84)},
	} {
		if got := planStart(now, tc.others, tc.seats); !got.Equal(tc.want) {
			t.Errorf("%s: starts %s after now, want %s", name, got.Sub(now), tc.want.Sub(now))
		}
	}
}

// Three windows that ran out together are started a third of a week apart, in the order of their
// keys, and a start once planned is kept.
func TestPlanWindows(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	seats := []windowSeat{{key: "codex:c", idle: true}, {key: "codex:a", idle: true}, {key: "codex:b", idle: true}}
	plan := planWindows(seats, nil, now)
	for key, after := range map[string]time.Duration{"codex:a": 0, "codex:b": 56 * time.Hour, "codex:c": 112 * time.Hour} {
		if got := plan[key].Sub(now); got != after {
			t.Errorf("%s starts %s after now, want %s", key, got, after)
		}
	}

	// An hour on, a's window runs; b and c keep their starts, and an account whose window ran out
	// since is placed among them.
	later := now.Add(time.Hour)
	seats = []windowSeat{{key: "codex:a", reset: now.Add(weekLength)}, {key: "codex:b", idle: true}, {key: "codex:c", idle: true}}
	kept := planWindows(seats, plan, later)
	if len(kept) != 2 || !kept["codex:b"].Equal(plan["codex:b"]) || !kept["codex:c"].Equal(plan["codex:c"]) {
		t.Errorf("an hour on the plan moved: %v, was %v", kept, plan)
	}
	if _, planned := kept["codex:a"]; planned {
		t.Error("a running window keeps a start")
	}
}

// spreadServe is a server with ChatGPT logins whose upstream stub answers the model list and the
// test prompt; usage is what the poll last read of each login.
func spreadServe(t *testing.T, usage map[string]Usage) (*server, *upstreamStub) {
	t.Helper()
	v, tokens, answers := Vault{}, map[string]string{}, map[string]http.HandlerFunc{}
	polled := map[string]Usage{}
	for email, u := range usage {
		key := codexKey(email)
		v[key] = &Account{UUID: key, Email: email, Kind: kindCodex}
		tokens[email] = "TOKEN-" + email
		polled[key] = u
		answers["TOKEN-"+email] = func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				io.WriteString(w, `{"models":[{"slug":"gpt-first"},{"slug":"gpt-second"}]}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: response.completed\ndata: {}\n\n")
		}
	}
	s, stub := proxyServe(t, v, prefs{}, answers)
	codexLogins(t, tokens)
	cacheUsage(polled)
	return s, stub
}

// A window that ran out gets its test prompt at once when its reset lies apart from the others': the
// first model upstream lists, sent as the account, once per promptRetry.
func TestSpreadStartsAWindowThatIsDue(t *testing.T) {
	now := time.Now()
	s, stub := spreadServe(t, map[string]Usage{
		"idle@x.io":    idleWeek(now),
		"running@x.io": runningWeek(now, 80*time.Hour, 30),
	})
	s.spreadWindows(context.Background())
	seen := stub.requests()
	if len(seen) != 2 {
		t.Fatalf("%d requests reached upstream, want the model list and the prompt", len(seen))
	}
	list, prompt := seen[0], seen[1]
	if list.Method != "GET" || list.URL.Path != "/backend-api/codex/models" || list.URL.Query().Get("client_version") == "" {
		t.Errorf("the model list: %s %s", list.Method, list.URL)
	}
	if prompt.Method != "POST" || prompt.URL.Path != "/backend-api/codex/responses" {
		t.Errorf("the prompt: %s %s", prompt.Method, prompt.URL)
	}
	for _, r := range seen {
		if credOf(r) != "TOKEN-idle@x.io" || r.Header.Get("Chatgpt-Account-Id") != "acct-1" {
			t.Errorf("%s went out as %q / %q", r.URL.Path, credOf(r), r.Header.Get("Chatgpt-Account-Id"))
		}
	}
	if start, planned := readFleet().WindowStart["codex:idle@x.io"]; !planned || start.After(time.Now()) {
		t.Errorf("the start in fleet.json: %v %v", start, planned)
	}
	if n := s.metrics.get("vibemon_window_prompts_total", "harness", kindCodex, "account", "idle@x.io", "outcome", "ok"); n != 1 {
		t.Errorf("%v prompts counted, want 1", n)
	}

	// The poll has not seen the window yet: neither the next look nor another process sends more.
	s.spreadWindows(context.Background())
	other := newServer(s.cfg)
	other.upstream, other.next = s.upstream, s.next
	other.spreadWindows(context.Background())
	if at := readFleet().Prompted["codex:idle@x.io"]; at.IsZero() {
		t.Error("the prompt's time is not in the ledger")
	}
	if n := len(stub.requests()); n != 2 {
		t.Errorf("%d requests after a second look, want 2", n)
	}
}

// A window that ran out beside another account's reset is held: no prompt goes out, the ranking
// puts the account last, and it answers a run only when no other account can.
func TestSpreadHoldsAWindowAndServesItLast(t *testing.T) {
	now := time.Now()
	s, stub := spreadServe(t, map[string]Usage{
		"held@x.io":  idleWeek(now),
		"other@x.io": runningWeek(now, weekLength-2*time.Hour, 10), // started two hours ago
	})
	s.cfg.RunsPerAccount = 1
	s.spreadWindows(context.Background())
	if n := len(stub.requests()); n != 0 {
		t.Fatalf("%d requests reached upstream for a held window", n)
	}
	start := readFleet().WindowStart["codex:held@x.io"]
	if got := start.Sub(now).Round(time.Hour); got != 82*time.Hour {
		t.Fatalf("held for %s, want 82h: half a week after the other window's start", got)
	}

	// Three runs, one live run per account: every one goes to the account that is not held.
	for n := 1; n <= 3; n++ {
		if got := mustPick(t, s, addRun(s, n, kindCodex), kindCodex, nil); got != "other@x.io" {
			t.Errorf("run %d on %s, want the account that is not held", n, got)
		}
	}
	// The other account refused: the held one answers, and that run stays on it.
	w := addRun(s, 4, kindCodex)
	if got := mustPick(t, s, w, kindCodex, map[string]bool{"codex:other@x.io": true}); got != "held@x.io" {
		t.Errorf("with the other account refused the run went to %s", got)
	}
	if got := mustPick(t, s, w, kindCodex, nil); got != "held@x.io" {
		t.Errorf("the run left the held account for %s", got)
	}
}

// A list that names an account is its user's word: the account keeps its place while it is held.
func TestSpreadDoesNotMoveANamedAccount(t *testing.T) {
	now := time.Now()
	s, _ := spreadServe(t, map[string]Usage{
		"held@x.io":  idleWeek(now),
		"other@x.io": runningWeek(now, weekLength-2*time.Hour, 10),
	})
	if err := savePrefs(prefs{CodexOrder: []string{"codex:held@x.io", autoSlot}}); err != nil {
		t.Fatal(err)
	}
	s.spreadWindows(context.Background())
	if got := mustPick(t, s, addRun(s, 1, kindCodex), kindCodex, nil); got != "held@x.io" {
		t.Errorf("the named account lost its place to %s", got)
	}
}

// A token about to expire is the poll's to refresh: the spread sends nothing with it and refreshes
// nothing.
func TestSpreadNeverRefreshes(t *testing.T) {
	now := time.Now()
	s, stub := spreadServe(t, map[string]Usage{"idle@x.io": idleWeek(now)})
	calls := tokenServer(t, 200, `{"access_token":"new"}`)
	writeCodexAuth(t, codexHome("idle@x.io"), fakeJWT("stale", now.Add(time.Minute)))
	s.spreadWindows(context.Background())
	if len(stub.requests()) != 0 || *calls != 0 {
		t.Errorf("%d requests upstream, %d refreshes", len(stub.requests()), *calls)
	}
	if n := s.metrics.get("vibemon_window_prompts_total", "harness", kindCodex, "account", "idle@x.io", "outcome", "failed"); n != 1 {
		t.Errorf("%v failed prompts counted, want 1", n)
	}
}

// With spreadWindows off the starts an earlier run planned go: they would hold their accounts for
// good.
func TestSpreadOffDropsThePlan(t *testing.T) {
	s, stub := spreadServe(t, map[string]Usage{"idle@x.io": idleWeek(time.Now())})
	if _, err := updateFleet(func(st *fleetState) {
		st.WindowStart = map[string]time.Time{"codex:idle@x.io": time.Now().Add(time.Hour)}
	}); err != nil {
		t.Fatal(err)
	}
	s.cfg.SpreadWindows = false
	s.spreadLoop(context.Background())
	if left := readFleet().WindowStart; len(left) != 0 || len(stub.requests()) != 0 {
		t.Errorf("starts left: %v, requests: %d", left, len(stub.requests()))
	}
}
