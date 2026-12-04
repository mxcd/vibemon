package core

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

// The dashboard's rundown charts: one server-rendered SVG per account and limit, with the account's
// reserve as a budget line and the current window's schedule. A chart is drawn as of the last poll,
// so it is the same HTML until the next one and the stream sends it only when it changed.

type chartRange struct {
	ID   string
	Span time.Duration
	Step time.Duration // x-axis tick spacing
}

// The history keeps 14 days (historyKeep), so no range goes further back.
var ranges = []chartRange{
	{"1h", time.Hour, 10 * time.Minute},
	{"6h", 6 * time.Hour, time.Hour},
	{"12h", 12 * time.Hour, 2 * time.Hour},
	{"24h", 24 * time.Hour, 4 * time.Hour},
	{"3d", 3 * 24 * time.Hour, 12 * time.Hour},
	{"7d", 7 * 24 * time.Hour, 24 * time.Hour},
	{"14d", 14 * 24 * time.Hour, 48 * time.Hour},
}

const defaultRange = "24h"

func rangeOf(id string) chartRange {
	for _, r := range ranges {
		if r.ID == id {
			return r
		}
	}
	return rangeOf(defaultRange)
}

// Plot area inside the SVG viewBox (0 0 320 106); the template draws the labels around it and the
// page reads it back from data-plot for the value under the pointer.
const (
	plotX0, plotX1 = 28.0, 312.0
	plotY0, plotY1 = 6.0, 86.0
)

const (
	// chartBuckets is the number of time slices a chart's range is cut into; each keeps its lowest
	// and its highest sample, so a chart carries at most twice as many points plus the ends of each
	// stretch, about 300, however many samples 14 days hold.
	chartBuckets = 150
	// chartGap between two samples breaks the line: the monitor was not running, and a straight line
	// across the gap would show usage nobody measured. Parked accounts are polled every 20 minutes.
	chartGap = 45 * time.Minute
)

// chartRow is one account's charts side by side, so the same window lines up across accounts.
type chartRow struct {
	Email, Kind string
	Charts      []chart
}

type chart struct {
	ID         string // the element id the stream swaps by
	Title      string
	Class      string
	Percent    float64
	Lines      []string // polylines, one per stretch without a gap
	EndX, EndY float64
	Ticks      []tick
	// Reserve is the percent the account keeps back at the last poll: the band above its line
	// (KeepLine, from the left edge, where it is KeepY, to the right) is shaded (KeptArea) and
	// labelled "keep N%" at KeepLabelY; no line draws neither. The line slopes while the reserve runs
	// down (keep), to RunsDownTo at the reset.
	Reserve, RunsDownTo float64
	RunsDown            bool
	KeepY, KeepLabelY   float64
	KeepLine, KeptArea  string
	// Stop is where the pool stops when its ceiling, not the reserve, sets the budget (the Codex
	// pool's 90): a plain line at StopY, labelled at StopLabelY; 0 draws none.
	Stop              float64
	StopY, StopLabelY float64
	// Schedule is where usage would be had the current window been spent evenly up to its budget;
	// nil without a reset ahead.
	Schedule *segment
	Pace     paceNote
	// ResetsAt is when the window resets, nil without a reset after the last poll.
	ResetsAt *time.Time
	// Since and AsOf bound the x axis, in unix milliseconds.
	Since, AsOf int64
}

type segment struct{ X1, Y1, X2, Y2 float64 }

type tick struct {
	X     float64
	Label string
}

// paceNote is a window's pace as the chart title shows it: the number and what it means, or only the
// meaning once the budget is spent. Zero without a schedule.
type paceNote struct {
	Text, Word string
}

// Below reports whether pct lies under the budget line, so a severity threshold inside the kept band
// is not drawn over it.
func (c chart) Below(pct float64) bool { return c.Reserve == 0 || pct < 100-c.Reserve }

// Label is the pace as the chart title shows it, "" without a schedule.
func (n paceNote) Label() string {
	if n.Text == "" {
		return n.Word
	}
	return n.Text + " · " + n.Word
}

