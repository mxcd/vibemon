package core

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// prefsPath is a plain file rather than a keychain item: none of this is secret, and a corrupt or
// missing prefs file must never be able to take the credential handling down with it.
func prefsPath() (string, error) {
	return filepath.Join(stateDir(), "prefs.json"), nil
}

// stateDir holds prefs, the fleet ledger and lock files. VIBEMON_STATE overrides it so tests and
// throwaway experiments never touch the real one.
func stateDir() string {
	if d := os.Getenv("VIBEMON_STATE"); d != "" {
		return d
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = filepath.Join(os.Getenv("HOME"), "Library", "Application Support")
	}
	return filepath.Join(dir, "vibemon")
}

// projectPolicy pins a directory tree to an ordered list of accounts. exec walks the list and
// takes the first one with headroom, so order is priority, not a pool to spread across.
type projectPolicy struct {
	Path     string   `json:"path"`
	Accounts []string `json:"accounts"` // vault keys (account UUIDs, or the email for token-only entries), and autoSlot
}

type prefs struct {
	Density    density         `json:"density"`
	AutoSwitch bool            `json:"autoSwitch"`
	Order      []string        `json:"order,omitempty"`      // default priority for Claude accounts, may hold autoSlot
	CodexOrder []string        `json:"codexOrder,omitempty"` // the same, for ChatGPT (Codex) accounts
	Projects   []projectPolicy `json:"projects,omitempty"`
	// Reserve is, by vault key, the percent of every gating window the pool leaves to others (the
	// phone, coworkers): it never takes the account past 100 minus that. Their usage counts as used,
	// so the pool's share shrinks when they draw on it and grows when they do not.
	Reserve map[string]float64 `json:"reserve,omitempty"`
	// ReserveMin is, by vault key, what an account's reserve runs down to by a window's reset once
	// that window's usage has reached the reserve (keep); without an entry the reserve stays whole.
	ReserveMin map[string]float64 `json:"reserveMin,omitempty"`
	Web        webPrefs           `json:"web"` // the dashboard's column and chart selection
}

// maxReserve leaves the pool at least a tenth of every account it lists.
const maxReserve = 90

// reserve is the percent the account keeps back, 0 when none is set.
func (p prefs) reserve(key string) float64 {
	return min(max(p.Reserve[key], 0), maxReserve)
}

// reserveMin is what the account's reserve runs down to, never above the reserve: the reserve itself
// (no rundown) when none is set.
func (p prefs) reserveMin(key string) float64 {
	r := p.reserve(key)
	if floor, ok := p.ReserveMin[key]; ok {
		return min(max(floor, 0), r)
	}
	return r
}

// keepOf is what the account under key keeps back of its windows: its reserve, run down from the
// moments st noted its running windows reached it.
func (p prefs) keepOf(st *fleetState, key string, u *Usage) keep {
	return keep{reserve: p.reserve(key), floor: p.reserveMin(key), entered: st.enteredReserve(key, u)}
}

// setReserve keeps pct of the account under key back from the pool; 0 removes the entry, and its
// minimum with it. Entries of accounts that are not in the vault go.
func (p *prefs) setReserve(v Vault, key string, pct float64) error {
	if !(pct >= 0 && pct <= maxReserve) {
		return fmt.Errorf("a reserve is 0 to %d percent, not %g", maxReserve, pct)
	}
	next := map[string]float64{}
	for k, r := range p.Reserve {
		if _, ok := v[k]; ok && k != key {
			next[k] = r
		}
	}
	if _, ok := v[key]; ok && pct > 0 {
		next[key] = pct
	}
	p.Reserve = next
	p.pruneReserveMin()
	return nil
}

// setReserveMin lets the account's reserve run down to floor once a window's usage has reached it;
// a floor at or over the reserve keeps the reserve whole and removes the entry.
func (p *prefs) setReserveMin(key string, floor float64) error {
	if !(floor >= 0 && floor <= maxReserve) {
		return fmt.Errorf("a reserve's minimum is 0 to %d percent, not %g", maxReserve, floor)
	}
	if p.ReserveMin == nil {
		p.ReserveMin = map[string]float64{}
	}
	p.ReserveMin[key] = floor
	p.pruneReserveMin()
	return nil
}

// pruneReserveMin drops the minimums of accounts without a reserve and the ones that keep it whole.
func (p *prefs) pruneReserveMin() {
	for k, floor := range p.ReserveMin {
		if floor >= p.reserve(k) {
			delete(p.ReserveMin, k)
		}
	}
	if len(p.ReserveMin) == 0 {
		p.ReserveMin = nil
	}
}

// setReserves replaces every reserve with in, each checked as setReserve checks it.
func (p *prefs) setReserves(v Vault, in map[string]float64) error {
	p.Reserve = nil
	for key, pct := range in {
		if err := p.setReserve(v, key, pct); err != nil {
			return err
		}
	}
	return nil
}

