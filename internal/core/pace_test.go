package core

import (
	"math"
	"testing"
	"time"
)

func TestStandingOf(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	in := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	day := 24 * time.Hour
	week := func(pct float64, reset *time.Time) Gauge {
		return Gauge{Label: "Weekly", Percent: pct, ResetsAt: reset}
	}
	session := func(pct float64, reset *time.Time) Gauge {
		return Gauge{Label: "Session", Percent: pct, ResetsAt: reset}
	}
	cases := []struct {
		name     string
		usage    *Usage
		model    string
		budget   float64
		pace     float64
		reset    time.Time
		headroom float64
	}{
		{"no numbers: fresh", nil, "", 100, 1, farOff, 100},
		{"week without a reset: fresh", &Usage{Weekly: week(40, nil)}, "", 100, 1, farOff, 100},
		{"week whose reset is past: fresh", &Usage{Weekly: week(99, in(-time.Hour))}, "", 100, 1, farOff, 100},
		{"half used, half left: on schedule", &Usage{Weekly: week(50, in(84*time.Hour))}, "", 100, 1, now.Add(84 * time.Hour), 50},
		{"behind: most of it left, two days to go", &Usage{Weekly: week(20, in(2*day))}, "", 100, 0.8 / (2.0 / 7), now.Add(2 * day), 80},
		{"ahead: most of it used, five days to go", &Usage{Weekly: week(80, in(5*day))}, "", 100, 0.2 / (5.0 / 7), now.Add(5 * day), 20},
		{"near the reset the pace is capped, not infinite", &Usage{Weekly: week(50, in(time.Minute))}, "", 100, 0.5 * 500, now.Add(time.Minute), 50},
		{"over the budget: negative", &Usage{Weekly: week(80, in(84*time.Hour))}, "", 75, -5.0 / 75 / 0.5, now.Add(84 * time.Hour), -5},
		{"a smaller budget is spread the same way", &Usage{Weekly: week(25, in(84*time.Hour))}, "", 50, 1, now.Add(84 * time.Hour), 25},
		{"no budget at all", &Usage{Weekly: week(0, in(84*time.Hour))}, "", 0, 0, now.Add(84 * time.Hour), 0},
		{"jitter around the hour rounds to the minute", &Usage{Weekly: week(50, in(84*time.Hour-400*time.Millisecond))}, "", 100, 0.5 / ((84*time.Hour - 400*time.Millisecond).Hours() / (7 * 24)), now.Add(84 * time.Hour), 50},
		{"Ultra: no session, the week alone", &Usage{Session: session(0, nil), Weekly: week(20, in(2*day))}, "", 100, 0.8 / (2.0 / 7), now.Add(2 * day), 80},
		{"session ahead of its 5 h holds back a week that is behind", &Usage{Session: session(80, in(150*time.Minute)), Weekly: week(10, in(day))},
			"", 100, 0.2 / 0.5, now.Add(150 * time.Minute), 20},
		{"a week ahead of schedule outweighs a session that is behind", &Usage{Session: session(10, in(4*time.Hour)), Weekly: week(90, in(6*day))},
			"", 100, 0.1 / (6.0 / 7), now.Add(6 * day), 10},
		{"a Codex window names its own length", &Usage{Session: Gauge{Label: "Session", Percent: 50, ResetsAt: in(30 * time.Minute), WindowSeconds: 3600},
			Weekly: Gauge{Label: "Weekly", Percent: 0, ResetsAt: in(6 * day), WindowSeconds: weekSeconds}}, "", 100, 1, now.Add(30 * time.Minute), 50},
		{"a per-model window gates the model it scopes", &Usage{Weekly: week(10, in(day)), Scoped: &Gauge{Label: "Fable", Percent: 70, ResetsAt: in(84 * time.Hour)}},
			"fable", 100, 0.3 / 0.5, now.Add(84 * time.Hour), 30},
		{"and no other", &Usage{Weekly: week(10, in(day)), Scoped: &Gauge{Label: "Fable", Percent: 70, ResetsAt: in(84 * time.Hour)}},
			"sonnet", 100, 0.9 * 7, now.Add(day), 90},
	}
	for _, tc := range cases {
		s := standingOf(tc.usage, tc.model, tc.budget, keep{}, now)
		if math.Abs(s.Pace-tc.pace) > 1e-9 || !s.Reset.Equal(tc.reset) || math.Abs(s.Headroom-tc.headroom) > 1e-9 {
			t.Errorf("%s: pace %.4f reset %v headroom %.1f, want %.4f %v %.1f", tc.name, s.Pace, s.Reset, s.Headroom, tc.pace, tc.reset, tc.headroom)
		}
	}
}

