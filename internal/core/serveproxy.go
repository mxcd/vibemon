package core

import (
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mxcd/vibemon/internal/state"
)

// The server's proxy (plan 8.3): each admitted request goes out with its run's account, and a usage
// limit or a dead credential moves the run to the next account before anything reaches the session.

// openaiAPI answers an OpenAI API-key account; chatgptAPI a ChatGPT login, anthropicAPI every Claude
// account. Vars, so TestMain points them at a dead address.
var openaiAPI = &url.URL{Scheme: "https", Host: "api.openai.com"}

// defaultUpstream reads the vars at each call.
func defaultUpstream(kind string, a *Account) *url.URL {
	switch {
	case kind == kindClaude:
		return anthropicAPI
	case a.APIKey != "":
		return openaiAPI
	}
	return chatgptAPI
}

// stripped leave every answer: they say which organisation or account answered.
var strippedAnswerHeaders = []string{"Anthropic-Organization-Id", "Openai-Organization", "Openai-Project", "Set-Cookie"}

func (s *server) proxyHandler() http.Handler {
	return &httputil.ReverseProxy{
		FlushInterval: -1, // SSE: each event goes out the moment it arrives
		// URL, Host and credentials are set per attempt in RoundTrip, because a move changes the host.
		// Rewrite already drops Forwarded and X-Forwarded-* (fact 19).
		Rewrite:   func(pr *httputil.ProxyRequest) { pr.Out.Header.Del("X-Real-Ip") },
		Transport: s,
		ModifyResponse: func(resp *http.Response) error {
			for _, h := range strippedAnswerHeaders {
				resp.Header.Del(h)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			tok, _ := r.Context().Value(runTokenKey{}).(runToken)
			s.proxyError(w, r, tok, err)
		},
	}
}

// proxyError answers an admitted request that got no answer from upstream: a body too large or too
// late, no account, else 502.
func (s *server) proxyError(w http.ResponseWriter, r *http.Request, tok runToken, err error) {
	harness := harnessOf(r.URL.EscapedPath())
	var tooLarge *http.MaxBytesError
	var none *noAccountError
	switch {
	case errors.As(err, &tooLarge):
		s.refuse(w, r, harness, "body", &tok) // a chunked body found too large while it was read
	case errors.As(err, new(*requestBodyError)) && errors.Is(err, os.ErrDeadlineExceeded):
		s.refuse(w, r, harness, "body-late", &tok) // bodyDeadline
	case errors.As(err, &none):
		retry := 60
		if !none.until.IsZero() {
			retry = max(1, min(retry, int(none.until.Sub(s.now()).Seconds())))
		}
		s.refuseWith(w, r, harness, "no-account", &tok, retry, none.Error())
	case errors.As(err, new(*unsentError)):
		log.Printf("vibemon serve: %s %s worker=%s (%v)", r.Method, logPath(r), tok.Worker, err)
		s.refuse(w, r, harness, "unsent", &tok)
	default:
		log.Printf("vibemon serve: %s %s %d worker=%s (%v)", r.Method, logPath(r), http.StatusBadGateway, tok.Worker, err)
		w.WriteHeader(http.StatusBadGateway)
	}
}

// requestBodyError is a failure to read the client's body, told apart from upstream's failures.
type requestBodyError struct{ err error }

func (e *requestBodyError) Error() string { return "the request's body: " + e.err.Error() }
func (e *requestBodyError) Unwrap() error { return e.err }

// credential is what one attempt goes out with.
type credential struct {
	bearer, apiKey, accountID string
	kind                      string // what it is, for the bench reason: login, token, key
}

// deadReason is the bench reason of a credential upstream rejected; each names the fix.
func deadReason(kind string, a *Account, c credential) string {
	switch {
	case c.kind == "key":
		return "key rejected: replace with vibemon add-key"
	case c.kind == "token":
		return "token rejected: replace with vibemon add-token"
	case kind == kindCodex:
		return "login rejected: vibemon codex add --auth-stdin " + a.Email
	}
	return "login rejected: vibemon capture --stdin"
}

// credentials returns what to send with as a's (9.1, V6): a key, else a setup-token, else the login,
// refreshed when it is about to expire or when stale, the token upstream just rejected, is set.
func (s *server) credentials(kind string, a *Account, stale string) (credential, error) {
	switch {
	case a.APIKey != "":
		return credential{apiKey: a.APIKey, kind: "key"}, nil
	case kind == kindClaude && a.HeadlessToken != "":
		return credential{bearer: a.HeadlessToken, kind: "token"}, nil
	case kind == kindClaude:
		o := a.OAuth
		if stale == "" && !o.due() {
			return credential{bearer: o.AccessToken, kind: "login"}, nil
		}
		sent := o.AccessToken
		if stale != "" {
			sent = stale
		}
		usable := stale == "" && !o.expired() // may go out as it is
		if until, w := s.backingOff(a.UUID); w {
			if usable {
				return credential{bearer: o.AccessToken, kind: "login"}, nil
			}
			return credential{kind: "login"}, &refreshWaitError{a.Email, until}
		}
		fresh, err := freshOAuth(a.UUID, a.ID, sent, stale != "")
		if errors.Is(err, errFiledAnew) {
			return credential{kind: "login"}, err
		}
		if err != nil {
			return credential{bearer: o.AccessToken, kind: "login"}, s.refreshFailed(a, err, usable)
		}
		s.refreshDone(a.UUID)
		s.dropRankings() // the cached vault holds the old token
		return credential{bearer: fresh.AccessToken, kind: "login"}, nil
	}
	home := codexHome(a.Email)
	auth, err := readCodexAuth(home)
	if err == nil && (stale != "" || auth.due(s.now())) {
		sent := auth.Tokens.AccessToken
		if stale != "" {
			sent = stale
		}
		usable := stale == "" && !codexTokenStale(sent, s.now().Add(-codexRefreshWindow)) // not expired yet
		current := credential{bearer: auth.Tokens.AccessToken, accountID: auth.Tokens.AccountID, kind: "login"}
		if until, w := s.backingOff(a.UUID); w {
			if usable {
				return current, nil
			}
			return current, &refreshWaitError{a.Email, until}
		}
		next, rerr := refreshCodexAuthIf(home, sent, s.now(), func() error { return mustBeFiled(a) })
		if errors.Is(rerr, errFiledAnew) {
			return credential{kind: "login"}, rerr
		}
		if rerr != nil {
			return current, s.refreshFailed(a, rerr, usable)
		}
		s.refreshDone(a.UUID)
		auth = next
	}
	if err != nil {
		return credential{kind: "login"}, err
	}
	return credential{bearer: auth.Tokens.AccessToken, accountID: auth.Tokens.AccountID, kind: "login"}, nil
}

// refreshWaitError: the account's last refresh failed for another reason than a rejected grant, and
// its token has expired: the account sits out until the backoff ends.
type refreshWaitError struct {
	email string
	until time.Time
}

func (e *refreshWaitError) Error() string {
	return e.email + ": refresh failed, next try " + e.until.UTC().Format("15:04:05 UTC")
}

// backingOff reports whether the account's refresh is backing off after a failure, and until when: a
// failing token endpoint is asked once per backoff, not by every request of every run (rules 4, 6).
func (s *server) backingOff(key string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, w := s.refreshBackoff.waiting(key, s.now())
	return st.until, w
}

// refreshFailed records a failed refresh. A rejected grant is the caller's (a dead login); any other
// failure backs the account off, and its token still goes out while it has not expired (usable:
// the error is then nil).
func (s *server) refreshFailed(a *Account, err error, usable bool) error {
	if errors.Is(err, errNeedsReauth) {
		return err
	}
	s.mu.Lock()
	wait := s.refreshBackoff.penalise(a.UUID, err, s.now())
	s.mu.Unlock()
	log.Printf("vibemon serve: refresh of %s failed, next try in %s: %v", a.Email, wait.Round(time.Second), err)
	if usable {
		return nil
	}
	return &refreshWaitError{email: a.Email, until: s.now().Add(wait)}
}

func (s *server) refreshDone(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.refreshBackoff, key)
}