// webPrefs is what the dashboard's column picker saves. Configured is false until the page has
// saved once: before that an empty list means "the defaults", after it means "nothing".
type webPrefs struct {
	Configured bool     `json:"configured,omitempty"`
	Columns    []string `json:"columns,omitempty"`
	Charts     []string `json:"charts,omitempty"`
	Range      string   `json:"range,omitempty"`
}

func loadPrefs() prefs {
	p := prefs{Density: densityExtended}
	path, err := prefsPath()
	if err != nil {
		return p
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return p
	}
	var stored prefs
	if json.Unmarshal(raw, &stored) != nil {
		return p
	}
	switch stored.Density {
	case densityCondensed, densityExtended, densityFull:
		p.Density = stored.Density
	}
	p.AutoSwitch = stored.AutoSwitch
	p.Order = stored.Order
	p.CodexOrder = stored.CodexOrder
	p.Projects = stored.Projects
	p.Reserve = stored.Reserve
	p.ReserveMin = stored.ReserveMin
	p.Web = stored.Web
	return p
}

func savePrefs(p prefs) error {
	path, err := prefsPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	// exec reads this file while the settings page may be saving it; a half-written file would
	// load as "no policy" and run under any account.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// updatePrefs applies change to prefs.json under an exclusive lock, so writers in different processes
// (the CLI, the settings window, a tray toggle) cannot lose each other's changes. When change fails
// nothing is written. Every writer goes through here and sets only what it owns.
func updatePrefs(change func(*prefs) error) error {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return err
	}
	release, err := exclusiveLock(filepath.Join(stateDir(), "prefs.lock"))
	if err != nil {
		return err
	}
	defer release()
	p := loadPrefs()
	if err := change(&p); err != nil {
		return err
	}
	return savePrefs(p)
}

// policy is what the settings window saves.
type policy struct {
	Order      []string           `json:"order"`
	CodexOrder []string           `json:"codexOrder"`
	Projects   []projectPolicy    `json:"projects"`
	Reserve    map[string]float64 `json:"reserve"`
}

// savePolicy stores in, its reserves checked against the vault as it is now. Without a vault to check
// them against nothing is saved: pruning against a failed read would drop every reserve.
func savePolicy(in policy) (prefs, error) {
	v, err := vaultLoader()
	if err != nil {
		return prefs{}, fmt.Errorf("the vault could not be read, so the reserves cannot be checked: %w", err)
	}
	var saved prefs
	err = updatePrefs(func(p *prefs) error {
		p.Order, p.CodexOrder, p.Projects = in.Order, in.CodexOrder, in.Projects
		if err := p.setReserves(v, in.Reserve); err != nil {
			return err
		}
		saved = *p
		return nil
	})
	return saved, err
}

// migrateAccountKey follows a vault re-key (a token-only stub captured as a real login) through
// every place the old key is referenced, so project policies, reserves and benches survive the
// capture.
func migrateAccountKey(old, next string) {
	if old == next {
		return
	}
	swap := func(list []string) {
		for i, k := range list {
			if k == old {
				list[i] = next
			}
		}
	}
	_ = updatePrefs(func(p *prefs) error {
		swap(p.Order)
		swap(p.CodexOrder)
		for i := range p.Projects {
			swap(p.Projects[i].Accounts)
		}
		if r, ok := p.Reserve[old]; ok {
			p.Reserve[next] = r
			delete(p.Reserve, old)
		}
		if floor, ok := p.ReserveMin[old]; ok {
			p.ReserveMin[next] = floor
			delete(p.ReserveMin, old)
		}
		return nil
	})
	_, _ = updateFleet(func(st *fleetState) {
		if u, ok := st.Usage[old]; ok {
			st.Usage[next] = u
			delete(st.Usage, old)
		}
		if b, ok := st.Bench[old]; ok {
			st.Bench[next] = b
			delete(st.Bench, old)
		}
		if e, ok := st.InReserve[old]; ok {
			st.InReserve[next] = e
			delete(st.InReserve, old)
		}
		for i := range st.Turns {
			if st.Turns[i].Account == old {
				st.Turns[i].Account = next
			}
		}
	})
}

// projectFor picks the policy whose path is the longest prefix of dir, so a git worktree under a
// project directory inherits the project's accounts. Returns nil when nothing matches.
func (p prefs) projectFor(dir string) *projectPolicy {
	dir = cleanPath(dir)
	var best *projectPolicy
	for i := range p.Projects {
		root := cleanPath(p.Projects[i].Path)
		if root == "" {
			continue
		}
		if dir == root || strings.HasPrefix(dir, root+string(filepath.Separator)) {
			if best == nil || len(root) > len(cleanPath(best.Path)) {
				best = &p.Projects[i]
			}
		}
	}
	return best
}

