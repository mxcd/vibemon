package core

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A var so tests can point the usage fetch at a local server.
var codexUsageURL = "https://chatgpt.com/backend-api/wham/usage"

// Codex (ChatGPT) accounts. One CODEX_HOME per login: codex keeps auth.json, config.toml and its
// sessions there, so a directory is the whole identity. codex refreshes those tokens in place while
// it runs in a home; the Codex proxy refreshes a pooled home it sends with when its token is about
// to run out, under that home's lock, never ~/.codex (refreshCodexAuth).

// codexHomesDir is where vibemon keeps the homes it manages. VIBEMON_CODEX_HOMES overrides it for
// tests, mirroring VIBEMON_STATE. The user's own ~/.codex is never touched.
func codexHomesDir() string {
	if d := os.Getenv("VIBEMON_CODEX_HOMES"); d != "" {
		return d
	}
	return filepath.Join(os.Getenv("HOME"), ".vibemon", "codex")
}

func codexHome(email string) string {
	return filepath.Join(codexHomesDir(), strings.ToLower(email))
}

// codexEmailOK guards the one place an email becomes a path segment. "../../.codex" would otherwise
// join to the user's own interactive home, which vibemon must never touch, so both the typed
// argument and the address the endpoint reports are checked before they reach codexHome.
// errNoReportedEmail stands for what the usage endpoint answered where a usable address belongs: it is not repeated.
var errNoReportedEmail = errors.New("the endpoint reported no usable email address")

