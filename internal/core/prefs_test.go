package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// A reserve survives a save, is checked when set, leaves with its account and follows a re-key.
func TestReserveRoundTripAndMigration(t *testing.T) {
	sandbox(t)
	v := testVault()
	p := prefs{Reserve: map[string]float64{"gone": 30}}
	for _, bad := range []float64{-1, 91, 100} {
		if err := p.setReserve(v, "a", bad); err == nil {
			t.Errorf("a reserve of %v must be refused", bad)
		}
	}
	if err := p.setReserve(v, "a", 25); err != nil {
		t.Fatal(err)
	}
	if err := p.setReserve(v, "codex:x@x.io", 10); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Reserve["gone"]; ok {
		t.Error("the reserve of an account that left the vault must go on the next save")
	}
	if err := savePrefs(p); err != nil {
		t.Fatal(err)
	}
	got := loadPrefs()
	if got.reserve("a") != 25 || got.reserve("codex:x@x.io") != 10 || got.reserve("b") != 0 {
		t.Errorf("after the round trip: %v", got.Reserve)
	}
	if err := got.setReserve(v, "codex:x@x.io", 0); err != nil || len(got.Reserve) != 1 {
		t.Errorf("0 removes the entry: %v, %v", got.Reserve, err)
	}

	migrateAccountKey("a", "uuid-a")
	if got := loadPrefs(); got.reserve("uuid-a") != 25 || got.reserve("a") != 0 {
		t.Errorf("the reserve must follow the re-key: %v", got.Reserve)
	}
	// A hand-edited file cannot take the pool past its tenth or below nothing.
	if r := (prefs{Reserve: map[string]float64{"a": 95, "b": -5}}); r.reserve("a") != maxReserve || r.reserve("b") != 0 {
		t.Errorf("out of range: %v %v", r.reserve("a"), r.reserve("b"))
	}
}

// The reserve caps every pick, named in the order or not; the account Claude Code was switched to by
// hand runs on to its real limit.
func TestReserveCapsThePicks(t *testing.T) {
	v := testVault()
	reset := time.Now().Add(48 * time.Hour)
	st := &fleetState{Usage: map[string]Usage{
		"a": {Weekly: Gauge{Label: "Weekly", Percent: 80, ResetsAt: &reset}, FetchedAt: time.Now()},
	}, Bench: map[string]benchEntry{}}
	p := prefs{Order: []string{"a", "b"}, Reserve: map[string]float64{"a": 25}}

	run, skip, _ := rank(v, p, st, switchPick)
	if len(run) != 1 || run[0].Account.UUID != "b" {
		t.Fatalf("a is over its budget and must not be switched to: run %v", emails(run))
	}
	if len(skip) != 1 || skip[0].Reason != "Weekly at 80% (25% kept in reserve)" || !skip[0].Until.Equal(reset) {
		t.Errorf("skipped: %+v", skip)
	}
	if run, _, _ := rank(v, p, st, pickOptions{Dir: "/x", Ceiling: defaultCeiling}); len(run) == 0 || run[0].Account.UUID != "b" {
		t.Errorf("exec must stop at the reserve too: %v", emails(run))
	}
	if !usableByHand(v, st, "a") {
		t.Error("an account held by hand runs on past its budget")
	}
	st.Usage["a"] = Usage{Weekly: Gauge{Label: "Weekly", Percent: 100, ResetsAt: &reset}, FetchedAt: time.Now()}
	if usableByHand(v, st, "a") {
		t.Error("an account held by hand stops at its real limit")
	}
}

func TestCmdReserve(t *testing.T) {
	sandbox(t)
	if err := saveVault(testVault()); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		var err error
		out := captureStdout(t, func() { err = cmdReserve(args) })
		return out, err
	}
	if out, err := run(); err != nil || !strings.Contains(out, "no reserves") {
		t.Errorf("empty list: %q %v", out, err)
	}
	if out, err := run("A@X.IO", "25%"); err != nil || !strings.Contains(out, "a@x.io keeps 25% in reserve: the pool stops at 75%") {
		t.Errorf("set: %q %v", out, err)
	}
	if _, err := run("x@x.io", "10", "--kind", "codex"); err != nil {
		t.Errorf("set codex: %v", err)
	}
	out, err := run()
	if err != nil || !strings.Contains(out, "claude  a@x.io") || !strings.Contains(out, "codex   x@x.io") {
		t.Errorf("list: %q %v", out, err)
	}
	if got := loadPrefs(); got.reserve("a") != 25 || got.reserve("codex:x@x.io") != 10 {
		t.Errorf("prefs: %v", got.Reserve)
	}
	if _, err := run("a@x.io", "95"); err == nil {
		t.Error("95 must be refused")
	}
	if _, err := run("nobody@x.io", "5"); err == nil {
		t.Error("an unknown email must be refused")
	}
	if out, err := run("a@x.io", "25", "--min", "5"); err != nil || !strings.Contains(out, "then runs it down to 5% by the reset") || loadPrefs().reserveMin("a") != 5 {
		t.Errorf("min: %q %v", out, err)
	}
	if out, err := run(); err != nil || !strings.Contains(out, "25%, runs down to 5%") {
		t.Errorf("list with a minimum: %q %v", out, err)
	}
	if _, err := run("a@x.io", "20"); err != nil || loadPrefs().reserveMin("a") != 5 {
		t.Error("without --min the minimum set before stays")
	}
	if out, err := run("a@x.io", "0"); err != nil || !strings.Contains(out, "keeps nothing") || loadPrefs().reserve("a") != 0 || loadPrefs().ReserveMin != nil {
		t.Errorf("remove: %q %v", out, err)
	}
}

