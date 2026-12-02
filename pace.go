package main

import (
	"fmt"
	"strings"
	"time"
)

// The one place a limit window is judged: which windows gate an account, and when one of them stops
// it. rank asks here for every verdict, so exec, pick, the auth proxy and auto-switch agree on what
// "spent" means.

// gatingWindows are the windows that decide whether an account may run: the session while the
// account has one (Ultra and some ChatGPT plans report none), the week, and the per-model window
// when it scopes the model about to run or no model is named. Codex's per-model limits (Extra) are
// shown, never gating.
func gatingWindows(u *Usage, model string) []*Gauge {
	var out []*Gauge
	if u.Session.Live() {
		out = append(out, &u.Session)
	}
	out = append(out, &u.Weekly)
	if u.Scoped != nil && (model == "" || strings.EqualFold(u.Scoped.Label, model)) {
		out = append(out, u.Scoped)
	}
	return out
}

// spentGauge returns the first gating window at or over the ceiling and the reason it stops the
// account.
func spentGauge(u *Usage, model string, ceiling float64, now time.Time) (reason string, g *Gauge) {
	for _, g := range gatingWindows(u, model) {
		if g.Percent >= ceiling && windowOpen(g, u.FetchedAt, now) {
			return fmt.Sprintf("%s at %.0f%%", g.Label, g.Percent), g
		}
	}
	return "", nil
}

// windowOpen reports whether cached numbers for a window still hold: until its reset, and without a
// reset for six hours after the poll. The monitor may not be running.
func windowOpen(g *Gauge, fetched, now time.Time) bool {
	if g.ResetsAt != nil {
		return g.ResetsAt.After(now)
	}
	return now.Sub(fetched) < 6*time.Hour
}
