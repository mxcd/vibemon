package core

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/mxcd/vibemon/internal/state"
)

const (
	ccService    = "Claude Code-credentials"
	vaultService = "vibemon-accounts"
	oauthKey     = "claudeAiOauth"
)

// Account kinds. A Claude account carries Anthropic credentials; a Codex account is a ChatGPT
// login that lives in its own CODEX_HOME and carries no secret here at all.
const (
	kindClaude = "claude"
	kindCodex  = "codex"
)

// OAuth mirrors the claudeAiOauth object inside Claude Code's keychain blob. Field names and
// casing must match exactly — Claude Code reads this back.
type OAuth struct {
	AccessToken           string   `json:"accessToken"`
	RefreshToken          string   `json:"refreshToken"`
	ExpiresAt             int64    `json:"expiresAt,omitempty"`
	RefreshTokenExpiresAt int64    `json:"refreshTokenExpiresAt,omitempty"`
	Scopes                []string `json:"scopes,omitempty"`
	SubscriptionType      string   `json:"subscriptionType,omitempty"`
	RateLimitTier         string   `json:"rateLimitTier,omitempty"`
}

func (o OAuth) expiresSoon() bool {
	if o.ExpiresAt == 0 {
		return true
	}
	return time.UnixMilli(o.ExpiresAt).Before(time.Now().Add(5 * time.Minute))
}

// due reports whether the login is to be refreshed now: shortly before it expires, and without a
// refresh token only once it has, as all that is left then is to say that a person has to sign in.
func (o OAuth) due() bool {
	if o.RefreshToken == "" {
		return o.expired()
	}
	return o.expiresSoon()
}

// expired: past its expiry, or of unknown expiry.
func (o OAuth) expired() bool {
	return o.ExpiresAt == 0 || !time.UnixMilli(o.ExpiresAt).After(time.Now())
}

// Account is one stored identity: a Claude login or a ChatGPT (Codex) one.
type Account struct {
	// ID names this filing of the account, not the account: saveVault gives a new entry one, a login or
	// key replaced under its entry keeps it, and one removed and filed again gets another. Server pools
	// hold these, so a new credential under an old name is in no pool.
	ID       string `json:"id,omitempty"`
	UUID     string `json:"uuid"`
	Email    string `json:"email"`
	Label    string `json:"label"`
	OrgName  string `json:"orgName,omitempty"`
	Plan     string `json:"plan,omitempty"`
	RateTier string `json:"rateTier,omitempty"`
	SeatTier string `json:"seatTier,omitempty"`
	OAuth    OAuth  `json:"oauth"`
	// HeadlessToken is a `claude setup-token` token: inference-only, valid for a year, and what
	// `vibemon exec` hands to child processes. It cannot poll usage or profile (403), so an account
	// added by token alone is identified by the email the user typed.
	HeadlessToken string          `json:"headlessToken,omitempty"`
	UserID        string          `json:"userID,omitempty"`
	OAuthAccount  json.RawMessage `json:"oauthAccount,omitempty"`
	NeedsReauth   bool            `json:"needsReauth,omitempty"`
	// Interrupted: a refresh is open elsewhere and the access token has run out (splitLogins).
	Interrupted bool `json:"interrupted,omitempty"`
	// LoginGeneration is the login NeedsReauth was found on, where the store keeps the logins apart
	// (splitLogins); never set with files.
	LoginGeneration int64     `json:"loginGeneration,omitempty"`
	CapturedAt      time.Time `json:"capturedAt"`
	// Kind is empty on every entry stored before Codex support and reads as claude, so the vault
	// on disk did not change.
	Kind string `json:"kind,omitempty"`
	// APIKey makes the entry an API-key account (vault key key:<name> or codex:key:<name>, Email the
	// name): used by vibemon serve only, never by exec, the desktop proxies or auto-switch.
	APIKey    string  `json:"apiKey,omitempty"`
	BudgetUSD float64 `json:"budgetUsd,omitempty"` // a spend ceiling per UTC month, 0 for none
}

// unsendable says why vibemon serve cannot send with the account, "" when it can (a key always, a
// setup-token always, a login while it needs no new one, a ChatGPT login while its home has one).
func (a *Account) unsendable() string {
	switch {
	case a.APIKey != "":
		return ""
	case a.kind() == kindCodex:
		if codexLoggedIn(codexHome(a.Email)) {
			return ""
		}
		return "not logged in (vibemon codex add --auth-stdin " + a.Email + ")"
	case a.HeadlessToken != "":
		return ""
	case a.OAuth.AccessToken == "":
		return "no login and no token (vibemon capture --stdin, or vibemon add-token)"
	case a.NeedsReauth:
		return "needs a new login (vibemon capture --stdin)"
	}
	return ""
}

func (a *Account) kind() string {
	if a.Kind == "" {
		return kindClaude
	}
	return a.Kind
}

