package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// pickServe is a server on the standard configuration with v in its vault and p as its prefs, on
// the real clock.
func pickServe(t *testing.T, v Vault, p prefs) *server {
	t.Helper()
	s, _ := testServe(t)
	s.now = time.Now
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if err := savePrefs(p); err != nil {
		t.Fatal(err)
	}
	return s
}

// run n is a lease token's, live from now.
func workerID(n int) string { return fmt.Sprintf("0d4f6c1e8a534c0b9a57%012d", n) }

func addRun(s *server, n int, _ string) string {
	w := workerID(n)
	s.mu.Lock()
	s.runs[w] = &run{Lease: true, UserID: "user-lease", Expires: time.Now().Add(time.Hour).Unix(), FirstAt: time.Now(), LastAt: time.Now()}
	s.mu.Unlock()
	return w
}

func mustPick(t *testing.T, s *server, worker, kind string, refused map[string]bool) string {
	t.Helper()
	a, err := s.pick(worker, kind, "", refused)
	if err != nil {
		t.Fatalf("pick %s: %v", worker, err)
	}
	return a.Email
}

func claudeLogins(emails ...string) Vault {
	v := Vault{}
	far := time.Now().Add(6 * time.Hour).UnixMilli()
	for _, e := range emails {
		v["u-"+e] = &Account{UUID: "u-" + e, Email: e, OAuth: OAuth{AccessToken: "tok-" + e, RefreshToken: "rt-" + e, ExpiresAt: far}}
	}
	return v
}

func ordered(v Vault, emails ...string) prefs {
	var p prefs
	for _, e := range emails {
		p.Order = append(p.Order, "u-"+e)
	}
	return p
}

func TestPickIsStickyPerRun(t *testing.T) {
	s := pickServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"))
	w := addRun(s, 1, kindClaude)
	for range 3 {
		if got := mustPick(t, s, w, kindClaude, nil); got != "a@x.io" {
			t.Fatalf("got %s", got)
		}
	}
	// Placed on b by hand: it stays there, a ahead of it in the order or not.
	s.runs[w].Account = "u-b@x.io"
	if got := mustPick(t, s, w, kindClaude, nil); got != "b@x.io" {
		t.Fatalf("a run must keep its account, got %s", got)
	}
}

func TestPickFillsAnAccountThenTheNext(t *testing.T) {
	s := pickServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"))
	var got []string
	for n := 1; n <= 4; n++ {
		got = append(got, mustPick(t, s, addRun(s, n, kindClaude), kindClaude, nil))
	}
	if fmt.Sprint(got) != "[a@x.io a@x.io a@x.io b@x.io]" {
		t.Fatalf("bound 3: %v", got)
	}
}

func TestPickDoublesUpWhenAllAreFull(t *testing.T) {
	s := pickServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"))
	s.cfg.RunsPerAccount = 1
	var got []string
	for n := 1; n <= 4; n++ {
		got = append(got, mustPick(t, s, addRun(s, n, kindClaude), kindClaude, nil))
	}
	// Both full after two: the fewest live runs takes the next, the order breaking a tie.
	if fmt.Sprint(got) != "[a@x.io b@x.io a@x.io b@x.io]" {
		t.Fatalf("got %v", got)
	}
	// No bound at all (0): everything on the first.
	s.cfg.RunsPerAccount = 0
	if got := mustPick(t, s, addRun(s, 5, kindClaude), kindClaude, nil); got != "a@x.io" {
		t.Fatalf("no bound: %s", got)
	}
}

// A run moved off a benched account stays where it went when the first one comes back: it keeps the
// prompt cache it built there.
func TestPickKeepsARunWhenABetterAccountReturns(t *testing.T) {
	s := pickServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"))
	w := addRun(s, 1, kindClaude)
	mustPick(t, s, w, kindClaude, nil)
	if got := mustPick(t, s, w, kindClaude, map[string]bool{"u-a@x.io": true}); got != "b@x.io" {
		t.Fatalf("refused a: %s", got)
	}
	if got := mustPick(t, s, w, kindClaude, nil); got != "b@x.io" {
		t.Fatalf("a returned, the run must stay on b: %s", got)
	}
}