// lines are the heights of every line the template draws across the plot: the grid at 0, 50 and
// 100, the severity lines it shows, the reserve's and the pool's.
func (c chart) lines() []float64 {
	out := []float64{yOf(0), yOf(50), yOf(100)}
	for _, pct := range []float64{80, 95} {
		if c.Below(pct) {
			out = append(out, yOf(pct))
		}
	}
	if c.KeepLine != "" {
		out = append(out, c.KeepY)
	}
	if c.Stop > 0 {
		out = append(out, c.StopY)
	}
	return out
}

// clearBaseline is the first baseline at or under from whose text (about 11 units above the
// baseline, 4 under it) no line in lines runs through.
func clearBaseline(from float64, lines []float64) float64 {
	y := from
	for moved := true; moved; {
		moved = false
		for _, l := range lines {
			if l >= y-11 && l <= y+4 {
				y, moved = l+15, true
			}
		}
	}
	return y
}

func yOf(pct float64) float64 { return plotY1 - min(max(pct, 0), 100)/100*(plotY1-plotY0) }

func xOf(t, since, until time.Time) float64 {
	return plotX0 + float64(t.Sub(since))/float64(until.Sub(since))*(plotX1-plotX0)
}

// ticks are marks on the wall clock of each day in the range, built with time.Date, so a DST day's
// marks read like any other's (00:00, 04:00, 08:00 local). A wall time the change skips gets no
// mark; one it repeats gets a mark at each instant when the step is an hour or less (the hours are
// real) and at its first otherwise; a mark not after the one before it is dropped. A sub-day step
// labels midnight with the date.
func ticks(since, until time.Time, r chartRange) []tick {
	return ticksOn(since, until, r.Step, func(t time.Time) float64 { return xOf(t, since, until) })
}

// ticksOn are ticks every step, placed by x: a chart with an axis of its own (the pool chart's)
// marks the wall clock the same way.
func ticksOn(since, until time.Time, step time.Duration, x func(time.Time) float64) []tick {
	var out []tick
	var last time.Time
	add := func(t time.Time, day bool) {
		if t.Before(since) || t.After(until) || !last.IsZero() && !t.After(last) {
			return
		}
		last = t
		label := localTime(t, layoutClock)
		if day {
			label = localTime(t, layoutDay)
		}
		out = append(out, tick{X: x(t), Label: label})
	}
	y, m, d := since.Local().Date()
	days := max(1, int(step/(24*time.Hour)))
	minutes := int(step / time.Minute)
	sameClock := func(a, b time.Time) bool {
		return a.Local().Hour() == b.Local().Hour() && a.Local().Minute() == b.Local().Minute()
	}
	for day := 0; ; day += days {
		midnight := time.Date(y, m, d+day, 0, 0, 0, 0, time.Local)
		if midnight.After(until) {
			break
		}
		if step >= 24*time.Hour {
			add(midnight, true)
			continue
		}
		for k := 0; k*minutes < 24*60; k++ {
			h, mi := k*minutes/60, k*minutes%60
			t := time.Date(y, m, d+day, h, mi, 0, 0, time.Local)
			if t.Local().Hour() != h || t.Local().Minute() != mi {
				continue // skipped by the change: time.Date moved it to an hour that has its own mark
			}
			at := []time.Time{t}
			if e := t.Add(-time.Hour); sameClock(e, t) {
				at = []time.Time{e, t}
			} else if l := t.Add(time.Hour); sameClock(l, t) {
				at = []time.Time{t, l}
			}
			if step > time.Hour {
				at = at[:1]
			}
			for _, x := range at {
				add(x, k == 0)
			}
		}
	}
	return out
}

type point struct {
	at  time.Time
	pct float64
}

// stretches cuts a series at every gap longer than chartGap.
func stretches(pts []point) [][]point {
	var out [][]point
	start := 0
	for i := 1; i <= len(pts); i++ {
		if i == len(pts) || pts[i].at.Sub(pts[i-1].at) > chartGap {
			out = append(out, pts[start:i])
			start = i
		}
	}
	return out
}