// attempt is one try of req as a: its URL, Host and headers per the table of 8.3. The run token
// never goes out: both headers it can arrive in are replaced or removed.
func (s *server) attempt(req *http.Request, body []byte, replay bool, kind string, a *Account, c credential) (*http.Response, error) {
	out := outgoing(req, body, replay)
	up := s.upstream(kind, a)
	out.URL.Scheme, out.URL.Host, out.Host = up.Scheme, up.Host, "" // the upstream's host, not the ingress's (fact 23)
	h := out.Header
	h.Del("Accept-Encoding") // a compressed answer could not be read (fact 5)
	h.Del("X-Real-Ip")
	switch {
	case kind == kindClaude && c.apiKey != "":
		h.Set("X-Api-Key", c.apiKey)
		h.Del("Authorization")
	case kind == kindClaude:
		h.Set("Authorization", "Bearer "+c.bearer)
		h.Del("X-Api-Key")
	case c.apiKey != "":
		h.Set("Authorization", "Bearer "+c.apiKey)
		h.Del("ChatGPT-Account-Id")
		h.Del("X-Api-Key")
		// codex's /backend-api/codex/<rest> is the Responses API's /v1/<rest>.
		rest := strings.TrimPrefix(out.URL.Path, "/backend-api/codex/")
		out.URL.Path, out.URL.RawPath = "/v1/"+rest, ""
	default:
		h.Set("Authorization", "Bearer "+c.bearer)
		h.Set("ChatGPT-Account-Id", c.accountID)
		h.Del("X-Api-Key")
	}
	return s.send(out)
}

