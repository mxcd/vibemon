package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A realistic Claude Code blob: the oauth object we replace, plus MCP server tokens that must not
// be touched, plus an unknown future key we have never seen.
const ccBlobFixture = `{
  "claudeAiOauth": {
    "accessToken": "OLD-ACCESS",
    "refreshToken": "OLD-REFRESH",
    "expiresAt": 1784944325443,
    "refreshTokenExpiresAt": 1787536325443,
    "scopes": ["user:inference", "user:profile"],
    "subscriptionType": "max",
    "rateLimitTier": "default_claude_max_20x"
  },
  "mcpOAuth": {
    "internal-docs|1d80f372de5ef0b9": {
      "serverName": "internal-docs",
      "serverUrl": "https://mcp.example.com",
      "accessToken": "MCP-TOKEN-A",
      "clientId": "client-a",
      "discoveryState": {"oauthMetadataFound": true}
    },
    "plugin:example:Tracker|0103109044858fae": {
      "serverName": "Ironclad",
      "accessToken": "MCP-TOKEN-B",
      "redirectUri": "http://localhost:1455/callback"
    }
  },
  "someFutureKey": {"nested": [1, 2, 3]}
}`

// The destructive path. Overwriting the blob wholesale would silently drop every MCP server token
// the user has authorised, and they would only find out next time a connector failed.
func TestSwapOAuthPreservesEverythingElse(t *testing.T) {
	var before map[string]json.RawMessage
	if err := json.Unmarshal([]byte(ccBlobFixture), &before); err != nil {
		t.Fatalf("fixture is not valid JSON: %v", err)
	}

	next, err := swapOAuth(before, OAuth{
		AccessToken:  "NEW-ACCESS",
		RefreshToken: "NEW-REFRESH",
		ExpiresAt:    1799999999999,
		Scopes:       []string{"user:inference"},
	})
	if err != nil {
		t.Fatalf("swapOAuth: %v", err)
	}

	var after map[string]json.RawMessage
	if err := json.Unmarshal(next, &after); err != nil {
		t.Fatalf("swapOAuth produced invalid JSON: %v", err)
	}

	if len(after) != len(before) {
		t.Fatalf("key count changed: %d -> %d", len(before), len(after))
	}
	// Re-encoding may reformat whitespace; what must not change is the data. Compare compacted.
	for k, want := range before {
		if k == oauthKey {
			continue
		}
		got, ok := after[k]
		if !ok {
			t.Fatalf("key %q was dropped", k)
		}
		var wantBuf, gotBuf bytes.Buffer
		if err := json.Compact(&wantBuf, want); err != nil {
			t.Fatalf("compact %q (before): %v", k, err)
		}
		if err := json.Compact(&gotBuf, got); err != nil {
			t.Fatalf("compact %q (after): %v", k, err)
		}
		if gotBuf.String() != wantBuf.String() {
			t.Errorf("key %q was altered:\n before: %s\n  after: %s", k, wantBuf.String(), gotBuf.String())
		}
	}

	// And the swap actually happened.
	o, err := oauthFromBlob(after)
	if err != nil {
		t.Fatalf("oauthFromBlob after swap: %v", err)
	}
	if o.AccessToken != "NEW-ACCESS" || o.RefreshToken != "NEW-REFRESH" {
		t.Errorf("oauth not swapped: got %+v", o)
	}

	// Spot-check that a nested MCP token survived verbatim, not just that the bytes matched.
	var mcp map[string]struct {
		AccessToken string `json:"accessToken"`
	}
	if err := json.Unmarshal(after["mcpOAuth"], &mcp); err != nil {
		t.Fatalf("mcpOAuth unreadable after swap: %v", err)
	}
	if mcp["internal-docs|1d80f372de5ef0b9"].AccessToken != "MCP-TOKEN-A" {
		t.Error("MCP token A did not survive the swap")
	}
	if mcp["plugin:example:Tracker|0103109044858fae"].AccessToken != "MCP-TOKEN-B" {
		t.Error("MCP token B did not survive the swap")
	}
}