// planLabel renders the subscription in the terms Anthropic bills in: a team seat tier when there
// is one, otherwise the plan name the rate limit tier stands for. Since 10.2026 the plans are Free,
// Pro, Max and Ultra; the API still reports the old tiers, max_5x for Max and max_20x for Ultra.
func (a *Account) planLabel() string {
	if a.APIKey != "" {
		return "API key"
	}
	if a.kind() == kindCodex {
		if a.Plan == "" {
			return "ChatGPT"
		}
		return "ChatGPT · " + a.Plan // the raw plan_type: pro, prolite, plus, team
	}
	if seat := strings.ToLower(a.SeatTier); seat != "" {
		return teamSeatLabel(seat)
	}
	tier := strings.ToLower(a.RateTier)
	switch {
	case strings.Contains(tier, "ultra"), strings.Contains(tier, "max_20x"):
		return "Ultra"
	case strings.Contains(tier, "max_5x"), strings.Contains(tier, "max"):
		return "Max"
	case strings.Contains(tier, "pro"):
		return "Pro"
	case strings.Contains(tier, "zero"), strings.Contains(tier, "free"):
		return "Free"
	}
	// Unknown tier: fall back to the org type rather than invent a label.
	switch strings.ToLower(a.Plan) {
	case "claude_ultra":
		return "Ultra"
	case "claude_max":
		return "Max"
	case "claude_pro":
		return "Pro"
	case "claude_team":
		return "Team"
	case "claude_enterprise":
		return "Enterprise"
	}
	return a.Plan
}

// teamSeatLabel names a Team seat by the tier the profile reports for it.
func teamSeatLabel(seat string) string {
	switch seat {
	case "premium":
		return "Team · Premium seat"
	case "standard":
		return "Team · Standard seat"
	}
	return "Team · " + seat + " seat"
}

// planWeight is how much an account of the plan planLabel names counts in its pool, against the
// other accounts of its kind: the multiple of Pro the API's tiers name (max_5x is Max, max_20x is
// Ultra; MaPa, 04.12.2026). Codex accounts count alike; so does a plan the table does not know.
//
// The team_tier_1 seat is measured, not named: from 04.12. to 10.12.2026 vibemon.mxcd.de metered
// 11 USD at list prices for each percent of its week, and 20 to 24 USD for each of four Ultra
// accounts, so it counts half an Ultra. Counted as 1 beside those four, its reset gave back 1 % of
// the pool where it gives back 11 %. A floor: what the account spends off the server is in its
// percent, not in the metered cost.
// ponytail: a table of guesses from the tier names and one measurement; a measured or published
// ratio per plan replaces it.
func planWeight(kind, plan string) float64 {
	if kind != kindClaude {
		return 1
	}
	switch plan {
	case "Ultra":
		return 20
	case teamSeatLabel("team_tier_1"):
		return 10
	case "Max":
		return 5
	}
	return 1
}

type Vault map[string]*Account

func loadVault() (Vault, error) {
	raw, err := store.Read(state.DocumentVault)
	if err != nil {
		// Only a missing item means "no vault yet", and the store says which that is. Any other failure
		// (locked keychain, prompt denied, unreadable file) must not read as empty: the next save would
		// replace every stored account.
		if errors.Is(err, fs.ErrNotExist) {
			return Vault{}, nil
		}
		return nil, err
	}
	v := Vault{}
	if len(bytes.TrimSpace(raw)) == 0 {
		return v, nil
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("vault is corrupt (%w): discard it with %s and re-run `vibemon capture`",
			err, vaultDiscardHint())
	}
	maps.DeleteFunc(v, func(_ string, a *Account) bool { return a == nil }) // null, written by hand, is no account
	return v, nil
}

func saveVault(v Vault) error {
	v.giveFilingIDs()
	blob, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return store.Write(state.DocumentVault, blob)
}

// giveFilingIDs gives every entry without a filing id one and reports whether any lacked it.
func (v Vault) giveFilingIDs() (gave bool) {
	for _, a := range v {
		if a != nil && a.ID == "" {
			a.ID, gave = uuid.NewString(), true
		}
	}
	return gave
}

func (v Vault) sorted() []*Account {
	out := make([]*Account, 0, len(v))
	for _, a := range v {
		out = append(out, a)
	}
	// Kind first so Claude rows come before Codex ones and each kind forms a group in every list.
	sort.Slice(out, func(i, j int) bool {
		if out[i].kind() != out[j].kind() {
			return out[i].kind() < out[j].kind()
		}
		return out[i].Email < out[j].Email
	})
	return out
}

// --- Claude Code state -------------------------------------------------------

// readCCBlob returns Claude Code's credentials (the keychain item, or .credentials.json on Linux) as
// raw keys so that everything we do not understand, most importantly the mcpOAuth map holding every
// MCP server token, survives a round trip untouched.
func readCCBlob() (map[string]json.RawMessage, error) {
	raw, err := secrets.read(ccService)
	if err != nil {
		return nil, fmt.Errorf("read Claude Code credentials: %w", err)
	}
	blob := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(raw), &blob); err != nil {
		return nil, fmt.Errorf("Claude Code credentials are not valid JSON: %w", err)
	}
	return blob, nil
}