func cleanPath(p string) string {
	if strings.HasPrefix(p, "~/") || p == "~" {
		p = filepath.Join(os.Getenv("HOME"), strings.TrimPrefix(p, "~"))
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return filepath.Clean(p)
}

// accountOrder is the priority list exec uses for dir and kind: the project's entries of that kind,
// else the global order of that kind, else the auto slot alone, every stored account of that kind
// balanced (orderSource). cands, every account of kind judged by rank, and current, the account in
// use, place the auto slot's accounts (rankAccounts).
func (p prefs) accountOrder(v Vault, dir, kind string, cands map[string]candidate, current string) (keys []string, project *projectPolicy) {
	listed, project := p.orderSource(v, dir, kind)
	return rankAccounts(listed, keysOfKind(v, kind), cands, current), project
}

// orderSource is the list that applies to dir and kind, without duplicates and accounts that have
// left the vault. An explicit list whose entries have all left yields nothing: a policy that names
// accounts must never widen to "anyone" behind the user's back, unless it says so with the auto
// slot. A list that names none of the requested kind was written before that kind existed and
// excludes nothing, so the next source down applies.
func (p prefs) orderSource(v Vault, dir, kind string) (listed []string, project *projectPolicy) {
	if kind == "" {
		kind = kindClaude
	}
	project = p.projectFor(dir)
	global := p.Order
	if kind == kindCodex {
		global = p.CodexOrder
	}
	src := ofKind(global, kind)
	if project != nil {
		fromProject := ofKind(project.Accounts, kind)
		if kind == kindCodex {
			// A project list is one list for both kinds, and the settings page offers its slot for the
			// Claude accounts: a ChatGPT account is in it by name only.
			fromProject = slices.DeleteFunc(fromProject, func(k string) bool { return k == autoSlot })
		}
		if len(fromProject) > 0 {
			src = fromProject
		}
	}
	if len(src) == 0 {
		src = []string{autoSlot}
	}
	seen := map[string]bool{}
	for _, k := range src {
		if a, ok := v[k]; !seen[k] && (k == autoSlot || ok && a.kind() == kind) {
			listed, seen[k] = append(listed, k), true
		}
	}
	return listed, project
}

// keysOfKind is every stored account of kind, by email.
func keysOfKind(v Vault, kind string) []string {
	var keys []string
	for _, a := range v.sorted() {
		if a.kind() == kind {
			keys = append(keys, a.UUID)
		}
	}
	return keys
}

// autoSlot is the one entry of an order that names no account. It stands for every account of the
// list's kind that the list does not name, balanced by pace, and a newly added account lands in it by
// itself. An empty order is the slot alone.
const autoSlot = "auto"

// rankAccounts expands a priority list into the accounts to try, in order. A list without the auto
// slot is that list. With it, the accounts listed before the slot come first and those after it
// last, as reserves, and the slot holds every one of all that the list does not name.
//
// The slot sorts by pace (standingOf), highest first: the account furthest behind its schedule, whose
// quota is closest to being lost at a reset, goes first, and drops back as it is used, so every
// account ends near its budget at the reset of the window that binds it. Ties (accounts without
// numbers, or with every window fresh) go by the sooner reset of that window, then by key. The
// ranking moves with every request; current, the account in use, keeps its place against small
// moves (stayPut). cands holds every account of all.
func rankAccounts(order, all []string, cands map[string]candidate, current string) []string {
	slot := slices.Index(order, autoSlot)
	if slot < 0 {
		return order
	}
	named := map[string]bool{}
	for _, k := range order {
		named[k] = true
	}
	var pool []string
	for _, k := range all {
		if !named[k] {
			pool = append(pool, k)
		}
	}
	slices.SortFunc(pool, func(a, b string) int {
		ca, cb := cands[a], cands[b]
		if c := cmp.Compare(cb.Pace, ca.Pace); c != 0 {
			return c
		}
		if c := ca.Reset.Compare(cb.Reset); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	return slices.Concat(order[:slot], stayPut(pool, cands, current), order[slot+1:])
}

const (
	// switchMargin is how many times its pace another account needs before the one in use gives way.
	switchMargin = 1.25
	// minSwitchHeadroom is the fewest points a switch target must have left on every gating window:
	// one with less would be spent again before the switch had paid for the prompt caches it costs.
	minSwitchHeadroom = 2
)

// stayPut keeps current, the account in use, first in the pool while it is runnable: every move costs
// the conversations on that account their prompt cache, so the pool must not follow each percent. Only an account whose pace beats current's by more than switchMargin, with at least
// minSwitchHeadroom points left, goes ahead of it; the rest keep their order behind it. When current
// is not runnable, the pool is taken as it is.
func stayPut(pool []string, cands map[string]candidate, current string) []string {
	cur, ok := cands[current]
	if !ok || cur.Reason != "" || !slices.Contains(pool, current) {
		return pool
	}
	var ahead, behind []string
	for _, k := range pool {
		switch c := cands[k]; {
		case k == current:
		case c.Pace > cur.Pace*switchMargin && c.Headroom >= minSwitchHeadroom:
			ahead = append(ahead, k)
		default:
			behind = append(behind, k)
		}
	}
	return slices.Concat(ahead, []string{current}, behind)
}

// ofKind keeps the entries of one kind, and the auto slot, which takes the kind of the order it is in.
func ofKind(keys []string, kind string) []string {
	var out []string
	for _, k := range keys {
		if k == autoSlot || keyKind(k) == kind {
			out = append(out, k)
		}
	}
	return out
}