func TestPickSkipsBenchedSpentAndUnsendable(t *testing.T) {
	v := claudeLogins("benched@x.io", "spent@x.io", "dead@x.io", "here@x.io", "ok@x.io")
	v["u-dead@x.io"].NeedsReauth = true
	s := pickServe(t, v, ordered(v, "benched@x.io", "spent@x.io", "dead@x.io", "here@x.io", "ok@x.io"))
	reset := time.Now().Add(2 * time.Hour)
	updateFleet(func(st *fleetState) {
		st.Bench["u-benched@x.io"] = benchEntry{Until: time.Now().Add(time.Hour), Reason: "usage limit"}
		st.Usage["u-spent@x.io"] = Usage{Weekly: Gauge{Percent: 100, ResetsAt: &reset}, FetchedAt: time.Now()}
	})
	s.benchedHere["u-here@x.io"] = time.Now().Add(time.Minute) // benched by this process, not yet on disk
	if got := mustPick(t, s, addRun(s, 1, kindClaude), kindClaude, nil); got != "ok@x.io" {
		t.Fatalf("got %s", got)
	}
	_, err := s.pick(addRun(s, 2, kindClaude), kindClaude, "", map[string]bool{"u-ok@x.io": true})
	none, ok := err.(*noAccountError)
	if !ok || none.until.IsZero() || none.until.After(time.Now().Add(2*time.Minute)) {
		t.Fatalf("nothing left: want the earliest return (this process's bench), got %v", err)
	}
}

// A token-only account has no reset before its first answer; under auto it still goes before a key
// the order does not name, in both kinds, and a key the order names keeps its place.
func TestPickKeyAccountsLastInAuto(t *testing.T) {
	v := Vault{
		"zed@example.com":       {UUID: "zed@example.com", Email: "zed@example.com", HeadlessToken: "sk-ant-oat01-z"},
		"key:anthropic-1":       {UUID: "key:anthropic-1", Email: "anthropic-1", APIKey: "sk-ant-api03-k"},
		"codex:key:alpha":       {UUID: "codex:key:alpha", Email: "alpha", Kind: kindCodex, APIKey: "sk-proj-a"},
		"codex:max@example.com": {UUID: "codex:max@example.com", Email: "max@example.com", Kind: kindCodex},
	}
	s := pickServe(t, v, prefs{Order: []string{autoSlot}})
	codexHomes(t, "max@example.com")
	if got := mustPick(t, s, addRun(s, 1, kindClaude), kindClaude, nil); got != "zed@example.com" {
		t.Errorf("claude auto: %s", got)
	}
	if got := mustPick(t, s, addRun(s, 2, kindCodex), kindCodex, nil); got != "max@example.com" {
		t.Errorf("codex, empty order: %s", got)
	}
	s = pickServe(t, v, prefs{Order: []string{"key:anthropic-1", autoSlot}})
	if got := mustPick(t, s, addRun(s, 3, kindClaude), kindClaude, nil); got != "anthropic-1" {
		t.Errorf("a named key keeps its place: %s", got)
	}
	// An order that names no Claude account reads as auto (V13).
	s = pickServe(t, v, prefs{Order: []string{"gone"}})
	if got := mustPick(t, s, addRun(s, 4, kindClaude), kindClaude, nil); got != "zed@example.com" {
		t.Errorf("a stale order: %s", got)
	}
}

// A codex run never moves between a ChatGPT login and an OpenAI key (8.2).
func TestPickCodexRunKeepsItsSort(t *testing.T) {
	v := Vault{
		"codex:max@x.io":  {UUID: "codex:max@x.io", Email: "max@x.io", Kind: kindCodex},
		"codex:key:alpha": {UUID: "codex:key:alpha", Email: "alpha", Kind: kindCodex, APIKey: "sk-proj-a"},
	}
	s := pickServe(t, v, prefs{CodexOrder: []string{"codex:max@x.io", "codex:key:alpha"}})
	codexHomes(t, "max@x.io")
	w := addRun(s, 1, kindCodex)
	mustPick(t, s, w, kindCodex, nil)
	if _, err := s.pick(w, kindCodex, "", map[string]bool{"codex:max@x.io": true}); err == nil {
		t.Fatal("a run on a login must not move to a key")
	}
	k := addRun(s, 2, kindCodex)
	s.runs[k].Account = "codex:key:alpha"
	s.benchedHere["codex:key:alpha"] = time.Now().Add(time.Hour)
	if _, err := s.pick(k, kindCodex, "", nil); err == nil {
		t.Fatal("a run on a key must not move to a login")
	}
	// A new run takes either.
	if got := mustPick(t, s, addRun(s, 3, kindCodex), kindCodex, nil); got != "max@x.io" {
		t.Errorf("a new run: %s", got)
	}
}

