package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// version is set at build time: just build and the image pass -X main.version=...
var version = "dev"

func main() {
	if len(os.Args) < 2 {
		if err := runApp(); err != nil {
			log.Fatalf("vibemon: %v", err)
		}
		return
	}
	var err error
	switch os.Args[1] {
	case "capture":
		err = cmdCapture()
	case "list":
		err = cmdList()
	case "switch":
		if len(os.Args) < 3 {
			err = fmt.Errorf("usage: vibemon switch <email>")
			break
		}
		err = cmdSwitch(os.Args[2])
	case "remove", "forget":
		if len(os.Args) < 3 {
			err = fmt.Errorf("usage: vibemon remove [--kind claude|codex] <email>")
			break
		}
		err = cmdRemove(os.Args[2:])
	case "usage":
		err = cmdUsage()
	case "add-token":
		if len(os.Args) < 3 {
			err = fmt.Errorf("usage: vibemon add-token <email> [token]   (token on stdin when omitted)")
			break
		}
		err = cmdAddToken(os.Args[2], os.Args[3:])
	case "token":
		if len(os.Args) < 3 {
			err = fmt.Errorf("usage: vibemon token <email>")
			break
		}
		err = cmdToken(os.Args[2])
	case "codex":
		if len(os.Args) < 3 || os.Args[2] != "add" {
			err = fmt.Errorf("usage: vibemon codex add [<email>]")
			break
		}
		err = cmdCodexAdd(os.Args[3:])
	case "reserve":
		err = cmdReserve(os.Args[2:])
	case "pick":
		err = cmdPick(os.Args[2:])
	case "exec":
		os.Exit(cmdExec(os.Args[2:]))
	case "proxy":
		err = serveProxies()
	case "version":
		fmt.Println(version)
	case "help", "-h", "--help":
		usageText()
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func usageText() {
	fmt.Println(`vibemon — Claude Code usage monitor and account switcher

  vibemon                  run the menu bar app; on Linux, its background work in the foreground:
                           both auth proxies, the usage monitor and the dashboard (127.0.0.1:6660)
  vibemon capture         store the account Claude Code is currently logged into
  vibemon list             list stored accounts (* marks the active one)
  vibemon switch <email>   make an account Claude Code's login: sessions off the auth proxy use it
                           from their next start, sessions on it keep their own accounts
  vibemon remove [--kind claude|codex] <email>
                           forget an account (does not log Claude Code or codex out)
  vibemon usage            show usage for every stored account

  vibemon add-token <email> [token]   store a 'claude setup-token' token for headless runs
  vibemon token <email>               print an account's headless token (for scripts)
  vibemon codex add [<email>]         track a ChatGPT account: adopts an existing
                                      ~/.vibemon/codex/<email>, else runs 'codex login' there
  vibemon reserve [<email> <percent> [--kind claude|codex]]
                           list the reserves, or keep a percent of every window of an account
                           for others (the phone, coworkers); exec, the proxies and auto-switch
                           never use it past 100 minus that. 0 removes it
  vibemon pick [--kind claude|codex|all] [--workdir d] [--model m] [--json]
                           show which account exec would use there, and why the others are skipped;
                           pace: how far behind its schedule an account is (1 on it, above behind)
  vibemon exec [flags] [--] [claude args...]
                           run claude under the project's first available account; with -p,
                           resume under the next account when a limit hits (vibemon exec --help)
  vibemon exec --kind codex [flags] [--] codex exec ...
                           the same for a ChatGPT account, under its own CODEX_HOME
  vibemon proxy            run both auth proxies in the foreground (the menu bar app runs them too):
                           with ANTHROPIC_BASE_URL=http://127.0.0.1:6661, each Claude Code
                           session keeps its own account until a usage limit, the account's
                           reserve or 60 minutes of silence moves it; requests without a
                           session id use Claude Code's login;
                           codex -c openai_base_url=http://127.0.0.1:6662/backend-api/codex
                           runs on the pooled ChatGPT accounts, moving on when a limit hits
  vibemon version          print the version of this build`)
}

// serveProxies runs the Claude and the Codex proxy until both have stopped: one whose port is
// taken is reported and the other keeps serving.
func serveProxies() error {
	errs := make(chan error, 2)
	go func() {
		errs <- serveProxy(proxyHooks{moveOn: moveOnLimit}, loadSessionBook(sessionsPath(), time.Now()))
	}()
	go func() { errs <- serveCodexProxy() }()
	fmt.Fprintln(os.Stderr, "vibemon:", <-errs)
	return <-errs
}

func cmdCapture() error {
	a, err := capture()
	if err != nil {
		return err
	}
	fmt.Printf("captured %s (%s, %s)\n", a.Email, a.Plan, a.RateTier)
	return nil
}

func cmdList() error {
	v, err := loadVault()
	if err != nil {
		return err
	}
	if len(v) == 0 {
		fmt.Println("no accounts stored — run `vibemon capture` while Claude Code is logged in")
		return nil
	}
	active := activeUUID(v)
	kind := ""
	for _, a := range v.sorted() {
		marker := " "
		if a.UUID == active {
			marker = "*"
		}
		flag := ""
		if a.NeedsReauth {
			flag = "  [needs re-auth]"
		}
		if a.kind() == kindCodex {
			if !codexLoggedIn(codexHome(a.Email)) {
				flag += "  [not logged in]"
			}
		} else {
			if a.HeadlessToken != "" {
				flag += "  [token]"
			}
			if a.OAuth.AccessToken == "" {
				flag += "  [no login captured]"
			}
		}
		if kind != "" && kind != a.kind() {
			fmt.Println() // a blank line between the two groups
		}
		kind = a.kind()
		fmt.Printf("%s %-34s %-22s %s%s\n", marker, a.Email, a.planLabel(), a.OrgName, flag)
	}
	return nil
}

func cmdRemove(args []string) error {
	kind := ""
	if len(args) > 1 && args[0] == "--kind" {
		kind, args = args[1], args[2:]
	}
	if len(args) == 0 {
		return fmt.Errorf("usage: vibemon remove [--kind claude|codex] <email>")
	}
	unlock := lockVault()
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return err
	}
	target, err := findByEmail(v, kind, args[0])
	if err != nil {
		return err
	}
	wasActive := target.kind() == kindClaude && target.UUID == activeUUID(v)
	isCodex, home := target.kind() == kindCodex, codexHome(target.Email)
	if err := forget(v, target.UUID); err != nil {
		return err
	}
	fmt.Printf("removed %s from vibemon\n", target.Email)
	switch {
	case wasActive:
		fmt.Println("note: Claude Code is still signed in as this account — vibemon just stopped tracking it")
	case isCodex:
		fmt.Printf("note: the login is kept at %s; delete that directory to log the account out\n", home)
	}
	return nil
}

// cmdCodexAdd tracks a ChatGPT account. With an email it adopts an existing home when that home is
// already logged in (both of MaPa's were set up by hand), and only falls back to a browser login
// when there is none. Bare, it logs a new account in and names the home after the email the usage
// endpoint reports, because typing the email is how the wrong one gets registered.
func cmdCodexAdd(args []string) error {
	email := ""
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			return fmt.Errorf("usage: vibemon codex add [<email>]")
		}
		if email != "" {
			return fmt.Errorf("one email at a time")
		}
		email = a
	}
	if email != "" {
		if err := codexEmailOK(email); err != nil {
			return err
		}
	}
	// Where the login is prepared: the account's own home when an email was given, a temporary
	// directory otherwise, because the name only exists once the endpoint has answered. Nothing
	// here holds the vault lock: `codex login` waits for a browser, and the menu bar app takes that
	// same lock on every tick.
	home, temporary := codexHome(email), false
	if email == "" {
		home, temporary = filepath.Join(codexHomesDir(), fmt.Sprintf(".login-%d", os.Getpid())), true
	}
	// A login that never got filed is removed rather than left as an orphan no command can find.
	defer func() {
		if !temporary {
			return
		}
		if codexLoggedIn(home) {
			fmt.Fprintf(os.Stderr, "vibemon: the login in %s was never filed and has been discarded; run `vibemon codex add` again\n", home)
		}
		os.RemoveAll(home)
	}()

	if _, err := fetchCodexUsage(home); err != nil {
		if !errors.Is(err, errNeedsReauth) {
			return err // a throttle or a server fault: try again later, do not log in over it
		}
		if err := os.MkdirAll(home, 0o700); err != nil {
			return err
		}
		linkConfig(home)
		if err := codexLogin(home); err != nil {
			return err
		}
	}

	r, err := fetchCodexUsage(home)
	if err != nil {
		return err
	}
	dest, err := placeCodexHome(home, temporary, r.Email, email)
	if err != nil {
		return err
	}
	if dest != home {
		if err := os.Rename(home, dest); err != nil {
			return err
		}
		fmt.Printf("logged in as %s; its home is %s\n", r.Email, dest)
		home, temporary = dest, false
	}

	unlock := lockVault()
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return err
	}
	a, u, err := registerCodex(v, home)
	if err != nil {
		return err
	}
	fmt.Printf("added %s (%s)  %s  weekly %.0f%% (%s)\n",
		a.Email, a.planLabel(), sessionNote(u.Session), u.Weekly.Percent, until(u.Weekly.ResetsAt))
	cacheUsage(map[string]Usage{a.UUID: u})
	return nil
}

