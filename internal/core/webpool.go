package core

import (
	"context"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// The pool chart: for each account kind and window, the headroom of every account the viewer may
// use, stacked as a share of the whole pool, from the chart's range behind the last poll through one
// window length ahead of it. Ahead of the poll nothing more is spent: an account keeps its usage
// until its window resets and has its whole budget again after, so every reset is a step up. Resets
// seen in the history and resets ahead are marked (MaPa chose this view, 04.12.2026, from the
// prototypes on the branch prototype/global-capacity).
//
// The usage APIs report a percent of each account's window, never tokens, so the unit is the pool
// itself: accounts count by planWeight, and a percent of the pool is a percent of that sum.

// The pool chart's viewBox is 0 0 960 280; the plot sits inside these bounds.
const (
	poolX0, poolX1 = 44.0, 944.0
	poolY0, poolY1 = 22.0, 248.0
	// poolSteps is how many slices the axis is cut into for the bands; resets are added at their
	// instant, so a step up stays vertical.
	poolSteps = 240
	// poolColumns is how often across the axis the page gets each band's value, for the pointer.
	poolColumns = 120
	// poolResetDrop is how far a window's usage falls between two samples, in points and to at most
	// half, to count as its reset in the history.
	poolResetDrop = 10
	// poolMinFrees is the least share of the pool, in percent, a reset has to give back to be marked.
	poolMinFrees = 0.05
)

// poolChart is one kind's pool in one window.
type poolChart struct {
	ID, Kind, Window, Title string
	// Available is the share of the pool available at the last poll and Budget the share the
	// accounts' budgets allow then (reserves and the pool's ceiling taken off), both in percent;
	// BudgetLine is that share across the axis, rising where a reserve runs down.
	Available, Budget float64
	BudgetLine        string
	NowX              float64
	Bands             []poolBand
	Ticks             []tick
	Resets            []poolReset
	Columns           []poolColumn
	// Since, AsOf (the last poll) and Until bound the axis, in unix milliseconds.
	Since, AsOf, Until int64
}

// poolBand is one account's headroom, stacked on the bands before it.
type poolBand struct {
	Key, Email, Plan string
	Weight           float64
	Available        float64 // percent of the pool, at the last poll
	Points           string  // the band's polygon
}

// poolReset is a moment one account's headroom grows: a reset of the window, or of the week the
// window draws on.
type poolReset struct {
	X                  float64
	At                 time.Time
	Key, Email, Window string
	Ahead              bool
	Frees              float64 // percent of the pool the reset gives back
}

// poolColumn is every band's value at one moment, in percent of the pool.
type poolColumn struct {
	X      float64
	At     int64
	Values []float64
}

// poolWindow is a window the pool chart can show.
type poolWindow struct {
	ID     string // weekly, model, session
	Title  string
	length time.Duration
}

// poolSeries is one window of one account across the chart: its history, and ahead of the poll its
// usage now until its reset.
type poolSeries struct {
	g      *Gauge // the window as polled; nil when the account has none
	past   []point
	now    float64
	reset  *time.Time
	absent bool // the account has no such window (Ultra's 5 h): nothing of it is used
}

// budgetAt is the percent of the window the pool may use at t, what k keeps of it taken off.
func (s poolSeries) budgetAt(ceiling float64, k keep, t time.Time) float64 {
	if s.g == nil {
		return budget(ceiling, k.reserve)
	}
	return budget(ceiling, k.of(s.g, t))
}

// used is the window's usage at t: the last sample at or before it (the first one before the
// first), and after the poll its usage now until its reset, 0 after.
func (s poolSeries) used(t, asOf time.Time) float64 {
	switch {
	case s.absent:
		return 0
	case t.After(asOf):
		if s.reset != nil && !t.Before(*s.reset) {
			return 0
		}
		return s.now
	case len(s.past) == 0:
		return s.now
	}
	i := sort.Search(len(s.past), func(i int) bool { return s.past[i].at.After(t) })
	return s.past[max(i-1, 0)].pct
}

// resetsAhead is the window's reset when it falls in (asOf, until].
func (s poolSeries) resetsAhead(asOf, until time.Time) []time.Time {
	if s.absent || s.reset == nil || !s.reset.After(asOf) || s.reset.After(until) {
		return nil
	}
	return []time.Time{*s.reset}
}

// resetsSeen are the samples at which the history shows the window reset.
func (s poolSeries) resetsSeen() []time.Time {
	var out []time.Time
	for i := 1; i < len(s.past); i++ {
		if prev, cur := s.past[i-1].pct, s.past[i].pct; prev-cur >= poolResetDrop && cur <= prev/2 {
			out = append(out, s.past[i].at)
		}
	}
	return out
}

// poolMember is one account in a pool chart.
type poolMember struct {
	panelAccount
	weight, ceiling float64
	keep            keep
	own             poolSeries
	// week is the account's week when the window draws on it (the 5 h and the per-model window):
	// neither offers more than the week has left. nil for the week itself.
	week *poolSeries
}

// share is the member's headroom at t, in percent of the whole pool (weight total).
func (m poolMember) share(t, asOf time.Time, total float64) float64 {
	left := max(m.own.budgetAt(m.ceiling, m.keep, t)-m.own.used(t, asOf), 0)
	if m.week != nil {
		left = min(left, max(m.week.budgetAt(m.ceiling, m.keep, t)-m.week.used(t, asOf), 0))
	}
	return m.weight * left / total
}

// drawPools draws a pool chart per kind and window, of the accounts uses lets the viewer see.
func drawPools(state panelState, series seriesSet, uses func(key string) bool, r chartRange, asOf time.Time, server bool) []poolChart {
	var out []poolChart
	for _, kind := range []string{kindClaude, kindCodex} {
		var accounts []panelAccount
		for _, a := range state.Accounts {
			// An API key has no windows, and a login that needs a new one cannot run.
			if a.Kind == kind && a.Usage != nil && !a.APIKey && !a.NeedsReauth && uses(a.UUID) {
				accounts = append(accounts, a)
			}
		}
		for _, w := range poolWindows(accounts) {
			if c, ok := drawPool(accounts, series, kind, w, r, asOf, server); ok {
				out = append(out, c)
			}
		}
	}
	return out
}

// poolWindows are the windows the accounts have: the week always, the per-model window when one of
// them has it (named after the first), the 5 h window when one of them has it running.
func poolWindows(accounts []panelAccount) []poolWindow {
	if len(accounts) == 0 {
		return nil
	}
	out := []poolWindow{{"weekly", "Weekly", weekLength}}
	for _, a := range accounts {
		if a.Usage.Scoped != nil {
			out = append(out, poolWindow{"model", a.Usage.Scoped.Label, weekLength})
			break
		}
	}
	for _, a := range accounts {
		if a.Usage.Session.Live() {
			out = append(out, poolWindow{"session", "5h window", sessionLength})
			break
		}
	}
	return out
}

// poolSeriesOf is the account's window w as the pool chart reads it.
func poolSeriesOf(a panelAccount, series seriesSet, w string) poolSeries {
	var g *Gauge
	switch w {
	case "weekly":
		g = &a.Usage.Weekly
	case "session":
		if a.Usage.Session.Live() {
			g = &a.Usage.Session
		}
	case "model":
		g = a.Usage.Scoped
	}
	if g == nil {
		return poolSeries{absent: true}
	}
	return poolSeries{g: g, past: series[a.UUID][g.Label], now: g.Percent, reset: g.ResetsAt}
}

func drawPool(accounts []panelAccount, series seriesSet, kind string, w poolWindow, r chartRange, asOf time.Time, server bool) (poolChart, bool) {
	since, until := asOf.Add(-r.Span), asOf.Add(w.length)
	var members []poolMember
	var total float64
	for _, a := range accounts {
		m := poolMember{panelAccount: a, weight: planWeight(a.Kind, a.Plan), ceiling: poolPick(a.Kind, server).Ceiling,
			keep: a.keep(), own: poolSeriesOf(a, series, w.ID)}
		if w.ID != "weekly" {
			week := poolSeriesOf(a, series, "weekly")
			m.week = &week
		}
		members = append(members, m)
		total += m.weight
	}
	if total == 0 {
		return poolChart{}, false
	}
	x := func(t time.Time) float64 {
		return poolX0 + float64(t.Sub(since))/float64(until.Sub(since))*(poolX1-poolX0)
	}
	y := func(pct float64) float64 { return poolY1 - min(max(pct, 0), 100)/100*(poolY1-poolY0) }
	c := poolChart{ID: fragmentID("pool", kind, w.ID), Kind: kind, Window: w.ID, Title: w.Title, NowX: x(asOf),
		Since: since.UnixMilli(), AsOf: asOf.UnixMilli(), Until: until.UnixMilli()}
	c.Ticks = ticksOn(since, until, poolTickStep(until.Sub(since)), x)

	// Every moment a member's headroom may grow, each window's own label kept for the mark.
	type candidate struct {
		m      int
		at     time.Time
		window string
	}
	var candidates []candidate
	for i, m := range members {
		for _, s := range []*poolSeries{&m.own, m.week} {
			if s == nil || s.absent {
				continue
			}
			title := w.Title
			if s != &m.own {
				title = "Weekly"
			}
			for _, at := range s.resetsSeen() {
				candidates = append(candidates, candidate{i, at, title})
			}
			for _, at := range s.resetsAhead(asOf, until) {
				candidates = append(candidates, candidate{i, at, title})
			}
		}
	}
	steps := []time.Time{asOf}
	for i := 0; i <= poolSteps; i++ {
		steps = append(steps, since.Add(time.Duration(float64(until.Sub(since))*float64(i)/poolSteps)))
	}
	for _, cand := range candidates {
		steps = append(steps, cand.at.Add(-time.Millisecond), cand.at)
	}
	for _, m := range members {
		// Where a reserve starts to run down the budget bends.
		if m.own.g != nil {
			if at, ok := m.keep.entered[m.own.g.Label]; ok {
				steps = append(steps, at)
			}
		}
	}
	steps = slices.DeleteFunc(steps, func(t time.Time) bool { return t.Before(since) || t.After(until) })
	slices.SortFunc(steps, func(a, b time.Time) int { return a.Compare(b) })
	steps = slices.CompactFunc(steps, func(a, b time.Time) bool { return a.Equal(b) })

	base := make([]float64, len(steps))
	for _, m := range members {
		var top, bottom []string
		for i, t := range steps {
			v := m.share(t, asOf, total)
			bottom = append(bottom, fmt.Sprintf("%.1f,%.1f", x(t), y(base[i])))
			base[i] += v
			top = append(top, fmt.Sprintf("%.1f,%.1f", x(t), y(base[i])))
		}
		slices.Reverse(bottom)
		now := m.share(asOf, asOf, total)
		c.Bands = append(c.Bands, poolBand{Key: m.UUID, Email: m.Email, Plan: m.Plan, Weight: m.weight,
			Available: round1(now), Points: strings.Join(append(top, bottom...), " ")})
		c.Available += now
		c.Budget += m.weight * m.own.budgetAt(m.ceiling, m.keep, asOf) / total
	}
	c.Available, c.Budget = round1(c.Available), round1(c.Budget)
	line := make([]string, 0, len(steps))
	for _, t := range steps {
		var b float64
		for _, m := range members {
			b += m.weight * m.own.budgetAt(m.ceiling, m.keep, t) / total
		}
		line = append(line, fmt.Sprintf("%.1f,%.1f", x(t), y(b)))
	}
	c.BudgetLine = strings.Join(line, " ")

	for _, cand := range candidates {
		m := members[cand.m]
		frees := m.share(cand.at, asOf, total) - m.share(cand.at.Add(-time.Millisecond), asOf, total)
		if frees < poolMinFrees || cand.at.Before(since) {
			continue
		}
		c.Resets = append(c.Resets, poolReset{X: x(cand.at), At: cand.at, Key: m.UUID, Email: m.Email, Window: cand.window,
			Ahead: cand.at.After(asOf), Frees: round1(frees)})
	}
	slices.SortStableFunc(c.Resets, func(a, b poolReset) int { return a.At.Compare(b.At) })

	for i := 0; i <= poolColumns; i++ {
		t := since.Add(time.Duration(float64(until.Sub(since)) * float64(i) / poolColumns))
		col := poolColumn{X: x(t), At: t.UnixMilli()}
		for _, m := range members {
			col.Values = append(col.Values, round1(m.share(t, asOf, total)))
		}
		c.Columns = append(c.Columns, col)
	}
	return c, true
}

// poolTickStep spaces the pool chart's ticks so that about four to ten fit its span.
func poolTickStep(span time.Duration) time.Duration {
	for _, s := range []struct{ upTo, step time.Duration }{
		{2 * time.Hour, 20 * time.Minute}, {8 * time.Hour, time.Hour}, {30 * time.Hour, 4 * time.Hour},
		{4 * 24 * time.Hour, 12 * time.Hour}, {10 * 24 * time.Hour, 24 * time.Hour},
	} {
		if span <= s.upTo {
			return s.step
		}
	}
	return 48 * time.Hour
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// cachedPools draws the pool charts of the accounts uses lets the viewer see, from the range's
// cached series; a history read that fails answers the error. They are drawn per call: what the
// viewer may see differs between users, and drawing is cheap next to the read.
func cachedPools(ctx context.Context, state panelState, r chartRange, now time.Time, server bool, uses func(key string) bool) ([]poolChart, error) {
	chartCache.Lock()
	series, asOf, _, err := chartHistory(ctx, state, r, now)
	chartCache.Unlock()
	if err != nil {
		return nil, err
	}
	// The series are never changed once read; a newer read replaces them.
	return drawPools(state, series, uses, r, asOf, server), nil
}