func TestRunsSurviveARestart(t *testing.T) {
	s := pickServe(t, claudeLogins("a@x.io"), prefs{})
	w := addRun(s, 1, kindClaude)
	mustPick(t, s, w, kindClaude, nil)
	s.recordUsage(w, "", kindClaude, &Account{UUID: "key:k", Email: "k", APIKey: "sk"}, usage{Model: "claude-opus-5-5", Input: 10}, true)
	s.recordUsage(w, "", kindClaude, &Account{UUID: "key:k", Email: "k", APIKey: "sk"}, usage{}, false)
	if err := s.saveRuns(); err != nil {
		t.Fatal(err)
	}
	again := newServer(s.cfg)
	if err := again.loadRuns(); err != nil {
		t.Fatal(err)
	}
	r := again.runs[w]
	if r == nil || r.Account != "u-a@x.io" || !r.Lease || r.UserID != "user-lease" {
		t.Fatalf("run after a restart: %+v", r)
	}
	if u := r.Usage; len(u) != 1 || u[0].Tokens["input"] != 10 || u[0].Billing != "billed" || again.spend["key:k"].MicroUSD != 40 {
		t.Errorf("totals and spend after a restart: %+v %+v", u, again.spend)
	}
	// What the database does not hold yet survives too: a restart loses no lease usage.
	if p := r.Pending; len(p) != 1 || p[0].Tokens["input"] != 10 || r.Unmetered != 1 || r.PendingUnmetered != 1 {
		t.Errorf("unwritten usage after a restart: %+v", r)
	}
}

// A runs.json of v0.5 (holo's run fields and ended lists) still loads: the fields are dropped.
func TestRunsOfTheOldContractLoad(t *testing.T) {
	s, _ := testServe(t)
	old := `{"runs":{"0d4f6c1e-8a53-4c0b-9a57-000000000001":{"keyId":"claude-1","endpointId":"6f1d2a7b-0d4f-4c0b-9a57-8a53e0010001",
		"expires":1,"account":"u-a@x.io","seq":3,"acked":2}},"ended":{"6f1d2a7b-0d4f-4c0b-9a57-8a53e0010001":["w"]}}`
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runsPath(), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.loadRuns(); err != nil || s.runs["0d4f6c1e-8a53-4c0b-9a57-000000000001"].Account != "u-a@x.io" {
		t.Fatalf("an old runs.json: %v %+v", err, s.runs)
	}
}

// The defect of v0.5: runs.json was trimmed only by holo's loop. retain lets a run go once it is
// over: a key's at its expiry, a lease's once its usage was taken and leaseRunKeep after its lease;
// nothing with a request in flight.
func TestRetainTrimsTheRunsWithoutHolo(t *testing.T) {
	s, _ := testServe(t)
	now := s.now()
	past := now.Add(-time.Minute).Unix()
	s.runs = map[string]*run{
		"key-over":     {Expires: past},
		"key-live":     {Expires: now.Add(time.Hour).Unix()},
		"key-inflight": {Expires: past, inflight: 1},
		"lease-kept":   {Lease: true, Expires: past},
		"lease-over":   {Lease: true, Expires: now.Add(-leaseRunKeep - time.Minute).Unix()},
		"lease-unwritten": {Lease: true, Expires: now.Add(-leaseRunKeep - time.Minute).Unix(),
			Pending: []usageTotal{{Model: "m", Billing: "list", Tokens: map[string]int64{"input": 1}, CostMicroUSD: map[string]int64{}}}},
		"lease-unmetered": {Lease: true, Expires: now.Add(-leaseRunKeep - time.Minute).Unix(), PendingUnmetered: 1},
	}
	s.retain()
	var left []string
	for id := range s.runs {
		left = append(left, id)
	}
	slices.Sort(left)
	if strings.Join(left, " ") != "key-inflight key-live lease-kept lease-unmetered lease-unwritten" || !s.dirty {
		t.Fatalf("left after retain: %v", left)
	}
}

