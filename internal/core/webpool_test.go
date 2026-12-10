package core

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func poolsByID(pools []poolChart) map[string]poolChart {
	out := map[string]poolChart{}
	for _, p := range pools {
		out[p.Kind+"/"+p.Window] = p
	}
	return out
}

func everyone(string) bool { return true }

// The fixture's Claude pool is a (Ultra, weight 20) and b (Pro, weight 1); the Codex pool is c alone,
// whose pool stops at exec's ceiling of 90.
func TestDrawPoolsWeighsAccountsByPlan(t *testing.T) {
	m := webFixture(t)
	now := m.state.UpdatedAt
	pools := poolsByID(drawPools(m.state, seriesSet{}, everyone, rangeOf("24h"), now, false))
	// c's 5 h window is not running, so the Codex pool has no 5 h chart.
	if len(pools) != 4 {
		t.Fatalf("want Claude weekly, Fable and 5h, Codex weekly, got %v", keys(pools))
	}
	week := pools["claude/weekly"]
	// a has 37 of its week left and counts 20, b 18 and counts 1: (37*20 + 18) / 21.
	if week.Available != 36.1 || week.Budget != 100 || len(week.Bands) != 2 || week.Bands[0].Weight != 20 || week.Bands[1].Weight != 1 {
		t.Errorf("weekly pool: available %v, budget %v, bands %+v", week.Available, week.Budget, week.Bands)
	}
	if week.Until-week.AsOf != weekLength.Milliseconds() || week.AsOf-week.Since != 24*time.Hour.Milliseconds() || week.NowX <= poolX0 {
		t.Errorf("the axis runs from the range behind the poll to a week ahead: %+v", week)
	}
	// Both weeks reset in three days and give back what they used, weighted.
	if len(week.Resets) != 2 || !week.Resets[0].Ahead || week.Resets[0].Frees+week.Resets[1].Frees != round1(63*20.0/21)+round1(82/21.0) {
		t.Errorf("resets ahead: %+v", week.Resets)
	}
	// The 5 h window and Fable draw on the week: a's 5 h has 54 left but its week 37; b has no 5 h
	// window running, so its week alone limits it.
	if s := pools["claude/session"]; s.Available != week.Available || s.Title != "5h window" {
		t.Errorf("5h pool must be capped by the week: %v, want %v", s.Available, week.Available)
	}
	if f := pools["claude/model"]; f.Title != "Fable" || f.Available != round1((3*20.0+18)/21) {
		t.Errorf("Fable pool: %+v", f.Available)
	}
	if c := pools["codex/weekly"]; c.Budget != defaultCeiling || c.Available != defaultCeiling-8 || !strings.HasPrefix(c.BudgetLine, fmt.Sprintf("%.1f,%.1f ", poolX0, poolY1-0.9*(poolY1-poolY0))) {
		t.Errorf("Codex pool stops at the ceiling: budget %v along %.40s, available %v", c.Budget, c.BudgetLine, c.Available)
	}
	for id, p := range pools {
		for _, b := range p.Bands {
			if n := strings.Count(b.Points, " ") + 1; n < 2*poolSteps {
				t.Errorf("%s: band of %s has %d points", id, b.Email, n)
			}
		}
		if len(p.Columns) != poolColumns+1 || len(p.Columns[0].Values) != len(p.Bands) {
			t.Errorf("%s: %d columns", id, len(p.Columns))
		}
	}
}

func keys(m map[string]poolChart) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A reserve lowers the budget the pool counts, a login that needs a new one counts for nothing, and
// a viewer sees the pool of their own accounts only.
func TestDrawPoolsBudgetAndViewer(t *testing.T) {
	m := webFixture(t)
	now := m.state.UpdatedAt
	m.state.Accounts[0].Reserve = 25
	week := poolsByID(drawPools(m.state, seriesSet{}, everyone, rangeOf("24h"), now, false))["claude/weekly"]
	if week.Budget != round1((75*20.0+100)/21) || week.Bands[0].Available != round1(12*20.0/21) {
		t.Errorf("a keeps 25 %%: budget %v, a's band %v", week.Budget, week.Bands[0].Available)
	}
	onlyB := poolsByID(drawPools(m.state, seriesSet{}, func(key string) bool { return key == "b" }, rangeOf("24h"), now, false))
	if len(onlyB) != 1 || len(onlyB["claude/weekly"].Bands) != 1 || onlyB["claude/weekly"].Available != 18 {
		t.Errorf("b's viewer sees b's weekly pool alone: %v", keys(onlyB))
	}
	m.state.Accounts[0].NeedsReauth = true
	if week := poolsByID(drawPools(m.state, seriesSet{}, everyone, rangeOf("24h"), now, false))["claude/weekly"]; len(week.Bands) != 1 {
		t.Errorf("a login that needs a new one is not capacity: %+v", week.Bands)
	}
}