func ccOAuth() (OAuth, error) {
	blob, err := readCCBlob()
	if err != nil {
		return OAuth{}, err
	}
	return oauthFromBlob(blob)
}

func oauthFromBlob(blob map[string]json.RawMessage) (OAuth, error) {
	raw, ok := blob[oauthKey]
	if !ok {
		return OAuth{}, fmt.Errorf("no %s in Claude Code credentials — is Claude Code logged in?", oauthKey)
	}
	var o OAuth
	if err := json.Unmarshal(raw, &o); err != nil {
		return OAuth{}, fmt.Errorf("decode %s: %w", oauthKey, err)
	}
	if o.AccessToken == "" {
		return OAuth{}, fmt.Errorf("%s carries no accessToken", oauthKey)
	}
	return o, nil
}

// swapOAuth replaces only the claudeAiOauth key and re-encodes. Every other key — mcpOAuth above
// all — is copied through as the exact bytes it arrived as. This is the destructive path: getting
// it wrong drops every MCP server token the user has authorised.
func swapOAuth(blob map[string]json.RawMessage, o OAuth) ([]byte, error) {
	encoded, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	next := make(map[string]json.RawMessage, len(blob)+1)
	for k, v := range blob {
		next[k] = v
	}
	next[oauthKey] = encoded
	return json.Marshal(next)
}

// patchClaudeJSON rewrites only oauthAccount and userID, preserving every other key byte-for-byte.
// The file is re-read immediately before writing because live Claude Code sessions rewrite it
// constantly, and it is replaced atomically so a crash mid-write cannot truncate it.
func patchClaudeJSON(a *Account) error {
	path := claudeJSONPath()
	current, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // nothing to patch; Claude Code will recreate it
		}
		return err
	}
	doc := map[string]json.RawMessage{}
	if err := json.Unmarshal(current, &doc); err != nil {
		return fmt.Errorf("%s is not valid JSON: %w", path, err)
	}
	if len(a.OAuthAccount) > 0 {
		doc["oauthAccount"] = a.OAuthAccount
	}
	if a.UserID != "" {
		encoded, err := json.Marshal(a.UserID)
		if err != nil {
			return err
		}
		doc["userID"] = encoded
	}
	next, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, next, 0o600)
}

// writeFileAtomic replaces path with data through a temp file in the same directory, synced before
// the rename, so a reader never sees a half-written file and a crash mid-write leaves either the old
// file or the new one, never a truncated one.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".vibemon-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func readClaudeJSONIdentity() (userID string, oauthAccount json.RawMessage) {
	current, err := os.ReadFile(claudeJSONPath())
	if err != nil {
		return "", nil
	}
	doc := map[string]json.RawMessage{}
	if json.Unmarshal(current, &doc) != nil {
		return "", nil
	}
	json.Unmarshal(doc["userID"], &userID)
	return userID, doc["oauthAccount"]
}

