package core

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func testVault() Vault {
	return Vault{
		"a":            {UUID: "a", Email: "a@x.io", HeadlessToken: "sk-ant-oat01-a", OAuth: OAuth{AccessToken: "la"}},
		"b":            {UUID: "b", Email: "b@x.io", HeadlessToken: "sk-ant-oat01-b", OAuth: OAuth{AccessToken: "lb"}},
		"c":            {UUID: "c", Email: "c@x.io", HeadlessToken: "sk-ant-oat01-c"},
		"d":            {UUID: "d", Email: "d@x.io", OAuth: OAuth{AccessToken: "ld"}}, // login only, no token
		"codex:x@x.io": {UUID: "codex:x@x.io", Email: "x@x.io", Kind: kindCodex},
		"codex:y@x.io": {UUID: "codex:y@x.io", Email: "y@x.io", Kind: kindCodex},
	}
}

// codexHomes points VIBEMON_CODEX_HOMES at a temp dir and logs the named accounts in there.
func codexHomes(t *testing.T, loggedIn ...string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("VIBEMON_CODEX_HOMES", dir)
	for _, email := range loggedIn {
		home := filepath.Join(dir, email)
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"tokens":{"access_token":"t","account_id":"a"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// The two kinds never mix: a Claude run must not be offered a ChatGPT account and the other way round.
func TestRankPartitionsByKind(t *testing.T) {
	v := testVault()
	codexHomes(t, "x@x.io")
	st := &fleetState{Usage: map[string]Usage{}, Bench: map[string]benchEntry{}}

	run, skip, _ := rank(v, prefs{}, st, pickOptions{Dir: "/x", Kind: kindClaude, Ceiling: 90})
	for _, c := range append(append([]candidate{}, run...), skip...) {
		if c.Account.kind() == kindCodex {
			t.Fatalf("a Claude pick listed a Codex account: %v", c.Account.Email)
		}
	}

	run, skip, _ = rank(v, prefs{}, st, pickOptions{Dir: "/x", Kind: kindCodex, Ceiling: 90})
	if len(run) != 1 || run[0].Account.Email != "x@x.io" {
		t.Fatalf("codex: want [x@x.io] runnable, got %v", emails(run))
	}
	if len(skip) != 1 || !strings.Contains(skip[0].Reason, "not logged in") {
		t.Fatalf("a Codex account without a home login must be skipped, got %+v", skip)
	}

	// A global order written before Codex existed names no Codex key and must exclude nothing.
	run, _, _ = rank(v, prefs{Order: []string{"c", "b", "a"}}, st, pickOptions{Dir: "/x", Kind: kindCodex, Ceiling: 90})
	if len(run) != 1 || run[0].Account.Email != "x@x.io" {
		t.Fatalf("claude-only order must not starve codex picking, got %v", emails(run))
	}
	// One that does name Codex keys fails closed when they are gone.
	run, _, _ = rank(v, prefs{CodexOrder: []string{"codex:gone@x.io"}}, st, pickOptions{Dir: "/x", Kind: kindCodex, Ceiling: 90})
	if len(run) != 0 {
		t.Fatalf("a stale codex order must yield nothing, got %v", emails(run))
	}

	// A bench and spent cached numbers each drop the one runnable account out.
	st.Bench["codex:x@x.io"] = benchEntry{Until: time.Now().Add(time.Hour), Reason: "usage limit"}
	if run, _, _ = rank(v, prefs{}, st, pickOptions{Dir: "/x", Kind: kindCodex, Ceiling: 90}); len(run) != 0 {
		t.Fatalf("a benched codex account must not run, got %v", emails(run))
	}
	st.Bench = map[string]benchEntry{}
	reset := time.Now().Add(4 * 24 * time.Hour)
	st.Usage["codex:x@x.io"] = Usage{Weekly: Gauge{Label: "Weekly", Percent: 100, ResetsAt: &reset}, FetchedAt: time.Now()}
	run, skip, _ = rank(v, prefs{}, st, pickOptions{Dir: "/x", Kind: kindCodex, Ceiling: 90})
	if len(run) != 0 || len(skip) != 2 {
		t.Fatalf("a spent codex account must be skipped, got run %v skip %v", emails(run), emails(skip))
	}
}

func TestRankFollowsProjectOrderAndSkipsSpent(t *testing.T) {
	v := testVault()
	p := prefs{
		Order:    []string{"c", "b", "a"},
		Projects: []projectPolicy{{Path: "/work/proj", Accounts: []string{"a", "b", "c"}}},
	}
	reset := time.Now().Add(2 * time.Hour)
	st := &fleetState{
		Usage: map[string]Usage{
			"a": {Session: Gauge{Percent: 95, ResetsAt: &reset}, Weekly: Gauge{Percent: 50}, FetchedAt: time.Now()},
			"b": {Session: Gauge{Percent: 10}, Weekly: Gauge{Percent: 20},
				Scoped: &Gauge{Label: "Fable", Percent: 99}, FetchedAt: time.Now()},
		},
		Bench: map[string]benchEntry{},
	}

	// Inside the project: a is spent, b runs opus fine, c has no numbers and is assumed fresh.
	run, skip, proj := rank(v, p, st, pickOptions{Dir: "/work/proj/worktrees/x", Model: "opus", Ceiling: 90})
	if proj == nil || proj.Path != "/work/proj" {
		t.Fatalf("project not matched through a subdirectory: %+v", proj)
	}
	if len(run) != 2 || run[0].Account.UUID != "b" || run[1].Account.UUID != "c" {
		t.Fatalf("want [b c], got %v", emails(run))
	}
	if len(skip) != 1 || skip[0].Account.UUID != "a" || skip[0].Until.IsZero() {
		t.Fatalf("a must be skipped with its reset time, got %+v", skip)
	}

	// The scoped Fable window only bites when Fable is the model asked for.
	run, _, _ = rank(v, p, st, pickOptions{Dir: "/work/proj", Model: "fable", Ceiling: 90})
	if len(run) != 1 || run[0].Account.UUID != "c" {
		t.Fatalf("fable: want [c], got %v", emails(run))
	}

	// Outside any project the global order applies, and a login-only account is never runnable.
	run, skip, proj = rank(v, p, st, pickOptions{Dir: "/elsewhere", Model: "opus", Ceiling: 90})
	if proj != nil {
		t.Fatalf("no project expected, got %+v", proj)
	}
	if len(run) != 2 || run[0].Account.UUID != "c" || run[1].Account.UUID != "b" {
		t.Fatalf("global order: want [c b], got %v", emails(run))
	}
	for _, c := range skip {
		if c.Account.UUID == "d" {
			t.Fatal("d has no headless token and must not be listed as skipped-by-order (it is not in the order at all)")
		}
	}

	// A bench from a limit overrides good numbers; --account narrows to one.
	st.Bench["b"] = benchEntry{Until: time.Now().Add(time.Hour), Reason: "session limit"}
	run, _, _ = rank(v, p, st, pickOptions{Dir: "/elsewhere", Model: "opus", Ceiling: 90})
	if len(run) != 1 || run[0].Account.UUID != "c" {
		t.Fatalf("benched b must drop out: got %v", emails(run))
	}
	run, _, _ = rank(v, prefs{}, st, pickOptions{Dir: "/elsewhere", Only: "C@X.IO", Ceiling: 90})
	if len(run) != 1 || run[0].Account.UUID != "c" {
		t.Fatalf("--account: want [c], got %v", emails(run))
	}
	// A forced account outside the project's list is still the one that runs.
	run, _, _ = rank(v, p, st, pickOptions{Dir: "/work/proj", Only: "c@x.io", Ceiling: 90})
	if len(run) != 1 || run[0].Account.UUID != "c" {
		t.Fatalf("--account outside policy: want [c], got %v", emails(run))
	}

	// Cached numbers whose window already reset no longer count, so a recovered account runs even
	// when the monitor has not polled since.
	past := time.Now().Add(-time.Hour)
	st.Usage["a"] = Usage{Session: Gauge{Percent: 95, ResetsAt: &past}, FetchedAt: time.Now().Add(-8 * time.Hour)}
	st.Bench = map[string]benchEntry{}
	run, _, _ = rank(v, p, st, pickOptions{Dir: "/work/proj", Model: "opus", Ceiling: 90})
	if len(run) == 0 || run[0].Account.UUID != "a" {
		t.Fatalf("a's window reset an hour ago, it must run first again: got %v", emails(run))
	}
}

// A policy that names accounts must fail closed when they are gone, never widen to everyone.
func TestAccountOrderFailsClosed(t *testing.T) {
	v := testVault()
	p := prefs{Projects: []projectPolicy{{Path: "/p", Accounts: []string{"gone"}}}}
	keys, proj := p.accountOrder(v, "/p", kindClaude, nil, "")
	if proj == nil || len(keys) != 0 {
		t.Fatalf("want no keys under a stale project policy, got %v", keys)
	}
}

func emails(cs []candidate) []string {
	out := []string{}
	for _, c := range cs {
		out = append(out, c.Account.Email)
	}
	return out
}

// No policy at all is the auto slot alone: every account of the kind, balanced.
func TestAccountOrderEmptyIsTheAutoSlot(t *testing.T) {
	v := testVault()
	cands := map[string]candidate{"c": {standing: standing{Pace: 3}}, "codex:y@x.io": {standing: standing{Pace: 2}}}
	if keys, _ := (prefs{}).accountOrder(v, "/x", kindClaude, cands, ""); strings.Join(keys, " ") != "c a b d" {
		t.Fatalf("an empty Claude order must mean every account by pace, got %v", keys)
	}
	if keys, _ := (prefs{}).accountOrder(v, "/x", kindCodex, cands, ""); strings.Join(keys, " ") != "codex:y@x.io codex:x@x.io" {
		t.Fatalf("an empty Codex order too, got %v", keys)
	}
	keys, _ := prefs{Order: []string{"b", "b", "a"}}.accountOrder(v, "/x", kindClaude, cands, "")
	if len(keys) != 2 || keys[0] != "b" || keys[1] != "a" {
		t.Fatalf("duplicates must collapse, got %v", keys)
	}
}

// weekly is usage whose weekly window is at pct and resets at reset (nil: no window open).
func weekly(pct float64, reset *time.Time) Usage {
	return Usage{Weekly: Gauge{Label: "Weekly", Percent: pct, ResetsAt: reset}, FetchedAt: time.Now()}
}

func TestRankAccountsAutoSlot(t *testing.T) {
	now := time.Date(2026, 10, 31, 18, 0, 0, 0, time.UTC)
	at := func(h int) time.Time { return now.Add(time.Duration(h) * time.Hour) }
	all := []string{"a", "b", "c", "d", "e", "f"}
	cands := map[string]candidate{
		"a": {standing: standing{Pace: 0.6, Reset: at(100)}}, // ahead of its schedule
		"b": {standing: standing{Pace: 1, Reset: farOff}},    // no numbers
		"c": {standing: standing{Pace: 2.5, Reset: at(30)}},  // furthest behind
		"d": {standing: standing{Pace: 1.4, Reset: at(60)}},
		"e": {standing: standing{Pace: 1, Reset: farOff}},   // every window fresh: ties with b, by key
		"f": {standing: standing{Pace: 1.4, Reset: at(40)}}, // ties with d, resets sooner
	}
	cases := []struct {
		name  string
		order []string
		want  string
	}{
		{"no auto slot: the list as it is", []string{"b", "a"}, "b a"},
		{"auto alone: highest pace first", []string{"auto"}, "c f d b e a"},
		{"listed before auto first, after it last", []string{"b", "auto", "a"}, "b c f d e a"},
		{"reserves only", []string{"auto", "c", "a"}, "f d b e c a"},
	}
	for _, tc := range cases {
		if got := strings.Join(rankAccounts(tc.order, all, cands, ""), " "); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// The account in use keeps its place in the pool against small moves: only a pace more than
// switchMargin times its own, on an account with minSwitchHeadroom left, goes ahead of it.
func TestRankAccountsKeepsTheAccountInUse(t *testing.T) {
	all := []string{"a", "b", "c", "d"}
	base := map[string]candidate{
		"a": {standing: standing{Pace: 1.0, Headroom: 30}},
		"b": {standing: standing{Pace: 1.2, Headroom: 50}}, // within the margin
		"c": {standing: standing{Pace: 1.3, Headroom: 1}},  // past it, but nearly spent
		"d": {standing: standing{Pace: 1.6, Headroom: 40}}, // clearly further behind
	}
	cases := []struct {
		name    string
		order   []string
		current string
		change  func(map[string]candidate)
		want    string
	}{
		{"nobody in use: by pace", []string{"auto"}, "", nil, "d c b a"},
		{"moves past the margin", []string{"auto"}, "a", nil, "d a c b"},
		{"stays within it, ahead of a nearly spent one", []string{"auto"}, "a", func(c map[string]candidate) { c["d"] = candidate{standing: standing{Pace: 0.5, Headroom: 40}} }, "a c b d"},
		{"stays when nothing beats it", []string{"auto"}, "a", func(c map[string]candidate) { c["d"] = candidate{standing: standing{Pace: 1.25, Headroom: 40}} }, "a c d b"},
		{"an unusable account in use keeps nothing", []string{"auto"}, "a", func(c map[string]candidate) { c["a"] = candidate{Reason: "benched", standing: c["a"].standing} }, "d c b a"},
		{"named in the list: the list decides", []string{"a", "auto"}, "a", nil, "a d c b"},
	}
	for _, tc := range cases {
		cands := map[string]candidate{}
		for k, c := range base {
			cands[k] = c
		}
		if tc.change != nil {
			tc.change(cands)
		}
		if got := strings.Join(rankAccounts(tc.order, all, cands, tc.current), " "); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// The same through rank, on real numbers: the account in use (the Codex proxy's sticky one) stays
// while another is a little further behind its schedule and gives way once it is clearly so.
func TestRankKeepsTheAccountInUseWithinTheMargin(t *testing.T) {
	v := testVault()
	soon := time.Now().Add(84 * time.Hour) // half the week left
	st := &fleetState{Usage: map[string]Usage{
		"a": weekly(50, &soon), // on schedule: pace 1
		"b": weekly(44, &soon), // pace 1.12
		"d": weekly(70, &soon), // ahead: pace 0.6
	}, Bench: map[string]benchEntry{}}
	o := switchPick
	o.Current = "a"
	pick := func() string {
		run, _, _ := rank(v, prefs{}, st, o)
		return strings.Join(emails(run), " ")
	}
	if got := pick(); got != "a@x.io b@x.io d@x.io" {
		t.Errorf("within the margin: %s", got)
	}
	st.Usage["b"] = weekly(30, &soon) // pace 1.4
	if got := pick(); got != "b@x.io a@x.io d@x.io" {
		t.Errorf("past the margin: %s", got)
	}
	st.Bench["a"] = benchEntry{Until: time.Now().Add(time.Hour), Reason: "5h limit"}
	st.Usage["b"] = weekly(44, &soon)
	if got := pick(); got != "b@x.io d@x.io" {
		t.Errorf("an account in use that is benched holds nothing: %s", got)
	}
}

// An order that balances every account, one shared with coworkers among them under a reserve, and
// keeps the one the Claude app on the phone uses for last; how use, a bench and the reserve move the
// picks through it.
func TestRankAutoSlotThroughThePicks(t *testing.T) {
	now := time.Now()
	soon, later, latest := now.Add(20*time.Hour), now.Add(50*time.Hour), now.Add(90*time.Hour)
	v := Vault{
		"mine":   {UUID: "mine", Email: "mine@x.io", OAuth: OAuth{AccessToken: "l1"}, HeadlessToken: "sk-ant-oat01-1"},
		"other":  {UUID: "other", Email: "other@x.io", OAuth: OAuth{AccessToken: "l2"}, HeadlessToken: "sk-ant-oat01-2"},
		"shared": {UUID: "shared", Email: "shared@x.io", OAuth: OAuth{AccessToken: "l3"}, HeadlessToken: "sk-ant-oat01-3"},
		"app":    {UUID: "app", Email: "app@x.io", OAuth: OAuth{AccessToken: "l4"}, HeadlessToken: "sk-ant-oat01-4"},
		"dead":   {UUID: "dead", Email: "dead@x.io", OAuth: OAuth{AccessToken: "l5"}, NeedsReauth: true},
		"token":  {UUID: "token", Email: "token@x.io", HeadlessToken: "sk-ant-oat01-6"},
	}
	p := prefs{Order: []string{"auto", "app"}, Reserve: map[string]float64{"shared": 30}}
	st := &fleetState{Usage: map[string]Usage{
		"mine": weekly(40, &later), "other": weekly(65, &soon), "shared": weekly(20, &soon),
		"app": weekly(5, &latest), "dead": weekly(0, &soon), "token": weekly(0, &soon),
	}, Bench: map[string]benchEntry{}}

	pick := func(o pickOptions) string {
		run, _, _ := rank(v, p, st, o)
		return strings.Join(emails(run), " ")
	}
	// Paces for the switch pick (budget 100, shared's 70): shared 6.0, other 2.9, mine 2.0. The one
	// needing re-auth and the token-only one never become Claude Code's account.
	if got := pick(switchPick); got != "shared@x.io other@x.io mine@x.io app@x.io" {
		t.Errorf("switch pick: %s", got)
	}
	// exec runs on tokens at its ceiling: the untouched token account closes with the soonest window
	// and leads (8.4), the dead login is no obstacle there.
	if got := pick(pickOptions{Dir: "/x", Ceiling: 90}); got != "token@x.io shared@x.io other@x.io mine@x.io app@x.io" {
		t.Errorf("exec pick: %s", got)
	}
	// A 5h limit benches other until it resets; it rejoins its place in the slot afterwards.
	st.Bench["other"] = benchEntry{Until: now.Add(2 * time.Hour), Reason: "5h limit"}
	if got := pick(switchPick); got != "shared@x.io mine@x.io app@x.io" {
		t.Errorf("with other benched: %s", got)
	}
	st.Bench["other"] = benchEntry{Until: now.Add(-time.Minute)}
	if got := pick(switchPick); got != "shared@x.io other@x.io mine@x.io app@x.io" {
		t.Errorf("after the bench: %s", got)
	}
	// Used up toward its limit, other drops behind mine, and the switch pick drains it to the limit.
	st.Usage["other"] = weekly(95, &soon)
	if got := pick(switchPick); got != "shared@x.io mine@x.io other@x.io app@x.io" {
		t.Errorf("switch pick at 95%%: %s", got)
	}
	st.Usage["other"] = weekly(100, &soon)
	if got := pick(switchPick); got != "shared@x.io mine@x.io app@x.io" {
		t.Errorf("switch pick at 100%%: %s", got)
	}
	// The coworkers use the shared account: its pool share is gone at 70%, the rest is theirs.
	st.Usage["shared"] = weekly(70, &soon)
	if got := pick(switchPick); got != "mine@x.io app@x.io" {
		t.Errorf("shared at its reserve: %s", got)
	}
	// A project list with the slot in it works the same way for exec.
	p.Projects = []projectPolicy{{Path: "/proj", Accounts: []string{"app", "auto"}}}
	if got := pick(pickOptions{Dir: "/proj", Ceiling: 90}); got != "app@x.io token@x.io mine@x.io" {
		t.Errorf("project pick: %s", got)
	}
}

// The Codex order has the slot too, an empty one is the slot, and a project list's slot, which the
// settings page offers for its Claude accounts, never widens what a Codex run may use.
func TestRankCodexAutoSlot(t *testing.T) {
	v := testVault()
	v["codex:z@x.io"] = &Account{UUID: "codex:z@x.io", Email: "z@x.io", Kind: kindCodex}
	codexHomes(t, "x@x.io", "y@x.io", "z@x.io")
	soon := time.Now().Add(24 * time.Hour)
	st := &fleetState{Usage: map[string]Usage{
		"codex:x@x.io": weekly(80, &soon), "codex:y@x.io": weekly(10, &soon), "codex:z@x.io": weekly(40, &soon),
	}, Bench: map[string]benchEntry{}}
	pick := func(p prefs, dir string) string {
		run, _, _ := rank(v, p, st, pickOptions{Dir: dir, Kind: kindCodex, Ceiling: 90})
		return strings.Join(emails(run), " ")
	}
	if got := pick(prefs{}, "/x"); got != "y@x.io z@x.io x@x.io" {
		t.Errorf("empty Codex order: %s", got)
	}
	if got := pick(prefs{CodexOrder: []string{"codex:x@x.io", "auto"}}, "/x"); got != "x@x.io y@x.io z@x.io" {
		t.Errorf("named before the slot: %s", got)
	}
	p := prefs{CodexOrder: []string{"auto"}, Projects: []projectPolicy{
		{Path: "/named", Accounts: []string{"a", "auto", "codex:z@x.io"}},
		{Path: "/claude", Accounts: []string{"a", "auto"}},
	}}
	if got := pick(p, "/named"); got != "z@x.io" {
		t.Errorf("a project naming one Codex account must run on that one alone: %s", got)
	}
	if got := pick(p, "/claude"); got != "y@x.io z@x.io x@x.io" {
		t.Errorf("a project naming no Codex account follows the global Codex order: %s", got)
	}
}

func TestFleetLedgerRoundTripAndPruning(t *testing.T) {
	sandbox(t)
	old := time.Now().Add(-25 * time.Hour)
	st, err := updateFleet(func(st *fleetState) {
		st.Turns = append(st.Turns,
			turn{Account: "a", At: old, Outcome: "ok"},
			turn{Account: "a", At: time.Now(), Outcome: "limit"})
		st.Bench["a"] = benchEntry{Until: time.Now().Add(-time.Minute), Reason: "expired"}
		st.Bench["b"] = benchEntry{Until: time.Now().Add(time.Hour), Reason: "live"}
		st.Usage["a"] = Usage{Session: Gauge{Percent: 42}}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Turns) != 1 || st.turnsLastHour("a") != 1 {
		t.Errorf("day-old turns must be pruned: %+v", st.Turns)
	}
	if _, ok := st.Bench["a"]; ok {
		t.Error("an elapsed bench must be dropped")
	}
	again := readFleet()
	if _, ok := again.benched("b"); !ok {
		t.Error("a live bench must survive the round trip")
	}
	if again.Usage["a"].Session.Percent != 42 {
		t.Error("usage cache did not survive the round trip")
	}
}

func TestLockSerialisesAndReleases(t *testing.T) {
	sandbox(t)
	release, err := acquireLock("session-1")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan struct{})
	go func() {
		r2, err := acquireLock("session-1")
		if err != nil {
			t.Error(err)
		}
		r2()
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("second holder got the lock while the first still held it")
	case <-time.After(150 * time.Millisecond):
	}
	release()
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("second holder never got the lock after release")
	}
	if _, err := os.Stat(filepath.Join(stateDir(), "locks", "session-1")); err != nil {
		t.Error("lock file should persist between holders")
	}
}

// Keys are serve's alone; with Server every account it can send with is usable, and a key the order
// does not name goes behind every subscription account.
func TestRankServerOption(t *testing.T) {
	codexHomes(t, "max@x.io")
	v := Vault{
		"zed@x.io":           {UUID: "zed@x.io", Email: "zed@x.io", HeadlessToken: "sk-ant-oat01-z"},
		"d":                  {UUID: "d", Email: "d@x.io", OAuth: OAuth{AccessToken: "ld"}},
		"r":                  {UUID: "r", Email: "r@x.io", OAuth: OAuth{AccessToken: "lr"}, NeedsReauth: true},
		"key:anthropic-1":    {UUID: "key:anthropic-1", Email: "anthropic-1", APIKey: "sk-ant-api03-k"},
		"codex:max@x.io":     {UUID: "codex:max@x.io", Email: "max@x.io", Kind: kindCodex},
		"codex:key:alpha":    {UUID: "codex:key:alpha", Email: "alpha", Kind: kindCodex, APIKey: "sk-proj-k"},
		"codex:gone@x.io":    {UUID: "codex:gone@x.io", Email: "gone@x.io", Kind: kindCodex},
		"codex:key:benched.": {UUID: "codex:key:benched.", Email: "benched.", Kind: kindCodex, APIKey: "sk-proj-b"},
	}
	st := &fleetState{Usage: map[string]Usage{}, Bench: map[string]benchEntry{
		"codex:key:benched.": {Until: time.Now().Add(time.Hour), Reason: "key rejected: replace with vibemon add-key"},
	}}
	reasons := func(skip []candidate) map[string]string {
		out := map[string]string{}
		for _, c := range skip {
			out[c.Account.UUID] = c.Reason
		}
		return out
	}

	// Without Server: today's ranking, keys skipped with their own reason.
	run, skip, _ := rank(v, prefs{}, st, pickOptions{Dir: "/", Kind: kindClaude, Ceiling: 100})
	if r := reasons(skip)["key:anthropic-1"]; r != "API key: used by vibemon serve only" {
		t.Errorf("claude key without Server: %q", r)
	}
	for _, c := range run {
		if c.Account.APIKey != "" {
			t.Errorf("a key ran without Server: %s", c.Account.Email)
		}
	}
	_, skip, _ = rank(v, prefs{}, st, codexPick)
	if r := reasons(skip)["codex:key:alpha"]; r != "API key: used by vibemon serve only" {
		t.Errorf("codex key without Server: %q", r)
	}

	// With Server: a token alone and a login alone both send; the key goes last though its vault key
	// sorts first; a login that needs a new one and has no token does not.
	server := pickOptions{Dir: "/", Kind: kindClaude, Ceiling: 100, Server: true}
	run, skip, _ = rank(v, prefs{}, st, server)
	if got := emails(run); len(got) != 3 || got[2] != "anthropic-1" {
		t.Errorf("server, claude auto: want the key last of three, got %v", got)
	}
	if r := reasons(skip)["r"]; !strings.Contains(r, "needs a new login") {
		t.Errorf("a dead login without a token: %q", r)
	}
	// A key the order names keeps its place.
	run, _, _ = rank(v, prefs{Order: []string{"key:anthropic-1", autoSlot}}, st, server)
	if got := emails(run); len(got) != 3 || got[0] != "anthropic-1" {
		t.Errorf("a named key keeps its place, got %v", got)
	}

	// Codex, empty order: the login before the key, a home without a login and a benched key skipped.
	server.Kind = kindCodex
	run, skip, _ = rank(v, prefs{}, st, server)
	if got := emails(run); len(got) != 2 || got[0] != "max@x.io" || got[1] != "alpha" {
		t.Errorf("server, codex: want [max@x.io alpha], got %v", got)
	}
	r := reasons(skip)
	if !strings.Contains(r["codex:gone@x.io"], "--auth-stdin") || !strings.HasPrefix(r["codex:key:benched."], "key rejected") {
		t.Errorf("server, codex skips: %v", r)
	}
}

func TestOrderVerb(t *testing.T) {
	sandbox(t)
	codexHomes(t, "max@x.io")
	v := Vault{
		"u-1":             {UUID: "u-1", Email: "a@x.io", OAuth: OAuth{AccessToken: "la"}},
		"key:anthropic-1": {UUID: "key:anthropic-1", Email: "anthropic-1", APIKey: "sk-ant-api03-k"},
		"codex:max@x.io":  {UUID: "codex:max@x.io", Email: "max@x.io", Kind: kindCodex},
		"codex:key:alpha": {UUID: "codex:key:alpha", Email: "alpha", Kind: kindCodex, APIKey: "sk-proj-k"},
	}
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	if err := cmdOrder(nil); err != nil {
		t.Fatalf("printing the order: %v", err)
	}
	if err := cmdOrder([]string{"auto", "anthropic-1"}); err != nil {
		t.Fatal(err)
	}
	if err := cmdOrder([]string{"--kind", "codex", "alpha", "MAX@x.io"}); err != nil {
		t.Fatal(err)
	}
	want := func(order, codexOrder []string) {
		t.Helper()
		p := loadPrefs()
		if !slices.Equal(p.Order, order) || !slices.Equal(p.CodexOrder, codexOrder) {
			t.Errorf("prefs: order %v codexOrder %v, want %v %v", p.Order, p.CodexOrder, order, codexOrder)
		}
	}
	want([]string{autoSlot, "key:anthropic-1"}, []string{"codex:key:alpha", "codex:max@x.io"})

	// Refused, and nothing written: an unknown entry, an account of the other kind, auto for codex.
	for _, args := range [][]string{
		{"a@x.io", "nobody@x.io"},
		{"max@x.io"},
		{"--kind", "codex", "auto"},
		{"auto", "anthropic-1", "auto"},
		{"a@x.io", "A@X.IO"},
		{"anthropic-1", "key:anthropic-1"},
		{"--kind", "gemini"},
		{"--force"},
	} {
		if err := cmdOrder(args); err == nil {
			t.Errorf("order %v must be refused", args)
		}
	}
	want([]string{autoSlot, "key:anthropic-1"}, []string{"codex:key:alpha", "codex:max@x.io"})
}

// The poll notes the first moment a window reached the reserve, once per window; the next window is
// noted afresh, and an entry goes with its window's reset.
func TestNoteReserveEntries(t *testing.T) {
	sandbox(t)
	now := time.Now()
	reset := now.Add(48 * time.Hour)
	week := func(pct float64, reset time.Time) Usage {
		return Usage{Weekly: Gauge{Label: "Weekly", Percent: pct, ResetsAt: &reset}}
	}
	st := fleetState{}
	st.noteReserveEntries("a", week(70, reset), 25, now)
	st.noteReserveEntries("b", week(90, reset), 0, now)
	if len(st.InReserve) != 0 {
		t.Fatalf("under the reserve, or no reserve: nothing to note, got %v", st.InReserve)
	}
	st.noteReserveEntries("a", week(76, reset), 25, now)
	st.noteReserveEntries("a", week(80, reset.Add(300*time.Millisecond)), 25, now.Add(time.Hour))
	u := week(80, reset)
	if got := st.enteredReserve("a", &u); !got["Weekly"].Equal(now) {
		t.Errorf("the first poll at the reserve is the entry, the jitter of a reset does not move it: %v", got)
	}
	next := reset.Add(7 * 24 * time.Hour)
	if u := week(80, next); len(st.enteredReserve("a", &u)) != 0 {
		t.Error("the next window has not reached the reserve yet")
	}
	st.noteReserveEntries("a", week(80, next), 25, reset.Add(time.Hour))
	if u := week(80, next); !st.enteredReserve("a", &u)["Weekly"].Equal(reset.Add(time.Hour)) {
		t.Error("the next window's entry replaces the last one's")
	}
	if _, err := updateFleet(func(f *fleetState) {
		f.InReserve = map[string]map[string]reserveEntry{"a": {"Weekly": {At: now.Add(-2 * time.Hour), Reset: now.Add(-time.Hour)}}}
	}); err != nil {
		t.Fatal(err)
	}
	if st := readFleet(); len(st.InReserve) != 0 {
		t.Errorf("an entry goes with its window's reset: %v", st.InReserve)
	}
}

// rank judges an account under its reserve's rundown: inside the reserve it runs once enough of the
// time to the reset has passed.
func TestRankRunsAnAccountIntoItsRunDownReserve(t *testing.T) {
	sandbox(t)
	v := Vault{"a": {UUID: "a", Email: "a@x.io", HeadlessToken: "sk-ant-oat01-x"}}
	reset := time.Now().Add(5 * time.Hour)
	st := fleetState{Usage: map[string]Usage{"a": {Weekly: Gauge{Label: "Weekly", Percent: 80, ResetsAt: &reset}, FetchedAt: time.Now()}}}
	p := prefs{Reserve: map[string]float64{"a": 25}}
	if runnable, _, _ := rank(v, p, &st, pickOptions{Dir: "/", Ceiling: 100}); len(runnable) != 0 {
		t.Fatal("at 80 % with 25 % kept whole the account is spent")
	}
	st.InReserve = map[string]map[string]reserveEntry{"a": {"Weekly": {At: time.Now().Add(-5 * time.Hour), Reset: reset}}}
	p.ReserveMin = map[string]float64{"a": 5}
	if runnable, _, _ := rank(v, p, &st, pickOptions{Dir: "/", Ceiling: 100}); len(runnable) != 1 {
		t.Error("half way from the entry to the reset the reserve is down to 15 %: the account runs at 80 %")
	}
}