// A reset in the history is marked where the usage fell; the band follows the samples behind the
// poll and the usage now ahead of it.
func TestDrawPoolsMarksResetsSeen(t *testing.T) {
	m := webFixture(t)
	now := m.state.UpdatedAt
	samples := []sample{
		{At: now.Add(-10 * time.Hour), Account: "b", Gauges: map[string]float64{"Weekly": 90}},
		{At: now.Add(-6 * time.Hour), Account: "b", Gauges: map[string]float64{"Weekly": 4}},
		{At: now.Add(-time.Hour), Account: "b", Gauges: map[string]float64{"Weekly": 82}},
	}
	r := rangeOf("24h")
	week := poolsByID(drawPools(m.state, seriesOf(samples, now.Add(-r.Span), now), everyone, r, now, false))["claude/weekly"]
	var seen []poolReset
	for _, reset := range week.Resets {
		if !reset.Ahead {
			seen = append(seen, reset)
		}
	}
	if len(seen) != 1 || !seen[0].At.Equal(now.Add(-6*time.Hour)) || seen[0].Email != "b@x.io" || seen[0].Frees != round1(86/21.0) || seen[0].Window != "Weekly" {
		t.Fatalf("resets seen: %+v", seen)
	}
	// Between the drop and the next sample b had 96 of its week, weighted 1 of 21.
	at := now.Add(-3 * time.Hour)
	var col poolColumn
	for _, c := range week.Columns {
		if time.UnixMilli(c.At).Before(at) {
			col = c
		}
	}
	if col.Values[1] != round1(96/21.0) {
		t.Errorf("b's band 3 h before the poll: %v", col.Values)
	}
}

func TestPlanWeight(t *testing.T) {
	for _, tc := range []struct {
		kind, plan string
		want       float64
	}{{kindClaude, "Ultra", 20}, {kindClaude, "Max", 5}, {kindClaude, "Pro", 1}, {kindClaude, "Team · Premium seat", 1},
		{kindClaude, (&Account{SeatTier: "team_tier_1"}).planLabel(), 10}, {kindCodex, "ChatGPT · pro", 1}} {
		if got := planWeight(tc.kind, tc.plan); got != tc.want {
			t.Errorf("%s %s: %v, want %v", tc.kind, tc.plan, got, tc.want)
		}
	}
}

// The server's rundown shows a viewer the charts and the pool of the accounts they may use only.
func TestServeRundownShowsTheViewersAccounts(t *testing.T) {
	s := quietServe(t)
	state := webFixture(t).state
	s.server.mon.state = state
	s.server.now = func() time.Time { return state.UpdatedAt }
	for _, key := range []string{"a", "b"} {
		if err := recordHistory(map[string]Usage{key: {Weekly: Gauge{Label: "Weekly", Percent: 50}}}, state.UpdatedAt.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	rundown, err := s.Rundown(context.Background(), "24h", []string{"weekly"}, func(key string) bool { return key == "b" })
	if err != nil {
		t.Fatal(err)
	}
	if len(rundown.Rows) != 1 || rundown.Rows[0].AccountKey != "b" {
		t.Errorf("rows: %+v", rundown.Rows)
	}
	for _, pool := range rundown.Pools {
		if len(pool.Bands) != 1 || pool.Bands[0].AccountKey != "b" {
			t.Errorf("%s pool shows %+v", pool.Window, pool.Bands)
		}
	}
	if len(rundown.Pools) == 0 {
		t.Error("b's weekly pool is missing")
	}
}

// While a reserve runs down, the account's chart draws the keep line sloped from the moment the
// window reached it, and the pool's budget rises with it, toward the reset ahead.
func TestChartsDrawTheReserveRunningDown(t *testing.T) {
	m := webFixture(t)
	now := m.state.UpdatedAt
	a := &m.state.Accounts[1] // b: weekly 82 %, resets in 3 days
	entered := now.Add(-12 * time.Hour)
	a.Reserve, a.ReserveMin, a.InReserve = 25, 5, map[string]time.Time{"Weekly": entered}
	samples := []sample{{At: now.Add(-time.Hour), Account: "b", Gauges: map[string]float64{"Weekly": 82}}}
	rows := buildCharts(m.state, samples, setOf([]string{"weekly"}), rangeOf("24h"), now, false)
	var c chart
	for _, row := range rows {
		if row.Email == "b@x.io" {
			c = row.Charts[0]
		}
	}
	want := a.keep().of(&a.Usage.Weekly, now)
	if !c.RunsDown || c.RunsDownTo != 5 || abs(c.Reserve-want) > 0.01 || want >= 25 || strings.Count(c.KeepLine, " ") != 2 || c.KeepY != yOf(75) {
		t.Fatalf("keep line %q, reserve %.2f (want %.2f), runs down %v to %v", c.KeepLine, c.Reserve, want, c.RunsDown, c.RunsDownTo)
	}
	week := poolsByID(drawPools(m.state, seriesSet{}, everyone, rangeOf("24h"), now, false))["claude/weekly"]
	points := strings.Split(week.BudgetLine, " ")
	if points[0] == points[len(points)-1] {
		t.Errorf("the pool's budget must move with b's reserve: %s ... %s", points[0], points[len(points)-1])
	}
	// Ahead of the poll b's headroom grows as its reserve runs down, before any reset.
	var before, later float64
	for _, col := range week.Columns {
		at := time.UnixMilli(col.At)
		if !at.After(now) {
			before = col.Values[1]
		} else if at.Before(now.Add(60 * time.Hour)) {
			later = col.Values[1]
		}
	}
	if later <= before {
		t.Errorf("b's band ahead %.2f, at the poll %.2f", later, before)
	}
}
