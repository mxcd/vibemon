package main

import (
	"strings"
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
	if out, err := run("a@x.io", "0"); err != nil || !strings.Contains(out, "keeps nothing") || loadPrefs().reserve("a") != 0 {
		t.Errorf("remove: %q %v", out, err)
	}
}