// downsample keeps, of each of buckets equal slices of [since, until], the lowest and the highest
// sample in time order, plus the stretch's first and last, so a reset's drop and the newest value
// survive. A stretch that already fits is returned as it is.
func downsample(pts []point, since, until time.Time, buckets int) []point {
	if len(pts) <= 2*buckets {
		return pts
	}
	span := float64(until.Sub(since))
	bucket := func(t time.Time) int {
		return min(max(int(float64(t.Sub(since))/span*float64(buckets)), 0), buckets-1)
	}
	keep := make([]bool, len(pts))
	keep[0], keep[len(pts)-1] = true, true
	for i := 0; i < len(pts); {
		b, lo, hi := bucket(pts[i].at), i, i
		j := i
		for ; j < len(pts) && bucket(pts[j].at) == b; j++ {
			if pts[j].pct < pts[lo].pct {
				lo = j
			}
			if pts[j].pct > pts[hi].pct {
				hi = j
			}
		}
		keep[lo], keep[hi] = true, true
		i = j
	}
	var out []point
	for i, k := range keep {
		if k {
			out = append(out, pts[i])
		}
	}
	return out
}

// chartGauge is one limit to chart, with the window it measures. length is 0 when it is unknown (a
// Codex per-model limit that names none); gating windows are the ones a reserve holds back.
type chartGauge struct {
	Gauge
	length time.Duration
	gating bool
}

// chartedGauges are the account's limits the charts selection shows, each with its window length as
// gatingWindows takes it.
func chartedGauges(u *Usage, charted map[string]bool) []chartGauge {
	var out []chartGauge
	add := func(g Gauge, length time.Duration, gating bool) {
		out = append(out, chartGauge{g, newWindow(&g, length).length, gating})
	}
	if charted["session"] && u.Session.Live() {
		add(u.Session, sessionLength, true)
	}
	if charted["weekly"] && u.Weekly.Live() {
		add(u.Weekly, weekLength, true)
	}
	if charted["model"] {
		if u.Scoped != nil {
			add(*u.Scoped, weekLength, true)
		}
		for _, e := range u.Extra {
			add(e, 0, false)
		}
	}
	return out
}

// schedule is the line a window spent evenly up to budget would have drawn: 0 at its start (reset
// minus length), budget at its reset, clipped to [since, asOf]. nil without a reset after asOf or a
// known length.
func schedule(g Gauge, length time.Duration, budget float64, since, asOf time.Time) *segment {
	if g.ResetsAt == nil || length <= 0 || !g.ResetsAt.After(asOf) {
		return nil
	}
	start := g.ResetsAt.Add(-length)
	from := start
	if from.Before(since) {
		from = since
	}
	if !asOf.After(from) {
		return nil
	}
	at := func(t time.Time) float64 { return budget * float64(t.Sub(start)) / float64(length) }
	return &segment{xOf(from, since, asOf), yOf(at(from)), xOf(asOf, since, asOf), yOf(at(asOf))}
}

// paceOf words a window's pace (pace.go): below 1 it has used more than its schedule, above 1 less,
// and at or under 0 its budget is spent. Neither is a warning by itself (the usage level carries
// the colours), so the words say which side of the schedule it is on and nothing more.
func paceOf(p float64) paceNote {
	format := "pace %.1f"
	if p >= 10 {
		format = "pace %.0f"
	}
	switch {
	case p <= 0:
		return paceNote{Word: "budget spent"}
	case p < 0.95:
		return paceNote{Text: fmt.Sprintf(format, p), Word: "over schedule"}
	case p <= 1.05:
		return paceNote{Text: fmt.Sprintf(format, p), Word: "on schedule"}
	}
	return paceNote{Text: fmt.Sprintf(format, p), Word: "under schedule"}
}

// fragmentID is a stable element id for the thing named by keys, without the keys themselves (an
// email or a uuid) in the page's ids.
func fragmentID(prefix string, keys ...string) string {
	h := fnv.New32a()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write([]byte{0})
	}
	return fmt.Sprintf("%s-%08x", prefix, h.Sum32())
}