// send is callProvider for what goes through the server's transport.
func (s *server) send(req *http.Request) (*http.Response, error) {
	if !s.runStore.Active() {
		return nil, &unsentError{state.ErrNotActive}
	}
	writtenDown(req.Context()) // past the check: a handover refuses it no more
	return s.next.RoundTrip(req)
}

// limitOf reads an answer as a usage limit of a's: Claude's and codex's 429 as the desktop proxies
// read them, and for an Anthropic key the 400 of a credit balance that ran out (C15).
func limitOf(kind string, a *Account, resp *http.Response, now time.Time) (until time.Time, reason string, ok bool) {
	switch {
	case kind == kindCodex && resp.StatusCode == http.StatusTooManyRequests:
		return codexLimit(resp, peekBody(resp), now)
	case kind == kindClaude && a.APIKey != "" && resp.StatusCode == http.StatusBadRequest &&
		strings.Contains(string(peekBody(resp)), "credit balance"):
		return now.Add(time.Hour), "credit balance too low", true
	}
	return claudeLimit(resp, now)
}

// bench keeps a off this process's picks and off fleet.json's until until. An account filed anew
// since it was picked is not benched for what the old filing was answered.
func (s *server) bench(a *Account, until time.Time, reason string) {
	defer s.dropRankings()
	if errors.Is(mustBeFiled(a), errFiledAnew) {
		return
	}
	benchAccount(a.UUID, until, reason)
	s.mu.Lock()
	if until.After(s.benchedHere[a.UUID]) {
		s.benchedHere[a.UUID] = until
	}
	s.mu.Unlock()
}