// A minimum never exceeds its reserve, and one at the reserve keeps the reserve whole.
func TestReserveMin(t *testing.T) {
	v := testVault()
	p := prefs{}
	if err := p.setReserve(v, "a", 25); err != nil {
		t.Fatal(err)
	}
	if p.reserveMin("a") != 25 {
		t.Errorf("no minimum: the reserve stays whole, got %v", p.reserveMin("a"))
	}
	if err := p.setReserveMin("a", 5); err != nil || p.reserveMin("a") != 5 {
		t.Fatalf("set: %v %v", p.reserveMin("a"), err)
	}
	if err := p.setReserve(v, "a", 3); err != nil || p.reserveMin("a") != 3 || p.ReserveMin != nil {
		t.Errorf("a reserve lowered under its minimum takes the minimum along: %v %v", p.reserveMin("a"), p.ReserveMin)
	}
	if err := p.setReserveMin("a", -1); err == nil {
		t.Error("a negative minimum must be refused")
	}
}

// The settings window sends every reserve at once: they replace the stored ones, an account that is
// not in the vault is dropped, and an out-of-range value is refused with nothing changed.
func TestSetReserves(t *testing.T) {
	v := testVault()
	p := prefs{Reserve: map[string]float64{"a": 20, "b": 10}}
	if err := p.setReserves(v, map[string]float64{"a": 30, "gone": 15, "codex:x@x.io": 0}); err != nil {
		t.Fatal(err)
	}
	if len(p.Reserve) != 1 || p.reserve("a") != 30 {
		t.Errorf("reserves = %v, want only a at 30", p.Reserve)
	}
	if err := p.setReserves(v, map[string]float64{"b": 95}); err == nil {
		t.Error("95 must be refused")
	}
}

// pick shows each account's pace, rounded to two decimals in --json.
func TestPickShowsThePace(t *testing.T) {
	sandbox(t)
	if err := saveVault(testVault()); err != nil {
		t.Fatal(err)
	}
	reset := time.Now().Add(42 * time.Hour) // a quarter of the week left
	cacheUsage(map[string]Usage{"b": weekly(50, &reset)})
	var err error
	out := captureStdout(t, func() { err = cmdPick([]string{"--kind", "claude", "--json"}) })
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Runnable []struct {
			Email string  `json:"email"`
			Pace  float64 `json:"pace"`
		} `json:"runnable"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if len(got.Runnable) == 0 || got.Runnable[0].Email != "b@x.io" || got.Runnable[0].Pace != 1.78 {
		t.Errorf("b, 40 of its 90 left with a quarter of the week to go, must lead at pace 1.78: %s", out)
	}
	out = captureStdout(t, func() { err = cmdPick([]string{"--kind", "claude"}) })
	if err != nil || !strings.Contains(out, "> claude  b@x.io                             pace  1.78") {
		t.Errorf("text: %q %v", out, err)
	}
}

// Writers in different processes go through one lock: twenty reserve changes at once all land.
// (Review round 1: the CLI and the settings window each read, changed and wrote prefs.json.)
func TestUpdatePrefsKeepsEveryChange(t *testing.T) {
	sandbox(t)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := fmt.Sprintf("acct-%d", i)
			if err := updatePrefs(func(p *prefs) error {
				if p.Reserve == nil {
					p.Reserve = map[string]float64{}
				}
				p.Reserve[key] = 10
				return nil
			}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := len(loadPrefs().Reserve); n != 20 {
		t.Errorf("%d of 20 reserves survived", n)
	}
}

// The settings save checks reserves against the vault as it is now, and saves nothing when the vault
// cannot be read: pruning against a failed read would have dropped every reserve.
func TestSavePolicyNeedsTheVault(t *testing.T) {
	sandbox(t)
	if err := savePrefs(prefs{Reserve: map[string]float64{"a": 25}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { vaultLoader = loadVault })
	vaultLoader = func() (Vault, error) { return nil, errors.New("keychain locked") }
	if _, err := savePolicy(policy{Order: []string{"b"}, Reserve: map[string]float64{"a": 25, "b": 30}}); err == nil {
		t.Error("a save without a readable vault must fail")
	}
	if p := loadPrefs(); p.reserve("a") != 25 || len(p.Order) != 0 {
		t.Errorf("nothing may change: %+v", p)
	}
	vaultLoader = func() (Vault, error) { return testVault(), nil }
	p, err := savePolicy(policy{Order: []string{"b"}, Reserve: map[string]float64{"a": 25, "b": 30, "gone": 5}})
	if err != nil || p.reserve("b") != 30 || p.reserve("gone") != 0 || loadPrefs().Order[0] != "b" {
		t.Errorf("saved %+v, %v", p, err)
	}
}