func TestOAuthFromBlobRejectsGarbage(t *testing.T) {
	for name, blob := range map[string]string{
		"missing key": `{"mcpOAuth":{}}`,
		"empty token": `{"claudeAiOauth":{"accessToken":"","refreshToken":"r"}}`,
		"wrong shape": `{"claudeAiOauth":"not-an-object"}`,
	} {
		var m map[string]json.RawMessage
		if err := json.Unmarshal([]byte(blob), &m); err != nil {
			t.Fatalf("%s: bad fixture: %v", name, err)
		}
		if _, err := oauthFromBlob(m); err == nil {
			t.Errorf("%s: expected an error, got none", name)
		}
	}
}

const usageFixture = `{
  "five_hour": {"utilization": 7.0, "resets_at": "2026-07-24T20:10:00.604452+00:00"},
  "seven_day": {"utilization": 25.0, "resets_at": "2026-07-28T15:00:00.604497+00:00"},
  "limits": [
    {"kind":"session","group":"session","percent":7,"severity":"normal","resets_at":"2026-07-24T20:10:00.604452+00:00","is_active":false},
    {"kind":"weekly_all","group":"weekly","percent":25,"severity":"normal","resets_at":"2026-07-28T15:00:00.604497+00:00","is_active":false},
    {"kind":"weekly_scoped","group":"weekly","percent":45,"severity":"warning","resets_at":"2026-07-28T15:00:00.604766+00:00","is_active":true,
     "scope":{"model":{"display_name":"Fable"}}}
  ]
}`

func TestNormalizePrefersLimits(t *testing.T) {
	var r usageResponse
	if err := json.Unmarshal([]byte(usageFixture), &r); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	u := r.normalize(time.Now())

	if u.Session.Percent != 7 {
		t.Errorf("session: want 7, got %v", u.Session.Percent)
	}
	if u.Weekly.Percent != 25 {
		t.Errorf("weekly: want 25, got %v", u.Weekly.Percent)
	}
	if u.Scoped == nil {
		t.Fatal("scoped limit was dropped")
	}
	if u.Scoped.Label != "Fable" || u.Scoped.Percent != 45 || u.Scoped.Severity != "warning" {
		t.Errorf("scoped: got %+v", *u.Scoped)
	}
	if u.Session.ResetsAt == nil || u.Weekly.ResetsAt == nil {
		t.Error("reset timestamps were not parsed")
	}
}

// Older or degraded responses may carry no limits array at all.
func TestNormalizeFallsBackToFlatWindows(t *testing.T) {
	var r usageResponse
	if err := json.Unmarshal([]byte(`{
	  "five_hour": {"utilization": 61.5, "resets_at": "2026-07-24T20:10:00Z"},
	  "seven_day": {"utilization": 88.0, "resets_at": "2026-07-28T15:00:00Z"},
	  "limits": []
	}`), &r); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	u := r.normalize(time.Now())
	if u.Session.Percent != 61.5 {
		t.Errorf("session fallback: want 61.5, got %v", u.Session.Percent)
	}
	if u.Weekly.Percent != 88 {
		t.Errorf("weekly fallback: want 88, got %v", u.Weekly.Percent)
	}
	if u.Scoped != nil {
		t.Errorf("no scoped limit expected, got %+v", *u.Scoped)
	}
	if u.Session.ResetsAt == nil {
		t.Error("session reset not parsed in fallback path")
	}
}

// When several scoped limits are present, the one actually in play wins over a higher idle one.
func TestNormalizePicksActiveScopedLimit(t *testing.T) {
	var r usageResponse
	if err := json.Unmarshal([]byte(`{"limits":[
	  {"kind":"weekly_scoped","group":"weekly","percent":90,"is_active":false,"scope":{"model":{"display_name":"Opus"}}},
	  {"kind":"weekly_scoped","group":"weekly","percent":45,"is_active":true,"scope":{"model":{"display_name":"Fable"}}}
	]}`), &r); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	u := r.normalize(time.Now())
	if u.Scoped == nil || u.Scoped.Label != "Fable" {
		t.Errorf("want the active scoped limit (Fable), got %+v", u.Scoped)
	}
}

func TestExpiresSoon(t *testing.T) {
	if !(OAuth{}).expiresSoon() {
		t.Error("a zero expiry must count as expiring")
	}
	if !(OAuth{ExpiresAt: time.Now().Add(time.Minute).UnixMilli()}).expiresSoon() {
		t.Error("one minute out must count as expiring soon")
	}
	if (OAuth{ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}).expiresSoon() {
		t.Error("an hour out must not count as expiring soon")
	}
}