// RoundTrip sends an admitted request with its run's account and, when upstream refuses that account
// for a usage limit or a dead credential, again with the run's next account, until one answers or
// none is left: then the last refusal goes back as it is (V10). A 401 on a login refreshes it once
// and sends again first. Every decision is made on the status line, before anything reaches the
// session; each pass adds one account to the refused set, so there are at most as many as accounts.
func (s *server) RoundTrip(req *http.Request) (*http.Response, error) {
	tok := req.Context().Value(runTokenKey{}).(runToken)
	kind := harnessOf(req.URL.EscapedPath())
	body, replay, err := keepBody(req)
	if err != nil {
		return nil, &requestBodyError{err}
	}
	family := ""
	if kind == kindClaude {
		family = modelFamily(requestModel(body)) // codex's body is zstd: nothing is read from it
	}
	refused := map[string]bool{}
	placeable, err := s.placeableFor(req.Context(), tok)
	if err != nil {
		return nil, err
	}
	a, err := s.pickFor(tok.Worker, kind, family, refused, placeable)
	if err != nil {
		return nil, err
	}
	var resp *http.Response
	note, stale, forced, resent := "", "", false, false
	turnedDown := false   // resp refuses its account: a usage limit or a dead credential
	var returns time.Time // when the first account comes back, once none is left
	// moveOn benches a and picks the run's next account; false when there is none. A why of "" benches
	// nothing (a refresh backing off): the account is refused for this request only, so a fresh login
	// filed meanwhile, or the poll's refresh, is used by the next request at once.
	moveOn := func(until time.Time, reason, why string) bool {
		if why != "" {
			s.bench(a, until, reason)
			s.metrics.inc("vibemon_account_moves_total", "harness", kind, "reason", why)
		}
		note += fmt.Sprintf("; %s: %s", a.Email, reason)
		// The next account gets its own refresh on a 401: forced is per account.
		refused[a.UUID], stale, forced, resent = true, "", false, false
		next, err := s.pickFor(tok.Worker, kind, family, refused, placeable)
		if err != nil {
			var none *noAccountError
			if errors.As(err, &none) {
				returns = none.until
			}
			note += "; " + err.Error()
			return false
		}
		a = next
		return true
	}
attempts:
	for {
		if resp != nil && !replay {
			note += "; body too large to send again"
			break
		}
		c, err := s.credentials(kind, a, stale)
		var backingOff *refreshWaitError
		if tok.Pool != nil {
			// The credential was read by the account's name, up to 5 s after the pick. A pool holds a
			// filing, so the vault is read after the credential (a codex login writes its home first): an
			// account removed and filed again meanwhile is another one.
			ferr := mustBeFiled(a)
			if ferr != nil && !errors.Is(ferr, errFiledAnew) {
				if resp != nil {
					break
				}
				return nil, ferr
			}
			if ferr != nil {
				s.dropRankings()
				if !moveOn(time.Time{}, "filed anew", "") {
					if resp == nil {
						return nil, &noAccountError{until: returns}
					}
					break
				}
				continue
			}
		}
		switch {
		case err == nil:
		case errors.Is(err, errFiledAnew):
			s.dropRankings()
			if !moveOn(time.Time{}, "filed anew", "") {
				if resp == nil {
					return nil, &noAccountError{until: returns}
				}
				break attempts
			}
			continue
		case errors.Is(err, errNeedsReauth):
			if !moveOn(s.now().Add(24*time.Hour), deadReason(kind, a, c), "login") {
				if resp == nil {
					return nil, &noAccountError{}
				}
				break attempts
			}
			continue
		case errors.As(err, &backingOff) && stale != "" && !resent:
			// The refresh after a 401 failed for a passing reason, or is held back: a 401 can pass, so the
			// request goes out once more on the same account with the same token. Only a second 401, or a
			// dead login, moves the run (the desktop proxy's rule since 3a9e269).
			c, resent = credential{bearer: stale, accountID: c.accountID, kind: "login"}, true
			note += "; refresh failing, sent again as it was"
		case errors.As(err, &backingOff):
			if !moveOn(backingOff.until, "refresh failing", "") {
				if resp == nil {
					return nil, &noAccountError{until: backingOff.until}
				}
				break attempts
			}
			continue
		case resp != nil:
			break attempts
		default:
			return nil, err
		}
		if err := s.dispatch(tok, a); err != nil {
			if resp != nil {
				_ = resp.Body.Close()
			}
			return nil, err
		}
		next, err := s.attempt(req, body, replay, kind, a, c)
		if err != nil {
			if resp != nil {
				note += "; sending again failed: " + err.Error()
				break
			}
			return nil, err
		}
		if resp != nil {
			resp.Body.Close()
		}
		resp = next
		until, reason, limited := limitOf(kind, a, resp, s.now())
		turnedDown = limited || resp.StatusCode == http.StatusUnauthorized
		if limited {
			if !moveOn(until, reason, "limit") {
				break
			}
			continue
		}
		if resp.StatusCode != http.StatusUnauthorized {
			break
		}
		if c.kind == "login" && !forced {
			// Once per account: refresh the login that was rejected and send again with it.
			forced, stale = true, c.bearer
			note += "; " + a.Email + ": token rejected, refreshing"
			continue
		}
		if resent {
			// Rejected again while its refresh is failing: the run moves, the account sits out in this
			// process until the backoff ends; nothing says the login is dead.
			until, _ := s.backingOff(a.UUID)
			if !moveOn(until, "token rejected, refresh failing", "") {
				break
			}
			continue
		}
		if !moveOn(s.now().Add(24*time.Hour), deadReason(kind, a, c), "login") {
			break
		}
	}
	if note != "" {
		note = " (" + strings.TrimPrefix(note, "; ") + ")"
	}
	log.Printf("vibemon serve: %s %s %d worker=%s account=%s%s", req.Method, logPath(req), resp.StatusCode, tok.Worker, a.Email, note)
	if tok.Pool != nil && turnedDown {
		// An exhausted pool is no account, not the provider's refusal of the last one: a 401 would make
		// a harness throw its own key away.
		resp.Body.Close()
		return nil, &noAccountError{until: returns}
	}
	s.standingFromHeaders(a, resp)
	if metered(req) && resp.StatusCode/100 == 2 {
		answered, worker, id := a, tok.Worker, tok.ID
		done := func(u usage, ok bool) { s.recordUsage(worker, id, kind, answered, u, ok) }
		if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
			done(usage{}, false) // an encoding the meter cannot read
		} else {
			resp.Body = newMeter(kind, resp.Header.Get("Content-Type"), resp.Body, done)
		}
	}
	return resp, nil
}

