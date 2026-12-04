package core

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// The one place a limit window is judged: which windows gate an account, when one of them stops it,
// and how far behind or ahead of schedule it runs. rank asks here for every verdict, so exec, pick,
// both proxies and auto-switch agree on what "spent" means.

// The window lengths the Claude API leaves implicit. A Codex gauge names its own (WindowSeconds).
const (
	sessionLength = 5 * time.Hour
	weekLength    = 7 * 24 * time.Hour
)

// minWindowLeft keeps a pace finite in a window's last moments (20 minutes of a week, 36 seconds of
// a session), where the share of the window still ahead runs to zero.
const minWindowLeft = 1.0 / 500

// window is one limit that gates an account, with its length.
type window struct {
	*Gauge
	length time.Duration
}

func newWindow(g *Gauge, length time.Duration) window {
	if g.WindowSeconds > 0 {
		length = time.Duration(g.WindowSeconds) * time.Second
	}
	return window{g, length}
}

// gatingWindows are the windows that decide whether an account may run: the session while the
// account has one (Ultra and some ChatGPT plans report none), the week, and the per-model window
// when it scopes the model about to run or no model is named. Codex's per-model limits (Extra) are
// shown, never gating.
func gatingWindows(u *Usage, model string) []window {
	var out []window
	if u.Session.Live() {
		out = append(out, newWindow(&u.Session, sessionLength))
	}
	out = append(out, newWindow(&u.Weekly, weekLength))
	if u.Scoped != nil && (model == "" || strings.EqualFold(u.Scoped.Label, model)) {
		out = append(out, newWindow(u.Scoped, weekLength))
	}
	return out
}

// budget is the percent of each window the pool may use: the ceiling, and never what the account
// keeps in reserve.
func budget(ceiling, reserve float64) float64 {
	return min(ceiling, 100-reserve)
}

// keep is what an account holds back of its windows. Its reserve stays whole until a window's usage
// first reaches it; from then on that window's reserve runs down in a straight line to the floor at
// the window's reset, so a reserve nobody claimed is spent by the pool instead of lost at the reset
// (MaPa, 04.12.2026). A floor at the reserve (the default) keeps it whole.
type keep struct {
	reserve, floor float64
	// entered is, by gauge label, when the running window's usage first reached the reserve, noted
	// by the poll (noteReserveEntries); a window not in it has not.
	entered map[string]time.Time
}

// of is the percent of window g kept back at t. At or after g's reset a new window runs, which has
// not reached its reserve yet.
func (k keep) of(g *Gauge, t time.Time) float64 {
	at, ok := k.entered[g.Label]
	if k.floor >= k.reserve || !ok || g.ResetsAt == nil || !g.ResetsAt.After(at) || !t.After(at) || !t.Before(*g.ResetsAt) {
		return k.reserve
	}
	return k.reserve - (k.reserve-k.floor)*float64(t.Sub(at))/float64(g.ResetsAt.Sub(at))
}

// spentGauge returns the first gating window at or over its budget and the reason it stops the
// account, which names the reserve when that, not the ceiling or the limit itself, is what stopped
// it.
func spentGauge(u *Usage, model string, ceiling float64, k keep, now time.Time) (reason string, g *Gauge) {
	for _, w := range gatingWindows(u, model) {
		reserve := k.of(w.Gauge, now)
		if w.Percent >= budget(ceiling, reserve) && windowOpen(w.Gauge, u.FetchedAt, now) {
			reason = fmt.Sprintf("%s at %.0f%%", w.Label, w.Percent)
			if reserve > 0 && w.Percent < min(ceiling, 100) {
				reason += fmt.Sprintf(" (%.0f%% kept in reserve)", reserve)
			}
			return reason, w.Gauge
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

// fresh: a window without a reset, or one whose reset is past (the cached numbers predate it), has
// all of its budget ahead of it.
func (w window) fresh(now time.Time) bool {
	return w.ResetsAt == nil || !w.ResetsAt.After(now)
}

// headroom is the percent of budget the window still has, negative once it is over.
func (w window) headroom(budget float64, now time.Time) float64 {
	if w.fresh(now) {
		return budget
	}
	return budget - w.Percent
}

// pace is how many times its even rate the window has to be driven from now on to end exactly at
// budget at its reset: 1 is on schedule, above 1 behind (quota is about to be lost), below 1 ahead.
// With headroom left it grows without bound toward the reset, so the window closing next is drained
// first by itself; far from any reset the accounts are kept level.
func (w window) pace(budget float64, now time.Time) float64 {
	if budget <= 0 {
		return 0
	}
	left := 1.0
	if !w.fresh(now) {
		left = min(max(float64(w.ResetsAt.Sub(now))/float64(w.length), minWindowLeft), 1)
	}
	return w.headroom(budget, now) / budget / left
}

// standing is how an account stands under one budget: what the auto slot sorts by and what the
// staying-put rules weigh.
type standing struct {
	// Pace is the lowest pace of the gating windows: the tightest window decides, so an account whose
	// session is ahead of its 5 h waits even when its week is behind.
	Pace float64
	// Reset is when the window that sets Pace resets, to the minute, the tie-break; far off when that
	// window is fresh. The API reports a reset with sub-second jitter around the full hour (03:59:59.6,
	// 15:00:00.2), so a truncation would let two polls of one window land on either side of a minute.
	Reset time.Time
	// Headroom is the least percent left under the budget on any gating window.
	Headroom float64
}

var farOff = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

// standingOf weighs an account's gating windows, each under its budget: the ceiling, less what k
// keeps of it. An account without numbers is fresh.
func standingOf(u *Usage, model string, ceiling float64, k keep, now time.Time) standing {
	s := standing{Pace: 1, Reset: farOff, Headroom: budget(ceiling, k.reserve)}
	if u == nil {
		return s
	}
	// Every account has a week, so the least headroom of its windows replaces this.
	s.Headroom = math.Inf(1)
	for i, w := range gatingWindows(u, model) {
		budget := budget(ceiling, k.of(w.Gauge, now))
		if p := w.pace(budget, now); i == 0 || p < s.Pace {
			s.Pace, s.Reset = p, farOff
			if !w.fresh(now) {
				s.Reset = w.ResetsAt.Round(time.Minute)
			}
		}
		s.Headroom = min(s.Headroom, w.headroom(budget, now))
	}
	return s
}
