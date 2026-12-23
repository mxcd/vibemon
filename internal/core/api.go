package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/mxcd/vibemon/internal/state"
)

const (
	oauthClientID = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	oauthBeta     = "oauth-2025-04-20"
)

// A var so tests can point the profile lookup at a local server.
var profileURL = "https://api.anthropic.com/api/oauth/profile"

// A var so tests can point the usage poll at a local server.
var usageURL = "https://api.anthropic.com/api/oauth/usage"

// A var so tests can point the refresh flow at a local server.
var tokenURL = "https://platform.claude.com/v1/oauth/token"

// errNeedsReauth means the refresh token is dead — only a fresh `claude /login` fixes it.
var errNeedsReauth = errors.New("account needs re-authentication")

var httpClient = &http.Client{Timeout: 20 * time.Second}

// callProvider is the one way a call of vibemon's own goes to a provider; a proxied request goes
// through server.send. Whether this process is still the active one is asked right before: one that
// has stood down sends nothing.
func callProvider(req *http.Request, send func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	if !store.Active() {
		return nil, state.ErrNotActive
	}
	return send(req)
}

type apiWindow struct {
	Utilization float64 `json:"utilization"`
	ResetsAt    string  `json:"resets_at"`
}

type apiLimit struct {
	Kind     string  `json:"kind"`
	Group    string  `json:"group"`
	Percent  float64 `json:"percent"`
	Severity string  `json:"severity"`
	ResetsAt string  `json:"resets_at"`
	IsActive bool    `json:"is_active"`
	Scope    *struct {
		Model *struct {
			DisplayName string `json:"display_name"`
		} `json:"model"`
	} `json:"scope"`
}

type usageResponse struct {
	FiveHour *apiWindow `json:"five_hour"`
	SevenDay *apiWindow `json:"seven_day"`
	Limits   []apiLimit `json:"limits"`
}

// Gauge is one bar in the panel.
type Gauge struct {
	Label    string     `json:"label"`
	Percent  float64    `json:"percent"`
	Severity string     `json:"severity"`
	ResetsAt *time.Time `json:"resetsAt,omitempty"`
	// WindowSeconds is the window's length when the API names it (Codex); 0 means the usual length
	// for its slot (gatingWindows).
	WindowSeconds int64 `json:"windowSeconds,omitempty"`
}

// Usage is the normalised, UI-facing view of one account's limits.
type Usage struct {
	Session Gauge  `json:"session"`
	Weekly  Gauge  `json:"weekly"`
	Scoped  *Gauge `json:"scoped,omitempty"`
	// Extra carries per-model limits that never gate picking: shown, not acted on. Codex reports
	// them beside the account's own windows.
	Extra     []Gauge   `json:"extra,omitempty"`
	FetchedAt time.Time `json:"fetchedAt"`
}

func parseResetsAt(s string) *time.Time {
	if s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil
	}
	return &t
}

// normalize prefers limits[] because it carries severity and per-model scoping, and falls back to
// the flat five_hour/seven_day windows when the array is absent or incomplete.
func (r *usageResponse) normalize(now time.Time) Usage {
	u := Usage{
		Session:   Gauge{Label: "Session", Severity: "normal"},
		Weekly:    Gauge{Label: "Weekly", Severity: "normal"},
		FetchedAt: now,
	}
	var haveSession, haveWeekly, scopedActive bool
	for i := range r.Limits {
		l := r.Limits[i]
		g := Gauge{Percent: l.Percent, Severity: l.Severity, ResetsAt: parseResetsAt(l.ResetsAt)}
		switch {
		case l.Group == "session":
			g.Label = "Session"
			u.Session, haveSession = g, true
		case l.Kind == "weekly_all":
			g.Label = "Weekly"
			u.Weekly, haveWeekly = g, true
		case l.Kind == "weekly_scoped":
			g.Label = "Weekly"
			if l.Scope != nil && l.Scope.Model != nil && l.Scope.Model.DisplayName != "" {
				g.Label = l.Scope.Model.DisplayName
			}
			// Several scoped limits can coexist; surface the one actually in play, else the worst.
			if u.Scoped == nil || (l.IsActive && !scopedActive) || (l.IsActive == scopedActive && g.Percent > u.Scoped.Percent) {
				scoped := g
				u.Scoped = &scoped
				scopedActive = l.IsActive
			}
		}
	}
	if !haveSession && r.FiveHour != nil {
		u.Session.Percent = r.FiveHour.Utilization
		u.Session.ResetsAt = parseResetsAt(r.FiveHour.ResetsAt)
	}
	if !haveWeekly && r.SevenDay != nil {
		u.Weekly.Percent = r.SevenDay.Utilization
		u.Weekly.ResetsAt = parseResetsAt(r.SevenDay.ResetsAt)
	}
	return u
}

