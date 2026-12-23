package core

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
	"slices"
	"strconv"
	"strings"
	"time"
)

// version is set at build time: just build and the image pass
// -X github.com/mxcd/vibemon/internal/core.version=...
var version = "dev"

// Version is the version of this build.
func Version() string { return version }

// refuseOnReplica: beside a shared serve (VIBEMON_SEAL_KEYS) the accounts are not in files, so a verb
// would read and write beside the state the replicas use.
func refuseOnReplica(verb string) error {
	switch verb {
	case "version", "help", "-h", "--help":
		return nil
	}
	if os.Getenv("VIBEMON_SEAL_KEYS") == "" {
		return nil
	}
	return fmt.Errorf("%s: the accounts of a shared serve (VIBEMON_SEAL_KEYS) are managed in its dashboard", strings.TrimSpace("vibemon "+verb))
}

// bare is a vibemon without a verb: it runs the app, which reads and writes the accounts in files
// like the verbs do.
func bare(app func() error) error {
	if err := refuseOnReplica(""); err != nil {
		return err
	}
	return app()
}

// Main runs the command line os.Args names; a bare vibemon runs the app.
func Main() {
	if len(os.Args) < 2 {
		if err := bare(runApp); err != nil {
			log.Fatalf("vibemon: %v", err)
		}
		return
	}
	if err := refuseOnReplica(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	var err error
	switch os.Args[1] {
	case "capture":
		err = cmdCapture(os.Args[2:])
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
			err = errors.New(codexAddUsage)
			break
		}
		err = cmdCodexAdd(os.Args[3:])
	case "add-key":
		err = cmdAddKey(os.Args[2:])
	case "remote":
		err = cmdRemote(os.Args[2:])
	case "order":
		err = cmdOrder(os.Args[2:])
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
  vibemon state import --state <dir> --codex-homes <dir> [--check]
                           move a stopped server's logins and state into PostgreSQL, once
  vibemon capture          store the account Claude Code is currently logged into
  vibemon capture --stdin  store the login of a .credentials.json read from stdin (for a server)
  vibemon capture --pending
                           store the logins a capture --stdin refreshed but could not store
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
  vibemon codex add --auth-stdin [<email>]
                                      track the ChatGPT login of an auth.json read from stdin
  vibemon add-key [--kind claude|codex] [--budget <usd per month>] <name>
                                      store an API key (read from stdin) as an account of its own;
                                      only vibemon serve sends with it
  vibemon order [--kind claude|codex] [<email|name|auto>...]
                                      print the account order, or set it
  vibemon reserve [<email> <percent> [--min <percent>] [--kind claude|codex]]
                           list the reserves, or keep a percent of every window of an account
                           for others (the phone, coworkers); exec, the proxies and auto-switch
                           never use it past 100 minus that. 0 removes it. --min lets the pool
                           run a window's reserve down to that percent by its reset once the
                           window reaches the reserve, so an unclaimed reserve is not lost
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
                           session keeps its own account, however long it is silent, until
                           that account cannot run (a usage limit, a bench, its reserve);
                           requests without a session id use Claude Code's login;
                           codex -c openai_base_url=http://127.0.0.1:6662/backend-api/codex
                           runs on the pooled ChatGPT accounts, moving on when a limit hits
  vibemon serve [--config <file>]
                           the hosted service: sessions reach it with an API key or a lease
                           token instead of a login (configuration: --config, else
                           VIBEMON_CONFIG, else $VIBEMON_STATE/server.json)
  vibemon remote status | env
                           a vibemon serve as seen from here (VIBEMON_SERVER, VIBEMON_SERVER_KEY):
                           its accounts you may use, or the exports that send Claude Code and
                           codex through it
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

func cmdCapture(args []string) error {
	var a *Account
	var err error
	switch {
	case len(args) == 0:
		a, err = capture()
	case len(args) == 1 && args[0] == "--stdin":
		var raw []byte
		if raw, err = readStdin(1 << 20); err == nil {
			a, err = captureFrom(raw)
		}
	case len(args) == 1 && args[0] == "--pending":
		filed, err := capturePending()
		for _, a := range filed {
			fmt.Printf("captured %s (%s, %s)\n", a.Email, a.Plan, a.RateTier)
		}
		return err
	default:
		return errors.New("usage: vibemon capture [--stdin | --pending]")
	}
	if err != nil {
		return err
	}
	fmt.Printf("captured %s (%s, %s)\n", a.Email, a.Plan, a.RateTier)
	return nil
}

// serverNoAccounts is the empty vault's message where no Claude Code runs to capture from: a server
// takes its accounts on stdin.
const serverNoAccounts = "no accounts stored — pipe one in: vibemon add-token <email> < token.txt, " +
	"vibemon capture --stdin < .credentials.json, vibemon codex add --auth-stdin < auth.json, or vibemon add-key <name> < key.txt"

// serverHere says the verbs run beside a server: VIBEMON_CONFIG is set (the image sets it), a
// server.json lies in the state directory, or serve ran there (serve.lock stays). A desktop has none.
// ponytail: a serve started only with --config elsewhere and never in this state directory before its
// first run is missed; the message is then the desktop's, nothing else changes.
func serverHere() bool {
	if os.Getenv("VIBEMON_CONFIG") != "" {
		return true
	}
	for _, p := range []string{serverConfigPath(""), filepath.Join(stateDir(), "serve.lock")} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

// noAccounts is desktop's message, or the server's beside a server.
func noAccounts(desktop string) string {
	if serverHere() {
		return serverNoAccounts
	}
	return desktop
}

func cmdList() error {
	v, err := loadVault()
	if err != nil {
		return err
	}
	if len(v) == 0 {
		fmt.Println(noAccounts("no accounts stored — run `vibemon capture` while Claude Code is logged in"))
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
		if a.APIKey != "" {
			flag += "  [key]"
			if a.BudgetUSD > 0 {
				flag += fmt.Sprintf("  [budget $%.2f/month]", a.BudgetUSD)
			}
		} else if a.kind() == kindCodex {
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
	isCodex, home := target.kind() == kindCodex && target.APIKey == "", codexHome(target.Email)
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

// cmdCodexAdd tracks a ChatGPT account. With an email it registers the account's home when that one
// is logged in (both of MaPa's were set up by hand), and only falls back to a browser login when it is
// not. Bare, it logs a new account in and names the home after the email the usage endpoint reports,
// because typing the email is how the wrong one gets registered.
//
// A browser login always happens in a temporary home: the browser may be signed in as somebody else,
// and that login must never reach the home, and with it the filing, of the account that was named.
const codexAddUsage = "usage: vibemon codex add [--auth-stdin] [<email>]"

func cmdCodexAdd(args []string) error {
	email, fromStdin := "", false
	for _, a := range args {
		if a == "--auth-stdin" {
			fromStdin = true
			continue
		}
		if strings.HasPrefix(a, "-") {
			return errors.New(codexAddUsage)
		}
		if email != "" {
			return fmt.Errorf("one email at a time")
		}
		email = a
	}
	if fromStdin {
		raw, err := readStdin(1 << 20)
		if err != nil {
			return err
		}
		home, err := adoptCodexAuth(raw, email)
		if err != nil {
			return err
		}
		fmt.Printf("added the login of %s; its home is %s\n", filepath.Base(home), home)
		return nil
	}
	if email != "" {
		if err := codexEmailOK(email); err != nil {
			return err
		}
	}
	if email == "" {
		return withCodexLogin(registerLoggedIn)
	}
	home := codexHome(email)
	switch _, err := fetchCodexUsage(home); {
	case err == nil:
		return registerCodexHome(home)
	case !errors.Is(err, errNeedsReauth):
		return err // a throttle or a server fault: try again later, do not log in over it
	case isOwnCodexHome(home):
		return fmt.Errorf("%s is your own ~/.codex and its login is dead: run `codex login` there yourself, vibemon never writes it", home)
	}
	return withCodexLogin(func(login string) error {
		raw, err := os.ReadFile(filepath.Join(login, "auth.json"))
		if err != nil {
			return err
		}
		// It compares the name before it writes, under the home's lock, and keeps the filing.
		home, err := adoptCodexAuth(raw, email)
		if err != nil {
			return err
		}
		fmt.Printf("added the login of %s; its home is %s\n", filepath.Base(home), home)
		return nil
	})
}

// withCodexLogin signs in through the browser in a temporary home and hands that to file. The home is
// removed afterwards; nothing here holds the vault lock, since `codex login` waits for a person and the
// menu bar app takes that lock on every tick.
func withCodexLogin(file func(login string) error) (err error) {
	login := filepath.Join(codexHomesDir(), fmt.Sprintf(".login-%d", os.Getpid()))
	if err := os.MkdirAll(login, 0o700); err != nil {
		return err
	}
	// A login that never got filed is removed rather than left as an orphan no command can find.
	defer func() {
		if err != nil && codexLoggedIn(login) {
			fmt.Fprintf(os.Stderr, "vibemon: the login in %s was never filed and has been discarded; run `vibemon codex add` again\n", login)
		}
		os.RemoveAll(login)
	}()
	linkConfig(login)
	if err := codexLogin(login); err != nil {
		return err
	}
	return file(login)
}

// registerLoggedIn moves a new login into the home named after the reported email and registers it.
func registerLoggedIn(login string) error {
	r, err := fetchCodexUsage(login)
	if err != nil {
		return err
	}
	home, err := placeCodexHome(r.Email)
	if err != nil {
		return err
	}
	if err := os.Rename(login, home); err != nil {
		return err
	}
	fmt.Printf("logged in as %s; its home is %s\n", r.Email, home)
	return registerCodexHome(home)
}

// registerCodexHome files the login of a home that is in its place.
func registerCodexHome(home string) error {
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
		fmt.Println(noAccounts("no accounts stored — run `vibemon capture` first"))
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
	now := time.Now()
	_ = recordHistory(polled, now)
	p := loadPrefs()
	_, _ = updateFleet(func(st *fleetState) {
		for k, u := range polled {
			st.Usage[k] = u
			st.noteReserveEntries(k, u, p.reserve(k), now)
		}
	})
}

func cmdAddToken(email string, rest []string) error {
	token := ""
	if len(rest) > 0 {
		token = rest[0]
	} else {
		if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprintln(os.Stderr, "paste the token from `claude setup-token`, then Enter:")
		}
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
	switch {
	case a.OAuth.AccessToken != "":
	case serverHere():
		fmt.Println("note: no login for this email: the server reads its usage from the answers' headers")
	default:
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

const reserveUsage = "usage: vibemon reserve [<email> <percent> [--min <percent>] [--kind claude|codex]]"

// cmdReserve lists the reserves, or sets one by email (findByEmail, as every command does), with the
// minimum it runs down to when --min names one; without --min the minimum set before stays.
func cmdReserve(args []string) error {
	kind, floor := "", ""
	var rest []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--kind" && i+1 < len(args):
			kind = args[i+1]
			i++
		case args[i] == "--min" && i+1 < len(args):
			floor = args[i+1]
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
				fmt.Printf("  %-7s %-34s %3.0f%%", a.kind(), a.Email, r)
				if m := p.reserveMin(a.UUID); m < r {
					fmt.Printf(", runs down to %.0f%%", m)
				}
				fmt.Println()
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
	var saved prefs
	err = updatePrefs(func(p *prefs) error {
		if err := p.setReserve(v, a.UUID, pct); err != nil {
			return err
		}
		if floor != "" {
			m, err := strconv.ParseFloat(strings.TrimSuffix(floor, "%"), 64)
			if err != nil {
				return fmt.Errorf("--min %q is not a percent", floor)
			}
			if err := p.setReserveMin(a.UUID, m); err != nil {
				return err
			}
		}
		saved = *p
		return nil
	})
	if err != nil {
		return err
	}
	if pct == 0 {
		fmt.Printf("%s keeps nothing in reserve\n", a.Email)
		return nil
	}
	fmt.Printf("%s keeps %.0f%% in reserve: the pool stops at %.0f%% of each window", a.Email, pct, 100-pct)
	if m := saved.reserveMin(a.UUID); m < pct {
		fmt.Printf(" until the window reaches it, then runs it down to %.0f%% by the reset", m)
	}
	fmt.Println()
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

// readStdin reads at most limit bytes of stdin; more is an error rather than a cut credential.
func readStdin(limit int64) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, fmt.Errorf("stdin holds more than %d bytes", limit)
	}
	return raw, nil
}

const addKeyUsage = "usage: vibemon add-key [--kind claude|codex] [--budget <usd per month>] <name>   (key on stdin)"

// cmdAddKey stores an API key as an account. The key comes from stdin only, never an argument, so it
// stays out of the shell history and the process list.
func cmdAddKey(args []string) error {
	kind, name, budget := kindClaude, "", -1.0 // -1: keep the stored budget
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--kind" && i+1 < len(args):
			kind = args[i+1]
			i++
		case args[i] == "--budget" && i+1 < len(args):
			b, err := strconv.ParseFloat(args[i+1], 64)
			if err != nil || b < 0 || math.IsNaN(b) || math.IsInf(b, 0) {
				return fmt.Errorf("%q is not an amount of US dollars", args[i+1])
			}
			budget = b
			i++
		case strings.HasPrefix(args[i], "-") || name != "":
			return errors.New(addKeyUsage)
		default:
			name = args[i]
		}
	}
	if name == "" {
		return errors.New(addKeyUsage)
	}
	raw, err := readStdin(4096)
	if err != nil {
		return err
	}
	unlock := lockVault()
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return err
	}
	a, err := addKey(v, kind, name, string(raw), budget)
	if err != nil {
		return err
	}
	note := "no budget"
	if a.BudgetUSD > 0 {
		note = fmt.Sprintf("budget $%.2f per month", a.BudgetUSD)
	}
	fmt.Printf("stored API key %s (%s, %s): used by vibemon serve only\n", a.Email, a.kind(), note)
	return nil
}

const orderUsage = "usage: vibemon order [--kind claude|codex] [<email|name|auto>...]"

// cmdOrder prints the order vibemon serve ranks a kind's accounts in, with what rank says about each,
// or sets it in prefs.json. An entry that matches no account of the kind is an error and nothing is
// written.
func cmdOrder(args []string) error {
	kind := kindClaude
	var entries []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--kind" && i+1 < len(args):
			kind = args[i+1]
			i++
		case strings.HasPrefix(args[i], "-"):
			return errors.New(orderUsage)
		default:
			entries = append(entries, args[i])
		}
	}
	if kind != kindClaude && kind != kindCodex {
		return fmt.Errorf("unknown --kind %q: claude or codex", kind)
	}
	if len(entries) > 0 {
		v, err := loadVault()
		if err != nil {
			return err
		}
		var keys []string
		for _, e := range entries {
			key := autoSlot
			if e == autoSlot && kind == kindCodex {
				return fmt.Errorf("auto is for Claude accounts: name every ChatGPT account and key")
			}
			if e != autoSlot {
				a, err := findByEmail(v, kind, e)
				if err != nil {
					return err
				}
				key = a.UUID
			}
			if slices.Contains(keys, key) {
				return fmt.Errorf("%q is named twice", e)
			}
			keys = append(keys, key)
		}
		if err := updatePrefs(func(p *prefs) error {
			if kind == kindCodex {
				p.CodexOrder = keys
			} else {
				p.Order = keys
			}
			return nil
		}); err != nil {
			return err
		}
	}
	v, err := loadVault()
	if err != nil {
		return err
	}
	st := readFleet()
	runnable, skipped, _ := rank(v, loadPrefs(), &st, pickOptions{Dir: "/", Kind: kind, Ceiling: 100, Server: true})
	for _, c := range runnable {
		fmt.Printf("  %-34s %s\n", c.Account.Email, c.Account.planLabel())
	}
	for _, c := range skipped {
		fmt.Printf("  %-34s %s  skipped: %s%s\n", c.Account.Email, c.Account.planLabel(), c.Reason, untilNote(c.Until))
	}
	return nil
}