func TestBudget(t *testing.T) {
	cases := []struct {
		name             string
		ceiling, reserve float64
		want             float64
	}{
		{"exec's ceiling", defaultCeiling, 0, 90},
		{"the switch pick drains to the limit", 100, 0, 100},
		{"a reserve lowers it", 100, 25, 75},
		{"a ceiling below the reserve's budget wins", defaultCeiling, 5, 90},
		{"no ceiling still stops at the limit", math.Inf(1), 0, 100},
		{"nor past a reserve", math.Inf(1), 25, 75},
	}
	for _, tc := range cases {
		if got := budget(tc.ceiling, tc.reserve); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// One definition of spent: at or over the budget while the window is open, and the reason says
// when the reserve, not the ceiling or the limit, is what stopped the account.
func TestSpentGaugeNamesTheReserve(t *testing.T) {
	now := time.Now()
	reset := now.Add(48 * time.Hour)
	at := func(pct float64) *Usage {
		return &Usage{Weekly: Gauge{Label: "Weekly", Percent: pct, ResetsAt: &reset}, FetchedAt: now}
	}
	cases := []struct {
		name             string
		usage            *Usage
		ceiling, reserve float64
		want             string
	}{
		{"under the budget", at(70), 100, 25, ""},
		{"the reserve stops it", at(76), 100, 25, "Weekly at 76% (25% kept in reserve)"},
		{"the ceiling would have stopped it anyway", at(92), defaultCeiling, 25, "Weekly at 92%"},
		{"the limit itself", at(100), math.Inf(1), 5, "Weekly at 100%"},
		{"no reserve, no ceiling: the limit", at(100), math.Inf(1), 0, "Weekly at 100%"},
		{"no reserve, under the limit", at(99), math.Inf(1), 0, ""},
	}
	for _, tc := range cases {
		reason, g := spentGauge(tc.usage, "", tc.ceiling, keep{reserve: tc.reserve}, now)
		if reason != tc.want || (g == nil) != (tc.want == "") {
			t.Errorf("%s: %q (%v), want %q", tc.name, reason, g, tc.want)
		}
	}
}

// One window driven at its even rate stays at pace 1 to its reset and lands exactly on the budget.
func TestPaceOfAWindowDrivenEvenly(t *testing.T) {
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	reset := start.Add(sessionLength)
	for _, budget := range []float64{100, 75} {
		for m := 0; m < 300; m += 30 {
			now := start.Add(time.Duration(m) * time.Minute)
			g := Gauge{Percent: budget * float64(m) / 300, ResetsAt: &reset}
			if p := newWindow(&g, sessionLength).pace(budget, now); math.Abs(p-1) > 1e-9 {
				t.Errorf("budget %.0f, minute %d: pace %.4f, want 1", budget, m, p)
			}
		}
	}
}

// A reserve stays whole until its window reaches it, then runs down in a straight line to its
// minimum at the reset; the next window starts whole again.
func TestKeepRunsDownFromTheEntryToTheReset(t *testing.T) {
	entered := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	reset := entered.Add(10 * time.Hour)
	week := &Gauge{Label: "Weekly", Percent: 80, ResetsAt: &reset}
	k := keep{reserve: 25, floor: 5, entered: map[string]time.Time{"Weekly": entered}}
	for _, tc := range []struct {
		name string
		at   time.Time
		want float64
	}{
		{"before the entry", entered.Add(-time.Hour), 25},
		{"at the entry", entered, 25},
		{"half way to the reset", entered.Add(5 * time.Hour), 15},
		{"just before the reset", reset.Add(-time.Second), 5},
		{"the next window", reset, 25},
	} {
		if got := k.of(week, tc.at); math.Abs(got-tc.want) > 0.01 {
			t.Errorf("%s: %.2f, want %.0f", tc.name, got, tc.want)
		}
	}
	if got := k.of(&Gauge{Label: "Fable", ResetsAt: &reset}, entered.Add(5*time.Hour)); got != 25 {
		t.Errorf("a window that never reached the reserve keeps it whole: %v", got)
	}
	if got := (keep{reserve: 25, floor: 25, entered: k.entered}).of(week, entered.Add(5*time.Hour)); got != 25 {
		t.Errorf("a minimum at the reserve keeps it whole: %v", got)
	}
	// Half way the pool may use 85 %: at 80 the account runs, standing on the run-down budget.
	mid := entered.Add(5 * time.Hour)
	u := &Usage{Weekly: *week, FetchedAt: mid}
	if reason, g := spentGauge(u, "", 100, k, mid); g != nil {
		t.Errorf("at 80 %% under a reserve run down to 15 %%: %s", reason)
	}
	if s := standingOf(u, "", 100, k, mid); math.Abs(s.Headroom-5) > 0.01 {
		t.Errorf("headroom %.2f, want 5", s.Headroom)
	}
	if reason, _ := spentGauge(u, "", 100, k, entered.Add(time.Minute)); reason != "Weekly at 80% (25% kept in reserve)" {
		t.Errorf("just after the entry the reserve stops it: %q", reason)
	}
}