func cmdSwitch(email string) error {
	unlock := lockVault()
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return err
	}
	target, err := findByEmail(v, kindClaude, email)
	if err != nil {
		return err
	}
	if target.UUID == activeUUID(v) {
		recordLogin(target.UUID, true)
		fmt.Printf("%s is already active, now held by hand\n", target.Email)
		return nil
	}
	if n := claudeSessionsRunning(); n > 0 {
		fmt.Printf("warning: %d claude process(es) running; those not on the auth proxy keep the old account until restarted\n", n)
	}
	if err := switchTo(v, target.UUID); err != nil {
		return err
	}
	recordLogin(target.UUID, true)
	fmt.Printf("switched to %s: sessions off the auth proxy use it after a restart, sessions on it keep their own accounts\n", target.Email)
	return nil
}

func cmdUsage() error {
	unlock := lockVault()
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return err
	}
	if len(v) == 0 {
		fmt.Println("no accounts stored — run `vibemon capture` first")
		return nil
	}
	active := activeUUID(v)
	polled := map[string]Usage{}
	defer cacheUsage(polled)
	for _, a := range v.sorted() {
		marker := " "
		if a.UUID == active {
			marker = "*"
		}
		u, err := usageFor(v, a, a.UUID == active)
		if err != nil {
			fmt.Printf("%s %-34s  %v\n", marker, a.Email, err)
			continue
		}
		polled[a.UUID] = u
		line := fmt.Sprintf("%s %-34s  %s   weekly %3.0f%% (%s)",
			marker, a.Email, sessionNote(u.Session), u.Weekly.Percent, until(u.Weekly.ResetsAt))
		if u.Scoped != nil {
			line += fmt.Sprintf("   %s %3.0f%%", u.Scoped.Label, u.Scoped.Percent)
		}
		for _, g := range u.Extra {
			line += fmt.Sprintf("   %s %3.0f%%", g.Label, g.Percent)
		}
		fmt.Println(line)
	}
	return saveVault(v)
}