// metered: the model calls whose answers are billed. count_tokens bills nothing.
func metered(req *http.Request) bool {
	switch req.Method + " " + req.URL.Path {
	case "POST /v1/messages", "POST /backend-api/codex/responses", "POST /backend-api/codex/responses/compact":
		return true
	}
	return false
}

// standingFromHeaders: a setup-token alone has no usage poll (403), so its windows are read from the
// answers' own headers (fact 7), as fractions times 100, and written through cacheUsage at most once
// a minute per account, where the ranking reads them.
func (s *server) standingFromHeaders(a *Account, resp *http.Response) {
	if a.APIKey != "" || a.OAuth.AccessToken != "" || a.HeadlessToken == "" {
		return
	}
	h := resp.Header
	gauge := func(label, window string) (Gauge, bool) {
		v := h.Get("Anthropic-Ratelimit-Unified-" + window + "-Utilization")
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return Gauge{Label: label, Severity: "normal"}, false
		}
		g := Gauge{Label: label, Percent: math.Round(f*1000) / 10, Severity: "normal"}
		if g.Percent >= 100 {
			g.Severity = "critical"
		}
		if reset, err := strconv.ParseInt(h.Get("Anthropic-Ratelimit-Unified-"+window+"-Reset"), 10, 64); err == nil && reset > 0 {
			t := time.Unix(reset, 0)
			g.ResetsAt = &t
		}
		return g, true
	}
	session, okS := gauge("Session", "5h") // the 5 hour names are an assumption (C11)
	weekly, okW := gauge("Weekly", "7d")
	if !okS && !okW || errors.Is(mustBeFiled(a), errFiledAnew) {
		return
	}
	now := s.now()
	s.mu.Lock()
	if now.Sub(s.standingAt[a.UUID]) < time.Minute {
		s.mu.Unlock()
		return
	}
	s.standingAt[a.UUID] = now
	s.mu.Unlock()
	cacheUsage(map[string]Usage{a.UUID: {Session: session, Weekly: weekly, FetchedAt: now}})
	s.dropRankings()
}

// errFiledAnew: the account was removed, or removed and filed again, since it was picked.
var errFiledAnew = errors.New("filed anew")

// mustBeFiled is errFiledAnew unless the vault holds, at this moment, the filing a was picked as. It
// takes no lock.
func mustBeFiled(a *Account) error {
	v, err := loadVault()
	if err != nil {
		return err
	}
	if now := v[a.UUID]; now == nil || now.ID != a.ID {
		return errFiledAnew
	}
	return nil
}

// freshOAuth returns a login's token, refreshed when it is stale (the token the caller saw expiring
// or rejected) and nobody refreshed it meanwhile. It holds vault.lock for the whole of it and loads
// the vault again inside, so a burst of requests costs one refresh (the rule refreshCodexAuth
// follows). A token near its expiry does not wait for a lock the poll holds: it goes out as the
// vault has it. Only an expired token or a forced refresh (a 401) waits. Without the lock it
// refreshes nothing. id is the filing the caller picked: a login filed anew under key is neither
// returned nor refreshed (errFiledAnew).
func freshOAuth(key, id, stale string, force bool) (OAuth, error) {
	unlock, err := vaultLock(false)
	if errors.Is(err, errVaultBusy) {
		if !force {
			if v, lerr := loadVault(); lerr == nil && v[key] != nil && v[key].ID == id && !v[key].OAuth.expired() {
				return v[key].OAuth, nil
			}
		}
		unlock, err = vaultLock(true)
	}
	if err != nil {
		return OAuth{}, fmt.Errorf("vault.lock: %w", err)
	}
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return OAuth{}, err
	}
	a := v[key]
	if a == nil || a.ID != id {
		return OAuth{}, errFiledAnew
	}
	if a.OAuth.AccessToken == "" {
		return OAuth{}, fmt.Errorf("%s holds no login: %w", key, errNeedsReauth)
	}
	if a.OAuth.AccessToken != stale || !force && !a.OAuth.due() {
		return a.OAuth, nil
	}
	err = refreshLogin(v, a) // a rejected grant sets needsReauth and saves
	return a.OAuth, err
}