// An email can name both a Claude and a ChatGPT account; picking the wrong one would attach a
// setup-token to a login that cannot use it.
func TestFindByEmailAcrossKinds(t *testing.T) {
	v := Vault{
		"uuid-1":       {UUID: "uuid-1", Email: "a@x.io"},
		"codex:a@x.io": {UUID: "codex:a@x.io", Email: "a@x.io", Kind: kindCodex},
	}
	if _, err := findByEmail(v, "", "a@x.io"); err == nil {
		t.Error("an ambiguous email must be an error, not a coin flip")
	}
	a, err := findByEmail(v, kindCodex, "a@x.io")
	if err != nil || a.UUID != "codex:a@x.io" {
		t.Errorf("--kind codex must resolve the Codex entry, got %+v %v", a, err)
	}
	a, err = findByEmail(v, kindClaude, "A@X.IO")
	if err != nil || a.UUID != "uuid-1" {
		t.Errorf("--kind claude must resolve the Claude entry, got %+v %v", a, err)
	}
	if a, err := findByEmail(v, "", "codex:a@x.io"); err != nil || a.Kind != kindCodex {
		t.Errorf("the vault key itself must always resolve, got %+v %v", a, err)
	}

	// A token-only Claude account is keyed by its own email. That key must not win over the
	// ambiguity: `remove a@x.io` would silently forget one of the two.
	stub := Vault{
		"a@x.io":       {UUID: "a@x.io", Email: "a@x.io", HeadlessToken: "sk-ant-oat01-a"},
		"codex:a@x.io": {UUID: "codex:a@x.io", Email: "a@x.io", Kind: kindCodex},
	}
	if a, err := findByEmail(stub, "", "a@x.io"); err == nil {
		t.Errorf("the email is ambiguous and must be an error, got %+v", a)
	}
	if a, err := findByEmail(stub, kindClaude, "a@x.io"); err != nil || a.UUID != "a@x.io" {
		t.Errorf("--kind claude must still resolve the stub, got %+v %v", a, err)
	}
}