// sessionNote is the 5 h window for the CLI lines, a dash on a plan without one (Ultra, some
// ChatGPT plans) instead of a healthy-looking 0%.
func sessionNote(g Gauge) string {
	if !g.Live() {
		return "session    -     "
	}
	return fmt.Sprintf("session %3.0f%% (%s)", g.Percent, until(g.ResetsAt))
}

func until(t *time.Time) string {
	if t == nil {
		return "?"
	}
	d := time.Until(*t)
	if d < 0 {
		return "now"
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
	return fmt.Sprintf("%dd%02dh", int(d.Hours())/24, int(d.Hours())%24)
}

// cacheUsage publishes freshly polled numbers to the fleet ledger, where exec reads them. exec never
// polls itself: several runners refreshing the same parked token at once would race the rotation.
func cacheUsage(polled map[string]Usage) {
	if len(polled) == 0 {
		return
	}
	_ = recordHistory(polled, time.Now())
	_, _ = updateFleet(func(st *fleetState) {
		for k, u := range polled {
			st.Usage[k] = u
		}
	})
}

func cmdAddToken(email string, rest []string) error {
	token := ""
	if len(rest) > 0 {
		token = rest[0]
	} else {
		fmt.Fprintln(os.Stderr, "paste the token from `claude setup-token`, then Enter:")
		line, err := bufio.NewReader(io.LimitReader(os.Stdin, 4096)).ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		token = strings.TrimSpace(line)
	}
	unlock := lockVault()
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return err
	}
	a, err := addHeadlessToken(v, email, token)
	if err != nil {
		return err
	}
	fmt.Printf("stored headless token for %s\n", a.Email)
	if a.OAuth.AccessToken == "" {
		fmt.Println("note: no login captured for this email, so vibemon cannot show its usage; " +
			"`claude auth login` as this account and `vibemon capture` to add that")
	}
	return nil
}

func cmdToken(email string) error {
	v, err := loadVault()
	if err != nil {
		return err
	}
	a, err := findByEmail(v, kindClaude, email)
	if err != nil {
		return err
	}
	if a.HeadlessToken == "" {
		return fmt.Errorf("%s has no headless token: `claude setup-token` as that account, then `vibemon add-token %s`", a.Email, a.Email)
	}
	fmt.Println(a.HeadlessToken)
	return nil
}

const reserveUsage = "usage: vibemon reserve [<email> <percent> [--kind claude|codex]]"