// polyline is a stretch's points in plot coordinates. A lone sample is repeated, since a line of one
// point draws nothing and a zero-length one with round caps draws a dot.
func polyline(pts []point, since, asOf time.Time) string {
	if len(pts) == 1 {
		pts = []point{pts[0], pts[0]}
	}
	var b strings.Builder
	for i, p := range pts {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%.2f,%.2f", xOf(p.at, since, asOf), yOf(p.pct))
	}
	return b.String()
}

// seriesSet is the history in a chart's range as the charts read it: per account (its vault key)
// and gauge label, the samples in time order.
type seriesSet map[string]map[string][]point

// seriesOf sorts the samples taken in [since, asOf] into series. Samples after asOf (a CLI poll
// since the monitor's) wait for the next poll.
func seriesOf(samples []sample, since, asOf time.Time) seriesSet {
	out := seriesSet{}
	for _, s := range samples {
		if s.At.Before(since) || s.At.After(asOf) {
			continue
		}
		if out[s.Account] == nil {
			out[s.Account] = map[string][]point{}
		}
		for label, pct := range s.Gauges {
			out[s.Account][label] = append(out[s.Account][label], point{s.At, pct})
		}
	}
	for _, byLabel := range out {
		for _, pts := range byLabel {
			slices.SortStableFunc(pts, func(x, y point) int { return x.at.Compare(y.at) })
		}
	}
	return out
}

// buildCharts makes one chart per account and charted gauge that has history in the range ending at
// asOf.
func buildCharts(state panelState, samples []sample, charted map[string]bool, r chartRange, asOf time.Time, server bool) []chartRow {
	return drawCharts(state, seriesOf(samples, asOf.Add(-r.Span), asOf), charted, r, asOf, server)
}

// drawCharts draws the charts of buildCharts from the range's series.
//
// server says the monitor is vibemon serve's: a window is judged against the budget of the pool the
// account is in where the charts are shown (poolPick), so the schedule, the pace and the line where
// the pool stops are that pool's.
func drawCharts(state panelState, series seriesSet, charted map[string]bool, r chartRange, asOf time.Time, server bool) []chartRow {
	since := asOf.Add(-r.Span)
	marks := ticks(since, asOf, r)
	var out []chartRow
	for _, a := range state.Accounts {
		if a.Usage == nil {
			continue
		}
		row := chartRow{Email: a.Email, Kind: a.Kind}
		for _, g := range chartedGauges(a.Usage, charted) {
			pts := series[a.UUID][g.Label]
			if len(pts) == 0 {
				continue
			}
			c := chart{ID: fragmentID("chart", a.UUID, g.Label), Title: g.Label, Class: g.Class(), Percent: g.Percent,
				Ticks: marks, Since: since.UnixMilli(), AsOf: asOf.UnixMilli()}
			if g.Label == "Session" {
				c.Title = "5h window"
			}
			if g.ResetsAt != nil && g.ResetsAt.After(asOf) {
				c.ResetsAt = g.ResetsAt
			}
			for _, run := range stretches(pts) {
				c.Lines = append(c.Lines, polyline(downsample(run, since, asOf, chartBuckets), since, asOf))
			}
			last := pts[len(pts)-1]
			c.EndX, c.EndY = xOf(last.at, since, asOf), yOf(last.pct)
			// Codex's per-model limits (Extra) never gate, so no pool stops at them.
			// Codex's per-model limits (Extra) never gate, so no pool stops at them and nothing is kept.
			ceiling, k := 100.0, keep{}
			if g.gating {
				ceiling, k = poolPick(a.Kind, server).Ceiling, a.keep()
			}
			budgetPct, budgetEnd := budget(ceiling, k.of(&g.Gauge, asOf)), budget(ceiling, k.of(&g.Gauge, asOf))
			if g.ResetsAt != nil && g.ResetsAt.After(asOf) {
				budgetEnd = budget(ceiling, k.of(&g.Gauge, g.ResetsAt.Add(-time.Nanosecond)))
			}
			if k.reserve > 0 {
				drawKeep(&c, k, &g.Gauge, since, asOf)
			}
			// The ceiling, not the reserve, sets the budget: a plain line where the pool stops.
			if budgetPct < 100-c.Reserve {
				c.Stop, c.StopY = budgetPct, yOf(budgetPct)
				c.StopLabelY = clearBaseline(c.StopY-4, c.lines())
			}
			if c.Schedule = schedule(g.Gauge, g.length, budgetEnd, since, asOf); c.Schedule != nil {
				c.Pace = paceOf(window{&g.Gauge, g.length}.pace(budgetPct, asOf))
			}
			row.Charts = append(row.Charts, c)
		}
		if len(row.Charts) > 0 {
			out = append(out, row)
		}
	}
	return out
}