// The vault is shared with accounts stored before Codex existed; their JSON must not change.
func TestVaultRoundTripKeepsClaudeEntriesUnchanged(t *testing.T) {
	raw, err := json.Marshal(Vault{"uuid-1": {UUID: "uuid-1", Email: "a@x.io", OAuth: OAuth{AccessToken: "t"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"kind"`, `"apiKey"`, `"budgetUsd"`} {
		if bytes.Contains(raw, []byte(field)) {
			t.Errorf("a Claude entry gained a %s field on disk: %s", field, raw)
		}
	}
}

func TestAddKey(t *testing.T) {
	sandbox(t)
	v := Vault{}
	for _, tc := range []struct{ kind, name, key, want string }{
		{"", "Upper", "sk-ant-api03-x", "not a key name"},
		{"", "-dash", "sk-ant-api03-x", "not a key name"},
		{"", "auto", "sk-ant-api03-x", "not a key name"},
		{"", "a@x.io", "sk-ant-api03-x", "not a key name"},
		{"", strings.Repeat("a", 64), "sk-ant-api03-x", "not a key name"},
		{"", "ok", "sk-ant-oat01-x", "that is a setup-token: vibemon add-token"},
		{"", "ok", "sk-proj-x", "Anthropic API key"},
		{kindCodex, "ok", "sk-ant-api03-x", "OpenAI API key"},
		{kindCodex, "ok", "pk-x", "OpenAI API key"},
		{"gemini", "ok", "sk-x", "unknown --kind"},
	} {
		if _, err := addKey(v, tc.kind, tc.name, tc.key, 0); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("addKey(%q, %q, %q): want %q, got %v", tc.kind, tc.name, tc.key, tc.want, err)
		}
	}
	if len(v) != 0 {
		t.Fatalf("a refused key must store nothing: %v", v)
	}

	a, err := addKey(v, kindClaude, "anthropic-1", " sk-ant-api03-one\n", 200)
	if err != nil {
		t.Fatal(err)
	}
	if a.UUID != "key:anthropic-1" || a.Email != "anthropic-1" || a.kind() != kindClaude || a.Kind != "" ||
		a.APIKey != "sk-ant-api03-one" || a.BudgetUSD != 200 || a.planLabel() != "API key" {
		t.Errorf("anthropic key stored as %+v", a)
	}
	o, err := addKey(v, kindCodex, "openai.1", "sk-proj-one", 0)
	if err != nil {
		t.Fatal(err)
	}
	if o.UUID != "codex:key:openai.1" || o.kind() != kindCodex || keyKind(o.UUID) != kindCodex {
		t.Errorf("openai key stored as %+v", o)
	}

	// The same name again replaces the key and lifts the bench the old key earned, nothing else.
	updateFleet(func(st *fleetState) {
		st.Bench["key:anthropic-1"] = benchEntry{Until: time.Now().Add(time.Hour), Reason: "key rejected: replace with vibemon add-key"}
		st.Bench["codex:key:openai.1"] = benchEntry{Until: time.Now().Add(time.Hour), Reason: "usage limit"}
	})
	if _, err := addKey(v, "", "anthropic-1", "sk-ant-api03-two", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := addKey(v, kindCodex, "openai.1", "sk-proj-two", 0); err != nil {
		t.Fatal(err)
	}
	saved, err := loadVault()
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 2 || saved["key:anthropic-1"].APIKey != "sk-ant-api03-two" || saved["key:anthropic-1"].BudgetUSD != 0 {
		t.Errorf("replace: vault is %+v", saved)
	}
	st := readFleet()
	if _, ok := st.benched("key:anthropic-1"); ok {
		t.Error("a new key must lift its key rejected bench")
	}
	if _, ok := st.benched("codex:key:openai.1"); !ok {
		t.Error("a usage-limit bench is not the key's fault and must stay")
	}
	// Inner white space or control characters, a budget that is no number: refused.
	for _, k := range []string{"sk-ant-api03-a\nsk-ant-api03-b", "sk-ant-api03-a b", "sk-ant-api03-a\x00"} {
		if _, err := addKey(saved, "", "anthropic-1", k, -1); err == nil {
			t.Errorf("key %q must be refused", k)
		}
	}
	for _, b := range []float64{math.NaN(), math.Inf(1)} {
		if _, err := addKey(saved, "", "anthropic-1", "sk-ant-api03-ok", b); err == nil {
			t.Errorf("budget %v must be refused", b)
		}
	}
	// A negative budget (no --budget) keeps the stored one; 0 clears it.
	addKey(saved, "", "anthropic-1", "sk-ant-api03-three", 75)
	if a, _ := addKey(saved, "", "anthropic-1", "sk-ant-api03-four", -1); a.BudgetUSD != 75 {
		t.Errorf("a key replaced without --budget lost its budget: %v", a.BudgetUSD)
	}
	if a, _ := addKey(saved, "", "anthropic-1", "sk-ant-api03-four", 0); a.BudgetUSD != 0 {
		t.Errorf("--budget 0 must clear: %v", a.BudgetUSD)
	}
	if err := switchTo(saved, "key:anthropic-1"); err == nil || !strings.Contains(err.Error(), "API key") {
		t.Errorf("a key is no switch target: %v", err)
	}
	// Nobody but serve sends with a key.
	if _, err := usageFor(saved, saved["codex:key:openai.1"], false); !errors.Is(err, errAPIKey) || saved["codex:key:openai.1"].NeedsReauth {
		t.Errorf("a key account has nothing to poll and is no dead login: %v", err)
	}
}

// profileServer stands in for /api/oauth/profile: it names the owner of any token as the account.
// It answers with *status when that is set to anything but 200.
func profileServer(t *testing.T, uuid, email string) (*[]string, *int) {
	t.Helper()
	var seen []string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		fmt.Fprintf(w, `{"account":{"uuid":%q,"email":%q},"organization":{"organization_type":"claude_max","rate_limit_tier":"default_claude_max_20x"}}`, uuid, email)
	}))
	t.Cleanup(srv.Close)
	old := profileURL
	profileURL = srv.URL
	t.Cleanup(func() { profileURL = old })
	return &seen, &status
}

func TestCaptureFromStdin(t *testing.T) {
	sandbox(t)
	seen, profileStatus := profileServer(t, "u-1", "srv@x.io")
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		// Each later login expires a second later, so "newer" never ties within a millisecond.
		fmt.Fprintf(w, `{"access_token":"FRESH%d","refresh_token":"R%d","expires_in":%d}`, calls, calls+1, 28800+calls)
	}))
	defer srv.Close()
	old := tokenURL
	tokenURL = srv.URL
	defer func() { tokenURL = old }()
	login := func(access, refresh string, expires time.Time) []byte {
		return []byte(fmt.Sprintf(`{"claudeAiOauth":{"accessToken":%q,"refreshToken":%q,"expiresAt":%d,"scopes":["user:inference"]}}`,
			access, refresh, expires.UnixMilli()))
	}

	if _, err := captureFrom([]byte(`not json`)); err == nil {
		t.Error("garbage must be refused")
	}
	if _, err := captureFrom([]byte(`{"mcpOAuth":{}}`)); err == nil {
		t.Error("a file without claudeAiOauth must be refused")
	}

	// A token-only stub of the same email exists, and the login was benched as rejected.
	v := Vault{"srv@x.io": {UUID: "srv@x.io", Email: "srv@x.io", HeadlessToken: "sk-ant-oat01-t",
		UserID: "user-1", OAuthAccount: json.RawMessage(`{"accountUuid":"u-1"}`)}}
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	updateFleet(func(st *fleetState) {
		st.Bench["u-1"] = benchEntry{Until: time.Now().Add(time.Hour), Reason: "login rejected: vibemon capture --stdin"}
	})

	// An expiring login is identified with the token it has, then refreshed once before it is filed;
	// the stub's token and the identity ~/.claude.json gets on a switch are kept.
	a, err := captureFrom(login("A1", "R1", time.Now().Add(time.Minute)))
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || a.OAuth.AccessToken != "FRESH1" || a.OAuth.RefreshToken != "R2" || len(a.OAuth.Scopes) != 1 ||
		(*seen)[len(*seen)-1] != "Bearer A1" {
		t.Errorf("an expiring login must be identified, then refreshed: calls %d, %+v", calls, a.OAuth)
	}
	saved, _ := loadVault()
	got := saved["u-1"]
	if len(saved) != 1 || got == nil || got.Email != "srv@x.io" || got.HeadlessToken != "sk-ant-oat01-t" ||
		got.UserID != "user-1" || string(got.OAuthAccount) != `{"accountUuid":"u-1"}` || got.planLabel() != "Ultra" {
		t.Errorf("filed as %+v (vault %d entries)", got, len(saved))
	}
	st := readFleet()
	if _, ok := st.benched("u-1"); ok {
		t.Error("a new login must lift its login rejected bench")
	}
	if _, err := secrets.read(ccService); err == nil {
		t.Error("capture --stdin must never write Claude Code's credentials")
	}

	// A login older than the vault's copy of the same account is not filed over it.
	if _, err := captureFrom(login("A0", "R0", time.Now().Add(6*time.Hour))); err == nil || !strings.Contains(err.Error(), "newer login") {
		t.Errorf("an older login must be refused: %v", err)
	}

	// The profile fails while the token still works: nothing is spent.
	*profileStatus = http.StatusServiceUnavailable
	if _, err := captureFrom(login("A3", "R9", time.Now().Add(time.Minute))); err == nil || calls != 1 {
		t.Errorf("a failed identification must not refresh: calls %d, %v", calls, err)
	}
	// Expired tokens are refreshed first; when the profile then fails, each refreshed login is kept
	// in a file of its own instead of being lost with its spent refresh token.
	past := time.Now().Add(-time.Minute)
	for _, rt := range []string{"R10", "R11"} {
		if _, err := captureFrom(login("A4", rt, past)); !errors.Is(err, errKeptPending) {
			t.Fatalf("want a kept login, got %v", err)
		}
	}
	files := pendingFiles()
	if calls != 3 || len(files) != 2 {
		t.Fatalf("calls %d, pending %v", calls, files)
	}
	firstPending, _ := os.ReadFile(files[0])
	if info, _ := os.Stat(files[0]); info.Mode().Perm() != 0o600 {
		t.Errorf("a pending login is a secret: mode %v", info.Mode().Perm())
	}
	// capture --pending files both, oldest first, and deletes them.
	*profileStatus = http.StatusOK
	filed, err := capturePending()
	if err != nil || len(filed) != 2 || len(pendingFiles()) != 0 {
		t.Fatalf("capture --pending: %d filed, %v, left %v", len(filed), err, pendingFiles())
	}
	if saved, _ := loadVault(); saved["u-1"].OAuth.AccessToken != "FRESH3" {
		t.Errorf("the newest pending login must end in the vault: %+v", saved["u-1"].OAuth)
	}
	// A pending file piped in again after it was filed would replace the live login with a spent one.
	if _, err := captureFrom(firstPending); err == nil {
		t.Error("a pending login filed already must not be filed over a newer one")
	}
	if _, err := capturePending(); err == nil {
		t.Error("capture --pending without a pending login must say so")
	}
	// A fresh login of the same account is filed as it is, without a refresh.
	if a, err = captureFrom(login("A2", "R9", time.Now().Add(9*time.Hour))); err != nil || calls != 3 || a.OAuth.AccessToken != "A2" {
		t.Errorf("a fresh login must be filed as it is: calls %d, %+v %v", calls, a, err)
	}
	// A filed login drops the pending file that holds it.
	keepPending(OAuth{AccessToken: "A5", RefreshToken: "R20", ExpiresAt: time.Now().Add(10 * time.Hour).UnixMilli()}, errors.New("x"))
	if _, err := captureFrom(login("A5", "R20", time.Now().Add(10*time.Hour))); err != nil || len(pendingFiles()) != 0 {
		t.Errorf("filing a pending login by stdin must drop its file: %v, left %v", err, pendingFiles())
	}

	// Claude Code's own login on this machine is refused before anything is asked.
	if err := secrets.write(ccService, `{"claudeAiOauth":{"accessToken":"CC","refreshToken":"R1"}}`); err != nil {
		t.Fatal(err)
	}
	asked := len(*seen)
	if _, err := captureFrom(login("A6", "R1", time.Now().Add(time.Minute))); err == nil || calls != 3 || len(*seen) != asked {
		t.Errorf("Claude Code's own grant must be refused untouched: calls %d, %v", calls, err)
	}
}

func TestPlanLabelFollowsTheUltraRename(t *testing.T) {
	for tier, want := range map[string]string{
		"default_claude_max_20x": "Ultra",
		"default_claude_ultra":   "Ultra",
		"default_claude_max_5x":  "Max",
		"default_claude_pro":     "Pro",
		"default_claude_zero":    "Free",
	} {
		if got := (&Account{RateTier: tier}).planLabel(); got != want {
			t.Errorf("%s: got %q, want %q", tier, got, want)
		}
	}
}

// The usage endpoint as it answered for an Ultra account on 31.10.2026: no five_hour window, no
// session entry in limits. The session gauge must read as absent, not as a healthy 0%.
func TestNormalizeUltraHasNoSessionWindow(t *testing.T) {
	var r usageResponse
	body := `{"five_hour": null,
	  "seven_day": {"utilization": 12.0, "resets_at": "2026-11-07T02:00:00.293000+00:00"},
	  "limits": [{"group": "weekly", "kind": "weekly_all", "percent": 12, "resets_at": "2026-11-07T02:00:00Z"}]}`
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatal(err)
	}
	u := r.normalize(time.Now())
	if u.Session.Live() {
		t.Errorf("session window should be absent, got %+v", u.Session)
	}
	if !u.Weekly.Live() || u.Weekly.Percent != 12 {
		t.Errorf("weekly window lost: %+v", u.Weekly)
	}
	if got := sessionNote(u.Session); strings.Contains(got, "%") {
		t.Errorf("CLI shows a session percentage for Ultra: %q", got)
	}
}

// A pending file that can never be filed is deleted with a line that says why, rather than failing
// every capture --pending: no login in it, superseded by the vault's, or dead at the token endpoint.
// A vault login that needs a new login is replaced by any that works, older or not.
func TestCapturePendingDropsWhatCannotBeFiled(t *testing.T) {
	sandbox(t)
	profileServer(t, "u-1", "srv@x.io")
	status := http.StatusBadRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, `{"error":"invalid_grant"}`)
	}))
	defer srv.Close()
	old := tokenURL
	tokenURL = srv.URL
	defer func() { tokenURL = old }()

	saveVault(Vault{"u-1": {UUID: "u-1", Email: "srv@x.io", OAuth: OAuth{AccessToken: "V", RefreshToken: "VR", ExpiresAt: time.Now().Add(8 * time.Hour).UnixMilli()}}})
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(stateDir(), "capture-pending-"+name+".json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("garbage", `not json`)
	write("older", fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"O","refreshToken":"OR","expiresAt":%d}}`, time.Now().Add(time.Hour).UnixMilli()))
	write("dead", fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"D","refreshToken":"DR","expiresAt":%d}}`, time.Now().Add(-time.Hour).UnixMilli()))
	filed, err := capturePending()
	if len(filed) != 0 || err != nil || len(pendingFiles()) != 0 {
		t.Fatalf("filed %d, %v, left %v", len(filed), err, pendingFiles())
	}
	if v, _ := loadVault(); v["u-1"].OAuth.AccessToken != "V" {
		t.Fatal("the vault's newer login must stay")
	}

	// The vault's login is dead: an older one that works replaces it.
	v, _ := loadVault()
	v["u-1"].NeedsReauth = true
	saveVault(v)
	write("older", fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"O","refreshToken":"OR","expiresAt":%d}}`, time.Now().Add(time.Hour).UnixMilli()))
	if filed, err := capturePending(); err != nil || len(filed) != 1 || filed[0].OAuth.AccessToken != "O" {
		t.Fatalf("a dead vault login must be replaceable: %v %v", filed, err)
	}
}