func TestLiveRunsForgetIdleOnes(t *testing.T) {
	s := pickServe(t, claudeLogins("a@x.io", "b@x.io"), ordered(nil, "a@x.io", "b@x.io"))
	s.cfg.RunsPerAccount = 1
	idle := addRun(s, 1, kindClaude)
	mustPick(t, s, idle, kindClaude, nil)
	s.runs[idle].LastAt = time.Now().Add(-runIdle - time.Minute)
	if got := mustPick(t, s, addRun(s, 2, kindClaude), kindClaude, nil); got != "a@x.io" {
		t.Fatalf("an idle run must not fill its account: %s", got)
	}
	// An idle run that comes back keeps its account, over the bound.
	if got := mustPick(t, s, idle, kindClaude, nil); got != "a@x.io" {
		t.Fatalf("an idle run keeps its account: %s", got)
	}
	// Expired runs (a lapsed lease) fill nothing either.
	s.cfg.RunsPerAccount = 2
	ended, expired := addRun(s, 3, kindClaude), addRun(s, 4, kindClaude)
	s.runs[ended].Account, s.runs[expired].Account = "u-b@x.io", "u-b@x.io"
	s.runs[expired].Expires = time.Now().Add(-time.Second).Unix()
	s.runs[ended].Expires = time.Now().Add(-time.Hour).Unix()
	s.runs[workerID(2)].Account = "u-b@x.io"
	if got := mustPick(t, s, addRun(s, 5, kindClaude), kindClaude, nil); got != "a@x.io" {
		t.Fatalf("a holds one live run of two: %s", got)
	}
	if n := s.liveCountsLocked("", time.Now())["u-b@x.io"]; n != 1 {
		t.Fatalf("b holds one live run, got %d", n)
	}
}

// A runs.json that does not parse is set aside and serve starts with an empty table; a vault that
// does not parse still refuses the start.
func TestCorruptRunsAreSetAside(t *testing.T) {
	logs := captureLog(t)
	s := pickServe(t, Vault{"key:spendy": {UUID: "key:spendy", Email: "spendy", APIKey: "sk-ant-api-x", BudgetUSD: 10}}, prefs{})
	if err := os.WriteFile(runsPath(), []byte(`{"runs": {"torn`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.loadState(); err != nil {
		t.Fatalf("a torn runs.json must not stop serve: %v", err)
	}
	if _, err := os.Stat(runsPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("runs.json must be moved away: %v", err)
	}
	aside, _ := filepath.Glob(runsPath() + ".corrupt-*")
	if len(aside) != 1 || !strings.Contains(logs.String(), aside[0]) {
		t.Fatalf("the torn file is kept beside it and named in the log: %v\n%s", aside, logs)
	}
	if raw, _ := os.ReadFile(aside[0]); string(raw) != `{"runs": {"torn` {
		t.Errorf("kept as it was: %q", raw)
	}
	if len(s.runs) != 0 || s.metrics.get("vibemon_state_reset_total", "file", "runs.json") != 1 ||
		!strings.Contains(logs.String(), "spendy") || !strings.Contains(logs.String(), ".corrupt-") {
		t.Fatalf("an empty table, the counter, the log naming the path and the key account:\n%s", logs)
	}

	if err := secrets.write(vaultService, `{torn`); err != nil {
		t.Fatal(err)
	}
	if err := s.loadState(); err == nil || !strings.Contains(err.Error(), "vault is corrupt") {
		t.Fatalf("a torn vault must refuse the start: %v", err)
	}
}

// A runs.json with one run that does not parse is set aside once: what was read of it is not written
// back with the next save, or every start would lose the runs and the month's spend again.
func TestARunsFileSetAsideIsNotWrittenBack(t *testing.T) {
	captureLog(t)
	s := pickServe(t, Vault{}, prefs{})
	if err := os.WriteFile(runsPath(), []byte(`{"runs": {"broken": {"expires": "yesterday"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.loadState(); err != nil {
		t.Fatal(err)
	}
	kept := addRun(s, 1, kindClaude)
	s.mu.Lock()
	s.dirty = true
	s.mu.Unlock()
	if err := s.saveRuns(); err != nil {
		t.Fatal(err)
	}
	again := newServer(s.cfg)
	if err := again.loadState(); err != nil {
		t.Fatal(err)
	}
	if aside, _ := filepath.Glob(runsPath() + ".corrupt-*"); len(aside) != 1 || again.metrics.get("vibemon_state_reset_total", "file", "runs.json") != 0 {
		t.Errorf("set aside again: %v", aside)
	}
	if again.runs[kept] == nil || len(again.runs) != 1 {
		t.Errorf("the runs of the save: %v", again.runs)
	}
}