// drawKeep draws what k keeps of window g across [since, asOf]: whole up to the moment the window
// reached the reserve, running down from there.
func drawKeep(c *chart, k keep, g *Gauge, since, asOf time.Time) {
	at := []time.Time{since}
	entered, running := k.entered[g.Label]
	running = running && k.floor < k.reserve && k.of(g, asOf) < k.reserve
	if running && entered.After(since) && entered.Before(asOf) {
		at = append(at, entered)
	}
	at = append(at, asOf)
	points := make([]string, 0, len(at))
	for _, t := range at {
		points = append(points, fmt.Sprintf("%.2f,%.2f", xOf(t, since, asOf), yOf(100-k.of(g, t))))
	}
	c.KeepLine = strings.Join(points, " ")
	c.KeptArea = fmt.Sprintf("%s %.2f,%.2f %.2f,%.2f", c.KeepLine, plotX1, plotY0, plotX0, plotY0)
	c.Reserve, c.KeepY = k.of(g, asOf), yOf(100-k.of(g, since))
	if running {
		c.RunsDown, c.RunsDownTo = true, k.floor
	}
	// The label sits in the kept band's top-left corner, clear of the line, or under the line when
	// the band is too thin for a line of text with room around it.
	c.KeepLabelY = plotY0 + 12
	if c.KeepY-plotY0 < 16 {
		c.KeepLabelY = c.KeepY + 13
	}
}

// chartTime is the moment the charts are drawn as of: the last poll, so they do not change between
// polls. Before the first poll there is nothing to chart anyway.
func chartTime(state panelState, now time.Time) time.Time {
	if state.UpdatedAt.IsZero() {
		return now
	}
	return state.UpdatedAt
}

// The charts read up to 14 days of history; a proxy event re-renders the page several times a
// second. The range's series are read again only when the history or the poll changed, the charts
// drawn again only when also the selection or the accounts' numbers did.
var chartCache struct {
	sync.Mutex
	historyKey string
	series     seriesSet
	key        string
	rows       []chartRow
}

// chartHistory is the cached series of the range ending at the last poll, and that moment; the
// caller holds chartCache. A read that fails is not cached and answers the error.
func chartHistory(ctx context.Context, state panelState, r chartRange, now time.Time) (seriesSet, time.Time, string, error) {
	asOf := chartTime(state, now)
	key := fmt.Sprintf("%s|%d|%s|%d|", historyPath(), asOf.UnixNano(), r.ID, historyVersion.Load())
	if info, err := os.Stat(historyPath()); err == nil {
		key += fmt.Sprintf("%d|%d|", info.Size(), info.ModTime().UnixNano())
	}
	if chartCache.historyKey != key {
		history, err := historySince(ctx, asOf.Add(-r.Span))
		if err != nil {
			return nil, asOf, "", err
		}
		chartCache.series, chartCache.historyKey = seriesOf(history, asOf.Add(-r.Span), asOf), key
	}
	return chartCache.series, asOf, key, nil
}

// cachedCharts reads the history on ctx; a read that fails is not cached and answers the error.
func cachedCharts(ctx context.Context, state panelState, charted []string, r chartRange, now time.Time, server bool) ([]chartRow, error) {
	chartCache.Lock()
	defer chartCache.Unlock()
	series, asOf, historyKey, err := chartHistory(ctx, state, r, now)
	if err != nil {
		return nil, err
	}
	accounts, _ := json.Marshal(state.Accounts)
	key := fmt.Sprintf("%s|%v|%v|%s", historyKey, charted, server, accounts)
	if chartCache.key != key {
		chartCache.rows = drawCharts(state, series, setOf(charted), r, asOf, server)
		chartCache.key = key
	}
	return chartCache.rows, nil
}