// Review round 1, finding 2: the admission sees the key the write goes to and whether the vault holds
// it, before anything is written; its refusal writes nothing.
func TestAdmissionRunsBeforeTheWrite(t *testing.T) {
	sandbox(t)
	v := Vault{}
	refuse := errors.New("not yours")
	var asked []string
	check := func(key string, exists bool) error {
		asked = append(asked, fmt.Sprintf("%s %v", key, exists))
		if exists {
			return refuse
		}
		return nil
	}
	if _, err := addHeadlessTokenAs(v, "a@x.io", "sk-ant-oat01-a", check); err != nil {
		t.Fatal(err)
	}
	if _, err := addHeadlessTokenAs(v, "A@x.io", "sk-ant-oat01-b", check); !errors.Is(err, refuse) {
		t.Fatalf("a second token for the account: %v", err)
	}
	if _, err := addKeyAs(v, kindClaude, "k1", "sk-ant-api03-a", 0, check); err != nil {
		t.Fatal(err)
	}
	if _, err := addKeyAs(v, kindClaude, "k1", "sk-ant-api03-b", 5, check); !errors.Is(err, refuse) {
		t.Fatalf("a second key under the name: %v", err)
	}
	saved, _ := loadVault()
	if saved["a@x.io"].HeadlessToken != "sk-ant-oat01-a" || saved["key:k1"].APIKey != "sk-ant-api03-a" || saved["key:k1"].BudgetUSD != 0 {
		t.Fatalf("a refused write reached the vault: %+v %+v", saved["a@x.io"], saved["key:k1"])
	}
	if strings.Join(asked, ",") != "a@x.io false,a@x.io true,key:k1 false,key:k1 true" {
		t.Fatalf("asked %v", asked)
	}
	expired := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"A1","refreshToken":"R1","expiresAt":%d}}`, time.Now().Add(-time.Minute).UnixMilli())
	if _, err := captureFromAs([]byte(expired), check); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("an expired login with an admission: %v", err)
	}
}

// Review round 2, D: a login filed over a token-only entry of the same email asks the admission for
// that entry too, and a refusal files nothing.
func TestCaptureAsksForEveryMergedEntry(t *testing.T) {
	sandbox(t)
	if err := saveVault(Vault{"srv@x.io": {UUID: "srv@x.io", Email: "srv@x.io", HeadlessToken: "sk-ant-oat01-t"}}); err != nil {
		t.Fatal(err)
	}
	profileServer(t, "u-srv", "srv@x.io")
	refuse := errors.New("not yours")
	var asked []string
	login := fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"A1","refreshToken":"R1","expiresAt":%d}}`, time.Now().Add(6*time.Hour).UnixMilli())
	_, err := captureFromAs([]byte(login), func(key string, exists bool) error {
		asked = append(asked, key)
		if key == "srv@x.io" {
			return refuse
		}
		return nil
	})
	if !errors.Is(err, refuse) || !slices.Contains(asked, "srv@x.io") {
		t.Fatalf("asked %v, err %v", asked, err)
	}
	if v, _ := loadVault(); v["srv@x.io"] == nil || v["u-srv"] != nil {
		t.Fatalf("a refused merge wrote %v", v)
	}
}