// cmdReserve lists the reserves, or sets one by email (findByEmail, as every command does).
func cmdReserve(args []string) error {
	kind := ""
	var rest []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--kind" && i+1 < len(args):
			kind = args[i+1]
			i++
		case strings.HasPrefix(args[i], "-"):
			return errors.New(reserveUsage)
		default:
			rest = append(rest, args[i])
		}
	}
	switch kind {
	case "", kindClaude, kindCodex:
	default:
		return fmt.Errorf("unknown --kind %q: claude or codex", kind)
	}
	v, err := loadVault()
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		p := loadPrefs()
		listed := false
		for _, a := range v.sorted() {
			if r := p.reserve(a.UUID); r > 0 && (kind == "" || a.kind() == kind) {
				fmt.Printf("  %-7s %-34s %3.0f%%\n", a.kind(), a.Email, r)
				listed = true
			}
		}
		if !listed {
			fmt.Println("no reserves: every account may be used up to its limit")
		}
		return nil
	}
	if len(rest) != 2 {
		return errors.New(reserveUsage)
	}
	a, err := findByEmail(v, kind, rest[0])
	if err != nil {
		return err
	}
	pct, err := strconv.ParseFloat(strings.TrimSuffix(rest[1], "%"), 64)
	if err != nil {
		return fmt.Errorf("%q is not a percent", rest[1])
	}
	if err := updatePrefs(func(p *prefs) error { return p.setReserve(v, a.UUID, pct) }); err != nil {
		return err
	}
	if pct == 0 {
		fmt.Printf("%s keeps nothing in reserve\n", a.Email)
		return nil
	}
	fmt.Printf("%s keeps %.0f%% in reserve: the pool stops at %.0f%% of each window\n", a.Email, pct, 100-pct)
	return nil
}

func cmdPick(args []string) error {
	o, err := parseExecArgs(args)
	if err != nil {
		return err
	}
	v, err := loadVault()
	if err != nil {
		return err
	}
	kinds := []string{o.Kind}
	if o.Kind == "" || o.Kind == kindAll {
		kinds = []string{kindClaude, kindCodex}
	}
	st := readFleet()
	p := loadPrefs()
	var runnable, skipped []candidate
	var project *projectPolicy
	for _, kind := range kinds {
		opts := o.pickOptions
		opts.Kind = kind
		run, skip, proj := rank(v, p, &st, opts)
		runnable, skipped = append(runnable, run...), append(skipped, skip...)
		if proj != nil {
			project = proj
		}
	}
	if o.JSON {
		type row struct {
			Kind   string    `json:"kind"`
			Email  string    `json:"email"`
			Usage  *Usage    `json:"usage,omitempty"`
			Pace   float64   `json:"pace"`
			Reason string    `json:"reason,omitempty"`
			Until  time.Time `json:"until,omitempty"`
		}
		rowOf := func(c candidate) row {
			return row{Kind: c.Account.kind(), Email: c.Account.Email, Usage: c.Usage, Pace: math.Round(c.Pace*100) / 100,
				Reason: c.Reason, Until: c.Until}
		}
		out := map[string]any{"runnable": []row{}, "skipped": []row{}}
		for _, c := range runnable {
			out["runnable"] = append(out["runnable"].([]row), rowOf(c))
		}
		for _, c := range skipped {
			out["skipped"] = append(out["skipped"].([]row), rowOf(c))
		}
		if project != nil {
			out["project"] = project.Path
		}
		return json.NewEncoder(os.Stdout).Encode(out)
	}
	if project != nil {
		fmt.Printf("project %s\n", project.Path)
	}
	// One ">" per kind: each kind picks its own first runnable account.
	firstOf := map[string]bool{}
	for _, c := range runnable {
		marker := " "
		if !firstOf[c.Account.kind()] {
			marker, firstOf[c.Account.kind()] = ">", true
		}
		fmt.Printf("%s %-7s %-34s pace %5.2f  %s\n", marker, c.Account.kind(), c.Account.Email, c.Pace, usageNote(c.Usage))
	}
	for _, c := range skipped {
		fmt.Printf("  %-7s %-34s pace %5.2f  skipped: %s%s\n", c.Account.kind(), c.Account.Email, c.Pace, c.Reason, untilNote(c.Until))
	}
	if len(runnable) == 0 {
		return fmt.Errorf("no account has headroom")
	}
	return nil
}

func usageNote(u *Usage) string {
	if u == nil {
		return "usage unknown (monitor not running, or no login captured)"
	}
	s := fmt.Sprintf("%s  weekly %3.0f%% (%s)", sessionNote(u.Session), u.Weekly.Percent, until(u.Weekly.ResetsAt))
	if u.Scoped != nil {
		s += fmt.Sprintf("  %s %3.0f%%", u.Scoped.Label, u.Scoped.Percent)
	}
	for _, g := range u.Extra {
		s += fmt.Sprintf("  %s %3.0f%%", g.Label, g.Percent)
	}
	return s + "  as of " + u.FetchedAt.Local().Format("15:04")
}