func claudeSessionsRunning() int {
	out, err := exec.Command("/usr/bin/pgrep", "-f", "claude").Output()
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// --- operations --------------------------------------------------------------

// errHeadlessOnly: the account was added by setup-token alone, so there is nothing to poll with.
// Capture a login for the same email and the numbers appear.
var errHeadlessOnly = errors.New("headless token only, no usage: capture a login for this email")

// errAPIKey: an API key has no windows to poll.
var errAPIKey = errors.New("API key: no usage windows")

// findByEmail resolves the user-facing identifier used by every command that takes one. kind ""
// matches any kind but only when the email is unambiguous. The address is matched first and the
// vault key only as a fallback: a token-only Claude account is keyed by its own email, and letting
// that key win would quietly resolve one of two same-email accounts instead of asking which.
func findByEmail(v Vault, kind, email string) (*Account, error) {
	var found *Account
	for _, a := range v {
		if !strings.EqualFold(a.Email, email) || (kind != "" && a.kind() != kind) {
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("%q is both a Claude and a ChatGPT account: say --kind claude or --kind codex", email)
		}
		found = a
	}
	if found != nil {
		return found, nil
	}
	if a, ok := v[email]; ok && (kind == "" || a.kind() == kind) {
		return a, nil
	}
	return nil, fmt.Errorf("no stored account matching %q — run `vibemon list`", email)
}

// addHeadlessToken stores a setup-token on the account matching email, creating a token-only entry
// keyed by the email when no captured login exists yet.
func addHeadlessToken(v Vault, email, token string) (*Account, error) {
	return addHeadlessTokenAs(v, email, token, nil)
}

// Admit decides, under vault.lock and before anything is written, whether a write to the vault key
// may go ahead: exists says whether the vault holds it. vibemon serve's dashboard passes one that
// lets only an account's owner or an admin replace it and claims a new key for the user in the same
// step (review round 1, finding 2); nil admits every write, as the CLI does.
type Admit = func(key string, exists bool) error

func admit(check Admit, key string, exists bool) error {
	if check == nil {
		return nil
	}
	return check(key, exists)
}

// addHeadlessTokenAs is addHeadlessToken with the admission of the key it writes; the caller holds
// vault.lock.
func addHeadlessTokenAs(v Vault, email, token string, check Admit) (*Account, error) {
	token = strings.TrimSpace(token)
	if !strings.HasPrefix(token, "sk-ant-oat") {
		return nil, fmt.Errorf("that does not look like a `claude setup-token` token (expected sk-ant-oat…)")
	}
	email = strings.TrimSpace(email)
	// ':' is what the vault's own keys are told apart by: "codex:<address>" is a ChatGPT login's.
	if !strings.Contains(email, "@") || strings.Contains(email, ":") {
		return nil, fmt.Errorf("%q is not an email address", email)
	}
	a, err := findByEmail(v, kindClaude, email)
	if err != nil {
		key := strings.ToLower(email)
		if err := admit(check, key, v[key] != nil); err != nil {
			return nil, err
		}
		a = &Account{UUID: key, Email: email, Label: email, CapturedAt: time.Now()}
		v[key] = a
	} else if err := admit(check, a.UUID, true); err != nil {
		return nil, err
	}
	a.HeadlessToken = token
	// A fresh token lifts any "token rejected" bench the old one earned.
	liftBench(a.UUID, "token rejected")
	return a, saveVault(v)
}

var keyNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// addKey stores an API key as an account of its own (V7): key:<name> for Anthropic, codex:key:<name>
// for OpenAI. Run again with the same name it replaces the key and lifts the "key rejected" bench
// the old key earned. budget is US dollars per UTC month, 0 for no ceiling, negative to keep the
// stored one.
func addKey(v Vault, kind, name, key string, budget float64) (*Account, error) {
	return addKeyAs(v, kind, name, key, budget, nil)
}

// addKeyAs is addKey with the admission of the key it writes; the caller holds vault.lock.
func addKeyAs(v Vault, kind, name, key string, budget float64, check Admit) (*Account, error) {
	key = strings.TrimSpace(key)
	if strings.IndexFunc(key, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return nil, fmt.Errorf("a key is one line without spaces")
	}
	if !keyNameRE.MatchString(name) || name == autoSlot {
		return nil, fmt.Errorf("%q is not a key name: lower case letters, digits, '.', '_' and '-', at most 63, not %q", name, autoSlot)
	}
	if math.IsNaN(budget) || math.IsInf(budget, 0) {
		return nil, fmt.Errorf("a budget is a number of US dollars")
	}
	vaultKey := "key:" + name
	switch kind {
	case "", kindClaude:
		if strings.HasPrefix(key, "sk-ant-oat") {
			return nil, fmt.Errorf("that is a setup-token: vibemon add-token")
		}
		if !strings.HasPrefix(key, "sk-ant-api") {
			return nil, fmt.Errorf("that does not look like an Anthropic API key (expected sk-ant-api…)")
		}
		kind = ""
	case kindCodex:
		if !strings.HasPrefix(key, "sk-") || strings.HasPrefix(key, "sk-ant-") {
			return nil, fmt.Errorf("that does not look like an OpenAI API key (expected sk-…)")
		}
		vaultKey = codexKey(vaultKey)
	default:
		return nil, fmt.Errorf("unknown --kind %q: claude or codex", kind)
	}
	a, ok := v[vaultKey]
	if err := admit(check, vaultKey, ok); err != nil {
		return nil, err
	}
	if !ok {
		a = &Account{UUID: vaultKey, Email: name, Label: name, Kind: kind, CapturedAt: time.Now()}
		v[vaultKey] = a
	}
	a.APIKey = key
	if budget >= 0 {
		a.BudgetUSD = budget
	}
	liftBench(vaultKey, "key rejected")
	return a, saveVault(v)
}

// capture files whatever account Claude Code is currently logged into away in the vault.
func capture() (*Account, error) {
	unlock := lockVault()
	defer unlock()
	o, err := ccOAuth()
	if err != nil {
		return nil, err
	}
	p, err := fetchProfile(o.AccessToken)
	if err != nil {
		return nil, fmt.Errorf("identify current account: %w", err)
	}
	userID, oauthAccount := readClaudeJSONIdentity()
	return fileLogin(p, o, userID, oauthAccount)
}

// captureFrom files the login of a .credentials.json read from stdin (vibemon capture --stdin): a
// login made in a throwaway directory for a server. Nothing else holds this grant yet, so a token
// about to expire is refreshed once before it is filed. userID and oauthAccount stay empty: a server
// never switches Claude Code. A new login lifts the "login rejected" bench the old one earned.
func captureFrom(raw []byte) (*Account, error) {
	return captureFromAs(raw, nil)
}

// captureFromAs is captureFrom with the admission of the account it files. With a check (the server)
// it never refreshes: the account is known only once the profile answered, and a refresh before that
// would spend the grant whether or not the write is admitted; one after it would spend the sender's
// copy for a write that a transaction which does not commit takes back (review round 5, finding 2).
// So a login inside the refresh window is refused, before vault.lock and again once the profile
// answered, since the lookup may take it across the line (review round 6, finding 3); only the CLI's
// path refreshes.
func captureFromAs(raw []byte, check Admit) (*Account, error) {
	blob := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &blob); err != nil {
		return nil, fmt.Errorf("not a .credentials.json: %w", err)
	}
	o, err := oauthFromBlob(blob)
	if err != nil {
		return nil, err
	}
	// Claude Code's own login on this machine: a second holder of its grant would end it (rule 3).
	if cc, err := ccOAuth(); err == nil && (cc.RefreshToken == o.RefreshToken || cc.AccessToken == o.AccessToken) {
		return nil, errors.New("that is Claude Code's own login on this machine: log in again in a throwaway CLAUDE_CONFIG_DIR and pipe that one in")
	}
	if check != nil && o.expiresSoon() {
		return nil, errExpiresSoon
	}
	var unlock func()
	if check != nil {
		// The server's path fails closed: without vault.lock nothing excludes a refresher.
		if unlock, err = vaultLock(true); err != nil {
			return nil, fmt.Errorf("vault.lock: %w", err)
		}
	} else {
		unlock = lockVault()
	}
	defer unlock()
	// Identify first while the access token still works, so a failure spends nothing. A refresh ends
	// the refresh token it used: from then on the new login is kept even when filing fails.
	var p Profile
	identified := !o.expired()
	if identified {
		if p, err = fetchProfile(o.AccessToken); err != nil {
			return nil, fmt.Errorf("identify the login: %w", err)
		}
		if check != nil && o.expiresSoon() {
			return nil, errExpiresSoon
		}
		// A copy of a login the vault already holds in a later state (a pending file piped in twice,
		// say) would replace the live login with a spent one.
		v, err := loadVault()
		if err != nil {
			return nil, err
		}
		// A dead login in the vault is replaced by anything that works.
		if held := v[p.Account.UUID]; held != nil && !held.NeedsReauth && held.OAuth.ExpiresAt > o.ExpiresAt {
			return nil, fmt.Errorf("%w: the vault holds a newer login of %s; nothing was filed", errSuperseded, held.Email)
		}
		if err := admit(check, p.Account.UUID, v[p.Account.UUID] != nil); err != nil {
			return nil, err
		}
		// fileLogin merges every token-only entry of the same email into this account and deletes it:
		// each of them is written too (review round 2, D).
		for key, existing := range v {
			if key != p.Account.UUID && existing.kind() == kindClaude && strings.EqualFold(existing.Email, p.Account.Email) {
				if err := admit(check, key, true); err != nil {
					return nil, err
				}
			}
		}
	}
	incoming, refreshed := o.RefreshToken, false
	if check == nil && o.expiresSoon() {
		next, err := refreshToken(o.RefreshToken)
		if err != nil {
			return nil, fmt.Errorf("refresh the login: %w", err)
		}
		next.Scopes, next.SubscriptionType, next.RateLimitTier = o.Scopes, o.SubscriptionType, o.RateLimitTier
		o, refreshed = next, true
	}
	if !identified {
		if p, err = fetchProfile(o.AccessToken); err != nil {
			return nil, keepPending(o, fmt.Errorf("identify the login: %w", err))
		}
	}
	a, err := fileLogin(p, o, "", nil)
	if err != nil {
		if refreshed {
			return nil, keepPending(o, err)
		}
		return nil, err
	}
	liftBench(a.UUID, "login rejected")
	dropPending(incoming, a.OAuth.RefreshToken)
	return a, nil
}