func authGet(url, token string, into any) error {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", oauthBeta)
	req.Header.Set("Accept", "application/json")
	return doJSON(req, into)
}

// doJSON sends req and decodes a 200 body into into. The status classification is the one rule 4
// in CLAUDE.md is about: 401 and 403 mean the grant is dead, 429 means ask again later, and
// anything else is a plain error that says nothing about the account.
func doJSON(req *http.Request, into any) error {
	url := req.URL.String()
	resp, err := callProvider(req, httpClient.Do)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%s: %w (HTTP %d)", url, errNeedsReauth, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return &rateLimitError{RetryAfter: retryAfter(resp)}
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, statusAndCode(resp.StatusCode, body))
	}
	if json.Unmarshal(body, into) != nil {
		return fmt.Errorf("%s: the answer does not parse", url)
	}
	return nil
}

// rateLimitError means "ask again later", never "something is wrong with this account". Keeping it
// distinct from errNeedsReauth matters: a 429 must not tell the user to log in again.
type rateLimitError struct{ RetryAfter time.Duration }

func (e *rateLimitError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("rate limited, retry in %s", e.RetryAfter.Round(time.Second))
	}
	return "rate limited"
}

func retryAfter(resp *http.Response) time.Duration {
	h := resp.Header.Get("Retry-After")
	if h == "" {
		return 0
	}
	if secs, err := strconv.Atoi(h); err == nil {
		return time.Duration(secs) * time.Second
	}
	if when, err := http.ParseTime(h); err == nil {
		if d := time.Until(when); d > 0 {
			return d
		}
	}
	return 0
}

func fetchUsage(token string) (Usage, error) {
	var r usageResponse
	if err := authGet(usageURL, token, &r); err != nil {
		return Usage{}, err
	}
	return r.normalize(time.Now()), nil
}

// Profile identifies whoever owns a token — used to label captured accounts.
type Profile struct {
	Account struct {
		UUID        string `json:"uuid"`
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
	} `json:"account"`
	Organization struct {
		UUID             string `json:"uuid"`
		Name             string `json:"name"`
		OrganizationType string `json:"organization_type"`
		RateLimitTier    string `json:"rate_limit_tier"`
		SeatTier         string `json:"seat_tier"`
	} `json:"organization"`
}

func fetchProfile(token string) (Profile, error) {
	var p Profile
	err := authGet(profileURL, token, &p)
	return p, err
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

// refreshToken exchanges a refresh token for a fresh pair.
//
// Only ever called for *parked* accounts. The active account's tokens belong to Claude Code, which
// keeps them fresh itself; refreshing those from here risks tripping refresh-token rotation and
// logging the user out of their live session.
func refreshToken(refresh string) (OAuth, error) {
	var tr tokenResponse
	err := postToken(tokenURL, map[string]string{
		"grant_type":    "refresh_token",
		"refresh_token": refresh,
		"client_id":     oauthClientID,
	}, &tr)
	if err != nil {
		return OAuth{}, err
	}
	if tr.AccessToken == "" {
		return OAuth{}, fmt.Errorf("refresh: response carried no access_token")
	}
	out := OAuth{
		AccessToken:  tr.AccessToken,
		RefreshToken: tr.RefreshToken,
		ExpiresAt:    time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second).UnixMilli(),
	}
	if out.RefreshToken == "" {
		out.RefreshToken = refresh // server did not rotate; keep the one we have
	}
	return out, nil
}

// postToken sends a refresh grant as JSON to an OAuth token endpoint and decodes the 200 answer
// into into. Only a rejected grant means the account really needs a new login. Throttling and
// server-side faults are temporary, and mislabelling them would send the user off to
// re-authenticate an account that is perfectly fine.
//
// The grant goes out once, to the endpoint: without GetBody the transport cannot send it again, and
// past the client nothing follows a redirect (or quotes its Location in an error), so a 3xx is an
// unexpected status like any other. A refresh token sent twice is spent, sent elsewhere it is lost.
func postToken(url string, grant map[string]string, into any) error {
	payload, err := json.Marshal(grant)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), httpClient.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := callProvider(req, http.DefaultTransport.RoundTrip)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return &rateLimitError{RetryAfter: retryAfter(resp)}
	case resp.StatusCode == http.StatusBadRequest,
		resp.StatusCode == http.StatusUnauthorized,
		resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("refresh: %w (%s)", errNeedsReauth, statusAndCode(resp.StatusCode, body))
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("refresh: %s", statusAndCode(resp.StatusCode, body))
	}
	if json.Unmarshal(body, into) != nil {
		return errors.New("refresh: the answer does not parse")
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