func codexEmailOK(email string) error {
	if !strings.Contains(email, "@") {
		return fmt.Errorf("%q is not an email address", email)
	}
	if strings.ContainsAny(email, `/\`) || strings.Contains(email, "..") ||
		email != filepath.Base(email) || strings.TrimSpace(email) != email {
		return fmt.Errorf("%q is not a usable account name", email)
	}
	return nil
}

// placeCodexHome is where a new login belongs once the endpoint has named it, never over a home that
// exists: that one holds the login, and the sessions, of an account already set up.
func placeCodexHome(reported string) (string, error) {
	if codexEmailOK(reported) != nil {
		return "", errNoReportedEmail
	}
	want := codexHome(reported)
	if _, err := os.Stat(want); err == nil {
		return "", fmt.Errorf("%s is already set up in %s; run `vibemon codex add %s` to log it in again", reported, want, reported)
	}
	return want, nil
}

// codexKey is the vault key of a Codex account. The prefix also tells the kind of a key whose
// account has already left the vault, which is what keeps account policies failing closed.
func codexKey(email string) string { return "codex:" + strings.ToLower(email) }

func keyKind(key string) string {
	if strings.HasPrefix(key, "codex:") {
		return kindCodex
	}
	return kindClaude
}

// isOwnCodexHome reports whether home is the user's interactive ~/.codex, by name or behind a
// symlink. vibemon never writes there.
func isOwnCodexHome(home string) bool {
	own := filepath.Join(os.Getenv("HOME"), ".codex")
	if cleanPath(home) == cleanPath(own) {
		return true
	}
	resolved, err := filepath.EvalSymlinks(home)
	ownResolved, ownErr := filepath.EvalSymlinks(own)
	return err == nil && ownErr == nil && resolved == ownResolved
}

// codexLoggedIn reports whether a home has a login at all. Whether that login still works is a
// question only the usage endpoint answers.
func codexLoggedIn(home string) bool {
	_, err := readCodexLogin(home)
	return err == nil
}

// --- auth.json ---------------------------------------------------------------

// codexAuth is the part of a home's auth.json vibemon reads. Everything else in that file is
// codex's business and passes through a refresh untouched.
type codexAuth struct {
	Tokens struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		AccountID    string `json:"account_id"`
	} `json:"tokens"`
}

// due is OAuth.due for a ChatGPT login: stale, and without a refresh token only once it has expired.
func (a codexAuth) due(now time.Time) bool {
	if a.Tokens.RefreshToken == "" {
		now = now.Add(-codexRefreshWindow)
	}
	return codexTokenStale(a.Tokens.AccessToken, now)
}

// readCodexAuth reads a home's auth.json. A missing file or an empty token is errNeedsReauth: the
// account exists but has no usable login.
func readCodexAuth(home string) (codexAuth, error) {
	raw, err := readCodexLogin(home)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return codexAuth{}, fmt.Errorf("%s has no login: %w", home, errNeedsReauth)
		}
		return codexAuth{}, err
	}
	return parseCodexAuth(home, raw)
}

func parseCodexAuth(home string, raw []byte) (codexAuth, error) {
	var a codexAuth
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("%s/auth.json is not valid JSON: %w", home, err)
	}
	if a.Tokens.AccessToken == "" {
		return a, fmt.Errorf("%s/auth.json carries no access token: %w", home, errNeedsReauth)
	}
	if a.Tokens.AccountID == "" {
		return a, fmt.Errorf("%s/auth.json carries no account_id", home)
	}
	return a, nil
}

// What codex itself uses to refresh a ChatGPT login (login/src/auth/manager.rs, codex 0.163.0). The
// URL is a var so tests can point it at a local server.
var codexTokenURL = "https://auth.openai.com/oauth/token"

const (
	codexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	// codex refreshes this long before the access token's exp, and so does the proxy.
	codexRefreshWindow = 5 * time.Minute
	codexRefreshLock   = ".vibemon-refresh.lock"
)

// codexTokenStale reports whether an access token expires within codexRefreshWindow of now, read
// from its JWT exp. A token whose exp cannot be read counts as fresh: upstream's 401 is then what
// asks for the refresh.
func codexTokenStale(token string, now time.Time) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Exp == 0 {
		return false
	}
	return !time.Unix(claims.Exp, 0).After(now.Add(codexRefreshWindow))
}

// refreshCodexAuth renews a pooled home's login the way codex does: the same endpoint, client id
// and JSON grant, and the same write-back (new tokens and last_refresh, everything else kept).
// stale is the access token the caller found expiring or saw rejected. Under the home's lock
// auth.json is read again first; when it no longer holds that token, codex (or another vibemon) has
// refreshed meanwhile and its result is used, because a second refresh would spend the rotation of
// a refresh token that is already gone.
//
// ponytail: codex itself neither takes this lock nor writes atomically, so a codex running in the
// same home can still race this refresh; the re-read only narrows the window. Upgrade path: none
// short of codex honouring a lock, which is why the proxy refreshes only near expiry or on a 401.
func refreshCodexAuth(home, stale string, now time.Time) (codexAuth, error) {
	return refreshCodexAuthIf(home, stale, now, func() error { return nil })
}

// refreshCodexAuthIf is refreshCodexAuth if still answers nil under the home's lock, before anything
// is read or spent: serve asks there whether the home is still the account it picked. It must not take
// vault.lock, which the poll takes before the home's.
func refreshCodexAuthIf(home, stale string, now time.Time, still func() error) (codexAuth, error) {
	if isOwnCodexHome(home) {
		return codexAuth{}, fmt.Errorf("%s is the interactive login and is never refreshed by vibemon", home)
	}
	release, err := lockLogin(home)
	if err != nil {
		return codexAuth{}, err
	}
	defer release()
	if err := still(); err != nil {
		return codexAuth{}, err
	}
	var a codexAuth
	err = refreshCodexLogin(home, func(raw []byte) (next []byte, rotated string, err error) {
		if a, err = parseCodexAuth(home, raw); err != nil || a.Tokens.AccessToken != stale {
			return raw, "", err // refreshed meanwhile: its result is used
		}
		if a.Tokens.RefreshToken == "" {
			return nil, "", refusedLogin{fmt.Errorf("%s/auth.json carries no refresh token: %w", home, errNeedsReauth)}
		}
		var fresh struct {
			IDToken      string `json:"id_token"`
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		}
		err = postToken(codexTokenURL, map[string]string{
			"client_id":     codexClientID,
			"grant_type":    "refresh_token",
			"refresh_token": a.Tokens.RefreshToken,
		}, &fresh)
		observeRefresh(kindCodex, err)
		if err != nil {
			return nil, "", judged(fmt.Errorf("%s: %w", home, err))
		}
		if fresh.AccessToken == "" {
			return nil, "", fmt.Errorf("%s: refresh: response carried no access_token", home)
		}
		next, err = patchCodexAuth(raw, map[string]string{
			"id_token": fresh.IDToken, "access_token": fresh.AccessToken, "refresh_token": fresh.RefreshToken,
		}, now)
		if err != nil {
			return nil, "", fmt.Errorf("%s/auth.json: %w", home, err)
		}
		if fresh.RefreshToken == a.Tokens.RefreshToken {
			return next, "", nil
		}
		return next, fresh.RefreshToken, nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return codexAuth{}, fmt.Errorf("%s has no login: %w", home, errNeedsReauth)
	}
	if err != nil {
		return a, refreshFailure(err)
	}
	renewed, err := readCodexAuth(home)
	if err != nil {
		return a, err
	}
	return renewed, nil
}

// patchCodexAuth sets the non-empty tokens and last_refresh in an auth.json and keeps every other
// field, in tokens and at the top level, as the raw JSON it arrived as. An empty value is one the
// endpoint did not rotate, exactly as codex treats it.
func patchCodexAuth(raw []byte, tokens map[string]string, now time.Time) ([]byte, error) {
	var doc, tok map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(doc["tokens"], &tok); err != nil || tok == nil {
		return nil, fmt.Errorf("no tokens object")
	}
	for k, v := range tokens {
		if v != "" {
			tok[k], _ = json.Marshal(v)
		}
	}
	doc["tokens"], _ = json.Marshal(tok)
	doc["last_refresh"], _ = json.Marshal(now.UTC().Format(time.RFC3339Nano))
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// --- usage -------------------------------------------------------------------

type codexWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAfterSeconds  int64   `json:"reset_after_seconds"`
	ResetAt            int64   `json:"reset_at"` // unix seconds
}

type codexRateLimit struct {
	Allowed      bool         `json:"allowed"`
	LimitReached bool         `json:"limit_reached"`
	Primary      *codexWindow `json:"primary_window"`
	Secondary    *codexWindow `json:"secondary_window"`
}

type codexUsageResponse struct {
	Email      string         `json:"email"`
	PlanType   string         `json:"plan_type"`
	RateLimit  codexRateLimit `json:"rate_limit"`
	Additional []struct {
		LimitName string         `json:"limit_name"`
		RateLimit codexRateLimit `json:"rate_limit"`
	} `json:"additional_rate_limits"`
}

const weekSeconds = 7 * 24 * 60 * 60

func codexGauge(w *codexWindow, reached bool, now time.Time) Gauge {
	g := Gauge{Percent: w.UsedPercent, Severity: "normal", WindowSeconds: w.LimitWindowSeconds}
	if reached || w.UsedPercent >= 100 {
		g.Severity = "critical"
	}
	switch {
	case w.ResetAt > 0:
		t := time.Unix(w.ResetAt, 0)
		g.ResetsAt = &t
	case w.ResetAfterSeconds > 0:
		t := now.Add(time.Duration(w.ResetAfterSeconds) * time.Second)
		g.ResetsAt = &t
	}
	return g
}

// normalize maps the two windows by their length, never by their slot: the prolite account reports
// its weekly window as the primary one and no secondary at all, while a per-model limit reports a
// 5 h primary and a weekly secondary. Length is the only thing that says which is which.
func (r *codexUsageResponse) normalize(now time.Time) Usage {
	u := Usage{
		Session:   Gauge{Label: "Session", Severity: "normal"},
		Weekly:    Gauge{Label: "Weekly", Severity: "normal"},
		FetchedAt: now,
	}
	for _, w := range []*codexWindow{r.RateLimit.Primary, r.RateLimit.Secondary} {
		if w == nil {
			continue
		}
		g := codexGauge(w, r.RateLimit.LimitReached, now)
		if w.LimitWindowSeconds >= weekSeconds {
			g.Label = "Weekly"
			u.Weekly = g
		} else {
			g.Label = "Session"
			u.Session = g
		}
	}
	for _, a := range r.Additional {
		w := a.RateLimit.Primary
		if w == nil || (a.RateLimit.Secondary != nil && a.RateLimit.Secondary.UsedPercent > w.UsedPercent) {
			w = a.RateLimit.Secondary
		}
		if w == nil {
			continue
		}
		g := codexGauge(w, a.RateLimit.LimitReached, now)
		g.Label = a.LimitName
		u.Extra = append(u.Extra, g)
	}
	return u
}

// fetchCodexUsage asks the wham endpoint what one home's login has left. It never refreshes the
// access token: the poll runs every tick for every account, and each refresh is a rotation that a
// codex running in that home could race. Only the Codex proxy refreshes, and only when it must.
func fetchCodexUsage(home string) (codexUsageResponse, error) {
	auth, err := readCodexAuth(home)
	if err != nil {
		return codexUsageResponse{}, err
	}
	return codexUsageOf(auth)
}

// codexUsageOf asks the usage endpoint with a login, which need not be stored anywhere.
func codexUsageOf(auth codexAuth) (codexUsageResponse, error) {
	var r codexUsageResponse
	req, err := http.NewRequest(http.MethodGet, codexUsageURL, nil)
	if err != nil {
		return r, err
	}
	req.Header.Set("Authorization", "Bearer "+auth.Tokens.AccessToken)
	req.Header.Set("ChatGPT-Account-Id", auth.Tokens.AccountID)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "vibemon")
	return r, doJSON(req, &r)
}

// codexUsageFor is usageFor for the codex kind. The plan label follows whatever the endpoint says
// today, and NeedsReauth flips on a rejected login only: a throttle or a network blip says nothing
// about whether the login is still good.
func codexUsageFor(a *Account) (Usage, error) {
	r, err := fetchCodexUsage(codexHome(a.Email))
	if err != nil {
		if errors.Is(err, errNeedsReauth) {
			a.NeedsReauth = true
		}
		return Usage{}, err
	}
	if r.PlanType != "" {
		a.Plan = r.PlanType
	}
	a.NeedsReauth = false
	return r.normalize(time.Now()), nil
}

// --- running a child ---------------------------------------------------------

// codexChildEnv hands the child one home. A CODEX_HOME inherited from the caller's shell would
// override ours, and OPENAI_API_KEY outranks the ChatGPT login: the run would bill the API instead
// of the plan and never show up in this account's numbers. An OPENAI_BASE_URL on the Codex proxy
// goes too, since the proxy would swap this home's account for its own pick; codex 0.163.0 ignores
// that variable, older builds read it. The proxy's real way in is openai_base_url in a config.toml
// the home shares with ~/.codex, which is why the README puts it in a profile instead.
func codexChildEnv(home string) []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		key, val, _ := strings.Cut(kv, "=")
		switch key {
		case "CODEX_HOME", "OPENAI_API_KEY":
			continue
		case "OPENAI_BASE_URL":
			if viaProxy(val, codexProxyAddr()) {
				continue
			}
		}
		env = append(env, kv)
	}
	return append(env, "CODEX_HOME="+home)
}

// --- registration ------------------------------------------------------------

// codexLogin runs `codex login` in home with stdio inherited: the browser flow needs a terminal to
// print its URL to and a human to finish it.
func codexLogin(home string) error {
	fmt.Fprintf(os.Stderr, "vibemon: running `codex login` in %s; finish it in the browser\n", home)
	cmd := exec.Command("codex", "login")
	cmd.Env = codexChildEnv(home)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("codex login in %s: %w", home, err)
	}
	if !codexLoggedIn(home) {
		return fmt.Errorf("codex login left no auth.json in %s", home)
	}
	return nil
}

// linkConfig shares the user's own codex settings (model, effort, trust levels) with a new home by
// symlink. A failure is a note, not a fault: the home works without it, on codex's defaults.
func linkConfig(home string) {
	src := filepath.Join(os.Getenv("HOME"), ".codex", "config.toml")
	dst := filepath.Join(home, "config.toml")
	if _, err := os.Stat(src); err != nil {
		return
	}
	if _, err := os.Lstat(dst); err == nil {
		return
	}
	if err := os.Symlink(src, dst); err != nil {
		fmt.Fprintf(os.Stderr, "vibemon: could not link %s into %s: %v\n", src, home, err)
	}
}

// registerCodex identifies the login in home through the usage endpoint and files it in the vault.
// The email is read back from the endpoint rather than typed, and the home must already sit where
// vibemon expects it: moving or symlinking a login the user set up elsewhere is not vibemon's call.
func registerCodex(v Vault, home string) (*Account, Usage, error) {
	r, err := fetchCodexUsage(home)
	if err != nil {
		if errors.Is(err, errNeedsReauth) {
			return nil, Usage{}, fmt.Errorf("%s has no usable login: %w", home, err)
		}
		return nil, Usage{}, err
	}
	return fileCodex(v, home, r)
}

// fileCodex is registerCodex for a caller that has upstream's answer about the login already.
func fileCodex(v Vault, home string, r codexUsageResponse) (*Account, Usage, error) {
	if codexEmailOK(r.Email) != nil {
		return nil, Usage{}, fmt.Errorf("%s: %w", home, errNoReportedEmail)
	}
	if want := codexHome(r.Email); cleanPath(home) != cleanPath(want) {
		return nil, Usage{}, fmt.Errorf("%s is logged in as %s, whose home belongs at %s", home, r.Email, want)
	}
	key := codexKey(r.Email)
	a, known := v[key]
	if err := codexEntryFree(v, key); err != nil {
		return nil, Usage{}, err
	}
	if !known {
		a = &Account{UUID: key, CapturedAt: time.Now()}
		v[key] = a
	}
	a.Kind, a.Email, a.Label, a.Plan, a.NeedsReauth = kindCodex, r.Email, r.Email, r.PlanType, false
	if err := saveVault(v); err != nil {
		return nil, Usage{}, err
	}
	if !known {
		// Only a first registration touches the order: re-running `codex add` after a re-auth must
		// not put an account back that the user unticked in Settings.
		appendCodexOrder(key)
	}
	return a, r.normalize(time.Now()), nil
}

// codexEntryFree refuses a ChatGPT login whose vault key is held by an entry of another kind: it
// would take over that entry's filing id and with it its named pools.
func codexEntryFree(v Vault, key string) error {
	if a := v[key]; a != nil && a.Kind != kindCodex {
		return fmt.Errorf("%s is filed as another kind of account: remove it first", key)
	}
	return nil
}

// adoptCodexAuth files the ChatGPT login of an auth.json read from stdin (vibemon codex add
// --auth-stdin), made in a throwaway CODEX_HOME for a server. The usage endpoint names it; asked,
// when given, must be that name. The login is written to the account's home under the home's lock,
// which is released before lockVault: the poll takes the two the other way round. With a store that is
// not files the home is only the account's name for its login: no directory is made.
// Filing lifts the "login rejected" bench the old login earned.
func adoptCodexAuth(raw []byte, asked string) (home string, err error) {
	return adoptCodexAuthAs(raw, asked, nil, nil)
}

// adoptCodexAuthAs is adoptCodexAuth with the admission of the account it files. With a check it holds
// vault.lock from the moment the login is identified, so the admission and the write of the home's
// auth.json see the same vault (vault.lock before the home's lock: nothing takes them the other way
// round). Without one, the CLI's order stands: the home is written first, vault.lock taken after.
//
// replaced, when set, learns under the home's refresh lock, right before the write, what the home
// held (nil: no login, or a new home): the one place that predecessor cannot be refreshed under it
// (review round 6). A write over a login is undone when registering the account fails afterwards, so
// a failed add never leaves the home without the login it held.
func adoptCodexAuthAs(raw []byte, asked string, check Admit, replaced func(home string, held []byte)) (home string, err error) {
	if asked != "" {
		if err := codexEmailOK(asked); err != nil {
			return "", err
		}
	}
	auth, err := parseCodexAuth(".", raw)
	if err != nil {
		return "", fmt.Errorf("stdin: %w", err)
	}
	r, err := codexUsageOf(auth)
	if err != nil {
		return "", fmt.Errorf("identify the login: %w", err)
	}
	if codexEmailOK(r.Email) != nil {
		return "", errNoReportedEmail
	}
	if asked != "" && !strings.EqualFold(asked, r.Email) {
		return "", fmt.Errorf("that login is %s, not %s; nothing was filed", r.Email, asked)
	}
	locked, vaultHolds := false, false
	if check != nil {
		unlock, err := vaultLock(true)
		if err != nil {
			return "", err
		}
		defer unlock()
		locked = true
		v, err := loadVault()
		if err != nil {
			return "", err
		}
		vaultHolds = v[codexKey(r.Email)] != nil
		if err := check(codexKey(r.Email), vaultHolds); err != nil {
			return "", err
		}
		if err := codexEntryFree(v, codexKey(r.Email)); err != nil {
			return "", err
		}
	} else {
		// Unread, the vault would say it holds nothing, and an older login would be written over a newer.
		v, err := loadVault()
		if err != nil {
			return "", err
		}
		vaultHolds = v[codexKey(r.Email)] != nil
		if err := codexEntryFree(v, codexKey(r.Email)); err != nil {
			return "", err
		}
	}
	home = codexHome(r.Email)
	if isOwnCodexHome(home) {
		return "", fmt.Errorf("%s is the interactive login (~/.codex) and is never written by vibemon", home)
	}
	created := false
	if inFiles() {
		_, statErr := os.Stat(home)
		created = statErr != nil
		if err := os.MkdirAll(home, 0o700); err != nil {
			return "", err
		}
	}
	release, err := lockLogin(home)
	if err != nil {
		return "", err
	}
	// Compared and written under one hold of the lock a refresh takes: a copy of a login the home
	// holds in a later state (a payload posted again after the proxy refreshed) would put a spent
	// refresh token back (review round 4, finding 3). A home whose account the vault no longer
	// holds is no login of anybody's and is replaced.
	overwritten, err := readCodexLogin(home) // the login this adopt writes over, put back when it fails afterwards
	if err != nil {
		// A file that does not read is replaced; a database that does not answer says nothing about
		// what it holds, so nothing is written over it.
		if !errors.Is(err, fs.ErrNotExist) && !inFiles() {
			release()
			return "", err
		}
		overwritten = nil
	}
	if vaultHolds && overwritten != nil && refreshedLater(overwritten, raw) {
		release()
		return "", fmt.Errorf("%w: the vault holds a newer login of %s; nothing was filed", errSuperseded, r.Email)
	}
	if replaced != nil {
		replaced(home, overwritten)
	}
	err = writeCodexLogin(home, raw)
	release()
	if err != nil {
		return "", err
	}
	if created {
		linkConfig(home)
	}
	if overwritten != nil {
		written := home // a failed return empties the named home before this runs
		defer func() {
			if err != nil {
				putBackCodexLogin(written, overwritten, raw)
			}
		}()
	}
	if !locked {
		unlock := lockVault()
		defer unlock()
	}
	v, err := loadVault()
	if err != nil {
		return "", err
	}
	a, u, err := fileCodex(v, home, r) // no second lookup: one that failed now would fail a filing that is done
	if err != nil {
		return "", err
	}
	liftBench(a.UUID, "login rejected")
	cacheUsage(map[string]Usage{a.UUID: u})
	return home, nil
}

// putBackCodexLogin writes held back into the home under its refresh lock, unless what the home
// holds is no longer wrote (a refresh came in between). For an adopt that failed after its write.
func putBackCodexLogin(home string, held, wrote []byte) {
	if !inFiles() {
		return // a shared store keeps the newer login of the same account: no older one goes back
	}
	release, err := lockLogin(home)
	if err != nil {
		log.Printf("vibemon: the login of %s could not be put back: %v", home, err)
		return
	}
	defer release()
	if now, err := readCodexLogin(home); err != nil || !bytes.Equal(now, wrote) {
		return
	}
	if err := writeCodexLogin(home, held); err != nil {
		log.Printf("vibemon: the login of %s could not be put back: %v", home, err)
	}
}

// refreshedLater reports whether the held auth.json was refreshed after the incoming one, by codex's
// last_refresh. One without a readable last_refresh is never the later one; an incoming one without
// any is older than every held one that has it.
func refreshedLater(held, incoming []byte) bool {
	var heldAuth, incomingAuth struct {
		LastRefresh time.Time `json:"last_refresh"`
	}
	if json.Unmarshal(held, &heldAuth) != nil || heldAuth.LastRefresh.IsZero() {
		return false
	}
	_ = json.Unmarshal(incoming, &incomingAuth)
	return heldAuth.LastRefresh.After(incomingAuth.LastRefresh)
}

// appendCodexOrder puts a newly registered account at the end of an explicit Codex priority list, so
// the order accounts were added in is the order exec fills them up in. An empty list, or one with the
// auto slot, holds the account already, balanced; an account already in the list keeps its place.
func appendCodexOrder(key string) {
	_ = updatePrefs(func(p *prefs) error {
		if len(p.CodexOrder) > 0 && !slices.Contains(p.CodexOrder, autoSlot) && !slices.Contains(p.CodexOrder, key) {
			p.CodexOrder = append(p.CodexOrder, key)
		}
		return nil
	})
}