// errExpiresSoon: the server's path refuses a login it would have to refresh.
var errExpiresSoon = errors.New("that login has expired or expires within 5 minutes: refresh it first (vibemon usage refreshes a parked login) and send it again")

// errSuperseded: the vault holds a newer login of the same account.
var errSuperseded = errors.New("superseded")

// errKeptPending: a refreshed login could not be filed and went into a pending file of its own.
var errKeptPending = errors.New("kept for vibemon capture --pending")

// pendingFiles lists the pending logins, the one that expires first first, so that filing them in
// order leaves the newest of an account in the vault.
func pendingFiles() []string {
	files, _ := filepath.Glob(filepath.Join(stateDir(), "capture-pending-*.json"))
	expires := map[string]int64{}
	for _, path := range files {
		if o, err := readPending(path); err == nil {
			expires[path] = o.ExpiresAt
		}
	}
	slices.SortStableFunc(files, func(a, b string) int { return cmp.Compare(expires[a], expires[b]) })
	return files
}

func readPending(path string) (OAuth, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return OAuth{}, err
	}
	var blob struct {
		O OAuth `json:"claudeAiOauth"`
	}
	err = json.Unmarshal(raw, &blob)
	return blob.O, err
}

// keepPending saves a refreshed login that could not be filed, so the spent refresh token's
// successor is not lost. Each gets a file of its own: every one of them spent a refresh token.
func keepPending(o OAuth, cause error) error {
	blob, err := json.Marshal(map[string]OAuth{oauthKey: o})
	if err == nil {
		err = os.MkdirAll(stateDir(), 0o700)
	}
	var f *os.File
	if err == nil {
		f, err = os.CreateTemp(stateDir(), "capture-pending-*.json") // 0600
	}
	if err == nil {
		_, err = f.Write(blob)
		if err == nil {
			err = f.Sync()
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil {
		return fmt.Errorf("%w; the refreshed login could not be kept either (%v): log in again", cause, err)
	}
	return fmt.Errorf("%w; the login was refreshed and is %w in %s", cause, errKeptPending, f.Name())
}

// dropPending deletes the pending files that hold one of these refresh tokens: their login is filed.
func dropPending(refreshTokens ...string) {
	for _, path := range pendingFiles() {
		if o, err := readPending(path); err == nil && o.RefreshToken != "" && slices.Contains(refreshTokens, o.RefreshToken) {
			os.Remove(path)
		}
	}
}

// capturePending files every pending login (vibemon capture --pending): the way back in for a server
// whose image has no shell to pipe a file with. A file whose login was filed is deleted; one whose
// login was refreshed again into a new pending file is deleted too, its refresh token is spent.
func capturePending() (filed []*Account, err error) {
	files := pendingFiles()
	if len(files) == 0 {
		return nil, errors.New("no pending login")
	}
	// A file that can never be filed is deleted with a line that says why, or it would fail every run.
	var errs []error
	for _, path := range files {
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			errs = append(errs, readErr)
			continue
		}
		if o, perr := readPending(path); perr != nil || o.AccessToken == "" {
			os.Remove(path)
			fmt.Fprintf(os.Stderr, "vibemon: %s holds no login and was deleted\n", path)
			continue
		}
		a, err := captureFrom(raw)
		switch {
		case err == nil:
			filed = append(filed, a)
		case errors.Is(err, errKeptPending):
			os.Remove(path) // refreshed again into a new file: this one's refresh token is spent
			errs = append(errs, err)
		case errors.Is(err, errSuperseded):
			os.Remove(path)
			fmt.Fprintf(os.Stderr, "vibemon: %s was superseded (%v) and was deleted\n", path, err)
		case errors.Is(err, errNeedsReauth):
			os.Remove(path)
			fmt.Fprintf(os.Stderr, "vibemon: the login in %s is dead (%v) and was deleted: log in again\n", path, err)
		default:
			errs = append(errs, fmt.Errorf("%s: %w", path, err))
		}
	}
	return filed, errors.Join(errs...)
}

// liftBench drops key's bench when its reason starts with prefix: a new credential ends the bench
// its predecessor earned.
func liftBench(key, prefix string) {
	_, _ = updateFleet(func(st *fleetState) {
		if b, ok := st.Bench[key]; ok && strings.HasPrefix(b.Reason, prefix) {
			delete(st.Bench, key)
		}
	})
}

// fileLogin stores the Claude login o of the account p names in the vault. An empty userID or
// oauthAccount keeps what the entry has: a switch patches ~/.claude.json from them. The caller
// holds lockVault.
func fileLogin(p Profile, o OAuth, userID string, oauthAccount json.RawMessage) (*Account, error) {
	label := p.Account.DisplayName
	if label == "" {
		label = p.Account.Email
	}
	a := &Account{
		UUID:         p.Account.UUID,
		Email:        p.Account.Email,
		Label:        label,
		OrgName:      p.Organization.Name,
		Plan:         p.Organization.OrganizationType,
		RateTier:     p.Organization.RateLimitTier,
		SeatTier:     p.Organization.SeatTier,
		OAuth:        o,
		UserID:       userID,
		OAuthAccount: oauthAccount,
		CapturedAt:   time.Now(),
	}
	v, err := loadVault()
	if err != nil {
		return nil, err
	}
	// A second sign-in is the same filing.
	refiled := v[a.UUID] != nil
	if refiled {
		a.ID = v[a.UUID].ID
	}
	// A login capture for an email that was previously added by token alone: keep the token, drop
	// the stub so the account exists once, under its real UUID. The stub's filing goes on in the
	// login; merged into a login filed before, the login keeps its own.
	var merged []string // the entries that go, their logins with them
	for key, existing := range v {
		// A Codex account may share the email; it is a different login and must survive untouched.
		if existing.kind() == kindClaude && strings.EqualFold(existing.Email, a.Email) {
			a.HeadlessToken = existing.HeadlessToken
			if !refiled && existing.OAuth.AccessToken == "" {
				a.ID = existing.ID
			}
			if a.UserID == "" {
				a.UserID = existing.UserID
			}
			if len(a.OAuthAccount) == 0 {
				a.OAuthAccount = existing.OAuthAccount
			}
			if key != a.UUID {
				delete(v, key)
				migrateAccountKey(key, a.UUID)
				merged = append(merged, key)
			}
		}
	}
	v[a.UUID] = a
	// An entry filed without a login leaves a stored one as it is.
	if o.AccessToken != "" {
		if err := fileClaudeLogin(a.UUID, o); err != nil {
			return nil, err
		}
	}
	// Their logins go before the entries: after a failure they are still there, and filing again finds
	// them.
	for _, key := range merged {
		if err := store.RemoveLogin(key); err != nil {
			return nil, err
		}
	}
	if err := saveVault(v); err != nil {
		return nil, err
	}
	return a, nil
}

// activeUUID reports which stored account Claude Code is currently using. The access token is
// the exact match, but Claude Code refreshes its own tokens, so the vault's copy goes stale within
// hours; the identity ~/.claude.json records then says which account it is. Without this fallback
// the active account looked parked and got refreshed from here, which rule 3 forbids.
func activeUUID(v Vault) string {
	o, err := ccOAuth()
	if err != nil {
		return ""
	}
	return activeKeyOf(v, o)
}

// activeKeyOf is activeUUID for Claude Code's credentials o as already read. "" is a login the vault
// does not hold, or one ~/.claude.json does not name.
func activeKeyOf(v Vault, o OAuth) string {
	for uuid, a := range v {
		if a.OAuth.AccessToken == o.AccessToken {
			return uuid
		}
	}
	_, raw := readClaudeJSONIdentity()
	var id struct {
		AccountUUID string `json:"accountUuid"`
	}
	if json.Unmarshal(raw, &id) == nil {
		if _, ok := v[id.AccountUUID]; ok {
			return id.AccountUUID
		}
	}
	return ""
}

// switchTo makes target the account Claude Code will use on its next start.
func switchTo(v Vault, uuid string) error {
	target, ok := v[uuid]
	if !ok {
		return fmt.Errorf("no stored account with uuid %s", uuid)
	}
	if target.APIKey != "" {
		return fmt.Errorf("%s is an API key, used by vibemon serve only; Claude Code cannot log into it", target.Email)
	}
	if target.kind() == kindCodex {
		return fmt.Errorf("%s is a ChatGPT account; Claude Code cannot log into it", target.Email)
	}
	if target.OAuth.AccessToken == "" {
		return fmt.Errorf("%s has a headless token only; Claude Code's own login needs a full-scope token, so run `claude auth login` and capture it", target.Email)
	}
	blob, err := readCCBlob()
	if err != nil {
		return err
	}
	original, err := secrets.read(ccService)
	if err != nil {
		return err
	}

	// Claude Code refreshes the outgoing account's tokens behind our back; re-capture them before
	// they are overwritten, or the vault keeps a refresh token that is already dead.
	if outgoing, err := oauthFromBlob(blob); err == nil {
		if id := activeUUID(v); id != "" && id != uuid {
			v[id].OAuth = outgoing
		}
	}

	next, err := swapOAuth(blob, target.OAuth)
	if err != nil {
		return err
	}
	if err := secrets.write(ccService, string(next)); err != nil {
		// write verifies before returning, so a failure here means the item may be in an unknown
		// state. Put back exactly what was there.
		if restoreErr := secrets.write(ccService, original); restoreErr != nil {
			return fmt.Errorf("switch failed (%w) AND restore failed (%v) — run `claude /login`", err, restoreErr)
		}
		return fmt.Errorf("switch failed, previous credentials restored: %w", err)
	}
	if err := patchClaudeJSON(target); err != nil {
		return fmt.Errorf("credentials switched but ~/.claude.json patch failed: %w", err)
	}
	return saveVault(v)
}

// forget drops an account from the vault. Claude Code's own credentials are untouched: forgetting
// the account you are signed into only means vibemon stops tracking it, not that you are logged out.
func forget(v Vault, uuid string) error {
	a, ok := v[uuid]
	if !ok {
		return fmt.Errorf("no stored account with uuid %s", uuid)
	}
	// A ChatGPT login stays in its home, where deleting it is the user's logout.
	if a.kind() == kindClaude && a.OAuth.AccessToken != "" {
		if err := store.RemoveLogin(uuid); err != nil {
			return err
		}
	}
	delete(v, uuid)
	if len(v) == 0 {
		// An empty map would round-trip as "{}", which loadVault reads back fine, but dropping the
		// item entirely leaves no stale secret sitting in the keychain or on disk. A delete that
		// fails must say so: the forgotten account's refresh token would still be there.
		return dropVault()
	}
	return saveVault(v)
}

// usageFor fetches usage for one account, refreshing parked tokens as needed. The active account is
// never refreshed here: Claude Code owns those tokens and rotation could log the user out (rule 3).
// Claude Code refreshes its token only when it next sends a request, so the active account's token
// may well have expired while it sat idle: then nothing is asked, and a 401 counts as a dead login
// only for a token that is still the keychain's and has not expired (activeLoginDead).
func usageFor(v Vault, a *Account, isActive bool) (Usage, error) {
	if a.APIKey != "" {
		return Usage{}, errAPIKey
	}
	if a.kind() == kindCodex {
		return codexUsageFor(a)
	}
	if a.OAuth.AccessToken == "" {
		return Usage{}, errHeadlessOnly
	}
	if isActive {
		if o, err := ccOAuth(); err == nil {
			a.OAuth = o
			if o.ExpiresAt != 0 && o.expired() {
				return Usage{}, errLoginTokenExpired
			}
		}
	} else if err := refreshParked(v, a); err != nil {
		return Usage{}, err
	}
	u, err := fetchUsage(a.OAuth.AccessToken)
	if err != nil {
		if errors.Is(err, errNeedsReauth) {
			if isActive && !activeLoginDead(a.OAuth.AccessToken) {
				return Usage{}, errLoginTokenExpired
			}
			a.NeedsReauth = true
		}
		return Usage{}, err
	}
	a.NeedsReauth = false
	return u, nil
}

// errLoginTokenExpired: the active account's token expired while Claude Code sat idle, or changed
// under the poll. Ask later; it is no reason to think the login dead.
var errLoginTokenExpired = errors.New("Claude Code's token has expired; it refreshes it with its next request")

// activeLoginDead reports whether upstream rejecting token says the active account's login is dead:
// only when token is still what the keychain holds and has not expired. One Claude Code refreshed
// meanwhile, or one past its expiry, says nothing about the login.
func activeLoginDead(token string) bool {
	o, err := ccOAuth()
	return err == nil && o.AccessToken == token && !(o.ExpiresAt != 0 && o.expired())
}

// refreshParked renews a parked account's token once it is about to expire and stores it in v. Never
// for the active account (rule 3), and only under lockVault: two refreshes of one refresh token race
// its rotation.
func refreshParked(v Vault, a *Account) error {
	if !a.OAuth.due() {
		return nil
	}
	return refreshLogin(v, a)
}

// refreshLogin renews a's login now and stores it in v; the caller holds lockVault. refreshParked
// asks for it near expiry, the auth proxy for a parked token upstream has just rejected
// (refreshForSession); never for the active account (rule 3).
func refreshLogin(v Vault, a *Account) error {
	var refreshed OAuth
	err := refreshStored(a.UUID, func(body []byte) ([]byte, string, error) {
		var held OAuth
		if err := json.Unmarshal(body, &held); err != nil {
			return nil, "", fmt.Errorf("the stored login of %s does not parse: %w", a.Email, err)
		}
		if held.AccessToken != a.OAuth.AccessToken {
			refreshed = held // renewed meanwhile: its result is used
			return body, "", nil
		}
		if held.RefreshToken == "" {
			return nil, "", refusedLogin{fmt.Errorf("%s has no refresh token: %w", a.Email, errNeedsReauth)}
		}
		next, err := refreshToken(held.RefreshToken)
		observeRefresh(kindClaude, err)
		if err != nil {
			return nil, "", judged(err)
		}
		next.Scopes = held.Scopes
		next.SubscriptionType = held.SubscriptionType
		next.RateLimitTier = held.RateLimitTier
		refreshed = next
		rotated := next.RefreshToken
		if rotated == held.RefreshToken {
			rotated = "" // the provider sent none
		}
		body, err = json.Marshal(next)
		return body, rotated, err
	})
	if err != nil {
		err = refreshFailure(err)
		// Only a rejected grant flips this on, and it is stored at once, so a switch that passes
		// the account over does not ask the token endpoint again on every poll. A throttle or a
		// network blip says nothing about whether the account is still good, and must not clear a
		// flag already raised.
		if errors.Is(err, errNeedsReauth) {
			a.NeedsReauth = true
			_ = saveVault(v)
		}
		return err
	}
	a.OAuth = refreshed
	a.NeedsReauth = false
	return saveVault(v)
}

// refreshMetrics, set by vibemon serve, counts every call at a token endpoint, whoever made it (the
// request path or the poll): vibemon_refresh_total.
var refreshMetrics atomic.Pointer[metrics]

func observeRefresh(harness string, err error) {
	m := refreshMetrics.Load()
	if m == nil {
		return
	}
	outcome := "ok"
	switch {
	case errors.Is(err, errNeedsReauth):
		outcome = "rejected"
	case err != nil:
		outcome = "failed"
	}
	m.inc("vibemon_refresh_total", "harness", harness, "outcome", outcome)
}

var errNoClaudeAccount = errors.New("no other Claude account is usable")

// takeOver makes the first of cands Claude Code's account, cands being a switch pick in order, and
// from the active account. It stops at from, which nothing after it outranks, and returns nil then.
// A parked token about to expire is refreshed before it goes in, so the first request on it does not
// bounce off a 401; one whose login is dead is passed over. A refresh that fails for any other reason
// (a throttle, the network) says nothing about the login (rule 4): a token that has not expired yet
// goes in as it is, and Claude Code refreshes it once it is the active one.
func takeOver(v Vault, from string, cands []candidate) (*Account, error) {
	for _, c := range cands {
		a := c.Account
		if a.UUID == from {
			return nil, nil
		}
		if err := refreshParked(v, a); err != nil && (errors.Is(err, errNeedsReauth) || a.OAuth.expired()) {
			log.Printf("vibemon: not switching to %s: %v", a.Email, err)
			continue
		}
		if err := switchTo(v, a.UUID); err != nil {
			return nil, err
		}
		recordLogin(a.UUID, false)
		return a, nil
	}
	return nil, errNoClaudeAccount
}
