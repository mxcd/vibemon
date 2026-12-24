package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/core"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

// fakeMeter stands in for the usage core's proxy holds of the lease tokens, with core's batch rules:
// a batch stays until acknowledged and is answered again until then. failAcks drops that many
// acknowledgements, as a crash between the commit and the acknowledgement would.
type fakeMeter struct {
	mutex    sync.Mutex
	held     map[string]model.LeaseUsage
	batches  []model.LeaseBatch
	next     int
	failAcks int
}

func newFakeMeter() *fakeMeter { return &fakeMeter{held: map[string]model.LeaseUsage{}} }

func (m *fakeMeter) Active() bool { return true }

func (m *fakeMeter) put(u model.LeaseUsage) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	m.held[u.TokenID] = u
}

func (m *fakeMeter) TakeLeaseBatch() (model.LeaseBatch, error) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if len(m.batches) > 0 {
		return m.batches[0], nil
	}
	var batch model.LeaseBatch
	for id, u := range m.held {
		if len(u.Lines) > 0 || u.Unmetered > 0 {
			batch.Usage = append(batch.Usage, model.LeaseUsage{TokenID: id, Lines: u.Lines, Unmetered: u.Unmetered})
			m.held[id] = model.LeaseUsage{TokenID: id, InFlight: u.InFlight}
		}
	}
	if len(batch.Usage) == 0 {
		return model.LeaseBatch{}, nil
	}
	m.next++
	batch.ID = fmt.Sprintf("%032x", m.next)
	m.batches = append(m.batches, batch)
	return batch, nil
}

func (m *fakeMeter) AckLeaseBatch(id string) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if m.failAcks > 0 {
		m.failAcks--
		return
	}
	m.batches = slices.DeleteFunc(m.batches, func(b model.LeaseBatch) bool { return b.ID == id })
}

func (m *fakeMeter) HeldLeaseUsage(ids []string) (map[string]model.LeaseUsage, []model.LeaseBatch) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	held := map[string]model.LeaseUsage{}
	for _, id := range ids {
		if u, ok := m.held[id]; ok {
			held[id] = u
		}
	}
	return held, slices.Clone(m.batches)
}

// forEachDatabase runs test on SQLite and on PostgreSQL, each on an application of its own.
func forEachDatabase(t *testing.T, test func(t *testing.T, app *testApplication)) {
	t.Run("sqlite", func(t *testing.T) { test(t, startTestApplication(t, "")) })
	t.Run("postgres", func(t *testing.T) { test(t, startTestApplication(t, testdatabase.PostgresURL(t))) })
}

type mintedToken struct {
	ID         string    `json:"id"`
	Token      string    `json:"token"`
	Label      string    `json:"label"`
	LeaseUntil time.Time `json:"leaseUntil"`
}

// mint mints a token with the label (and leaseSeconds when not 0) and expects a 201.
func (c *caller) mint(label string, leaseSeconds int) mintedToken {
	c.t.Helper()
	body := map[string]any{"label": label}
	if leaseSeconds != 0 {
		body["leaseSeconds"] = leaseSeconds
	}
	var minted mintedToken
	c.must(http.MethodPost, "/api/v1/tokens", body, http.StatusCreated, &minted)
	return minted
}

// sql runs a statement on the application's database, past the API: to let time pass for a row.
func (a *testApplication) sql(t testing.TB, statement string, arguments ...any) {
	t.Helper()
	if _, err := a.database.Executor(context.Background()).ExecContext(context.Background(), statement, arguments...); err != nil {
		t.Fatal(err)
	}
}

// lapse moves the token's lease into the past by ago.
func (a *testApplication) lapse(t testing.TB, id string, ago time.Duration) {
	a.sql(t, "UPDATE lease_tokens SET lease_until = ? WHERE id = ?", time.Now().UTC().Add(-ago), id)
}

var leaseTokenForm = regexp.MustCompile(`^vmt_[0-9a-f]{32}\.[A-Za-z0-9_-]{43}$`)

// Mint: the lease's default and bounds, the label's pattern, the token's form, the bound of 256 live
// tokens per user (a 409), and a revival that does not count against it.
func TestLeaseMint(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, app *testApplication) {
		key := app.signIn(t, "bob").withKey("lease")
		before := time.Now()
		minted := key.mint("run-1", 0)
		if !leaseTokenForm.MatchString(minted.Token) || minted.Token[4:36] != minted.ID || minted.Label != "run-1" {
			t.Fatalf("minted %+v", minted)
		}
		if lease := minted.LeaseUntil.Sub(before); lease < 899*time.Second || lease > 901*time.Second {
			t.Fatalf("the default lease: %s", lease)
		}
		for _, seconds := range []int{60, 3600} {
			if got := key.mint("bounds", seconds).LeaseUntil.Sub(time.Now()); got > time.Duration(seconds)*time.Second || got < time.Duration(seconds-5)*time.Second {
				t.Errorf("leaseSeconds %d: %s", seconds, got)
			}
		}
		for _, body := range []map[string]any{
			{"label": "x", "leaseSeconds": 59}, {"label": "x", "leaseSeconds": 3601}, {"label": ""}, {"label": "a b"},
			{"label": "ü"}, {"label": strings.Repeat("a", 201)}, {"label": "x/y"}, {},
		} {
			if got, raw := key.do(http.MethodPost, "/api/v1/tokens", body); got != http.StatusBadRequest {
				t.Errorf("%v: %d %s", body, got, raw)
			}
		}
		key.mint("A-z_0.9:"+strings.Repeat("x", 192), 0) // 200 characters of every class

		// 4 live so far; up to 256, then a 409. A lapsed one is extended back over the bound.
		lapsed := key.mint("lapsing", 60)
		app.lapse(t, lapsed.ID, time.Second)
		for i := 4; i < 256; i++ {
			key.mint(fmt.Sprintf("w-%d", i), 0)
		}
		if got, raw := key.do(http.MethodPost, "/api/v1/tokens", map[string]any{"label": "one-too-many"}); got != http.StatusConflict {
			t.Fatalf("the 257th live token: %d %s", got, raw)
		}
		key.must(http.MethodPost, "/api/v1/tokens/"+lapsed.ID+"/extend", map[string]any{}, http.StatusOK, nil)
		// Another user's bound is their own.
		app.signIn(t, "carol").withKey("lease").mint("w-0", 0)
	})
}

// Extend: a live and a lapsed token (the lapsed one admitted again by the proxy), a revoked one (409),
// another user's and an unknown one (404); revoke twice is 204 twice; a lapsed token is a retryable
// refusal on the proxy, a revoked one a refused credential.
func TestLeaseExtendAndRevoke(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, app *testApplication) {
		bob := app.signIn(t, "bob")
		key, carol := bob.withKey("lease"), app.signIn(t, "carol").withKey("lease")
		admission := keyAdmission(app.services)
		ctx := context.Background()
		live, lapsed := key.mint("run-1", 60), key.mint("run-2", 60)
		app.lapse(t, lapsed.ID, time.Minute)
		if !admission.LooksLikeLease(live.Token) || admission.LooksLikeLease("vmk_"+live.Token[4:]) || admission.LooksLikeKey(live.Token) {
			t.Fatal("the forms of a key and a lease token")
		}
		if _, err := admission.ResolveLease(ctx, lapsed.Token); !errors.Is(err, core.ErrLeaseLapsed) {
			t.Fatalf("a lapsed token on the proxy: %v", err)
		}
		var extended struct {
			ID         string    `json:"id"`
			LeaseUntil time.Time `json:"leaseUntil"`
		}
		for _, token := range []mintedToken{live, lapsed} {
			key.must(http.MethodPost, "/api/v1/tokens/"+token.ID+"/extend", map[string]any{"leaseSeconds": 1200}, http.StatusOK, &extended)
			if extended.ID != token.ID || time.Until(extended.LeaseUntil) < 1190*time.Second {
				t.Fatalf("extended %+v", extended)
			}
		}
		grant, err := admission.ResolveLease(ctx, lapsed.Token)
		if err != nil || grant.UserID != bob.me() || grant.TokenID != lapsed.ID || !grant.Until.Equal(extended.LeaseUntil) || grant.Pool != nil {
			t.Fatalf("a revived token on the proxy: %+v %v", grant, err)
		}
		if got, _ := key.do(http.MethodPost, "/api/v1/tokens/"+live.ID+"/extend", nil); got != http.StatusBadRequest {
			t.Errorf("an extension without a body (livewire wants one, {} at least): %d", got)
		}
		key.must(http.MethodPost, "/api/v1/tokens/"+live.ID+"/extend", map[string]any{}, http.StatusOK, &extended)
		if lease := time.Until(extended.LeaseUntil); lease < 890*time.Second || lease > 900*time.Second {
			t.Fatalf("an extension without leaseSeconds: %s", lease)
		}
		if got, _ := key.do(http.MethodPost, "/api/v1/tokens/"+live.ID+"/extend", map[string]any{"leaseSeconds": 3601}); got != http.StatusBadRequest {
			t.Errorf("an extension above 3600: %d", got)
		}
		for _, c := range []struct {
			who  *caller
			id   string
			want int
		}{{carol, live.ID, 404}, {key, "00000000000000000000000000000000", 404}} {
			if got, _ := c.who.do(http.MethodPost, "/api/v1/tokens/"+c.id+"/extend", map[string]any{}); got != c.want {
				t.Errorf("extend %s: %d, want %d", c.id, got, c.want)
			}
			if got, _ := c.who.do(http.MethodDelete, "/api/v1/tokens/"+c.id, nil); got != c.want {
				t.Errorf("revoke %s: %d, want %d", c.id, got, c.want)
			}
		}
		key.must(http.MethodDelete, "/api/v1/tokens/"+live.ID, nil, http.StatusNoContent, nil)
		key.must(http.MethodDelete, "/api/v1/tokens/"+live.ID, nil, http.StatusNoContent, nil)
		if got, _ := key.do(http.MethodPost, "/api/v1/tokens/"+live.ID+"/extend", map[string]any{}); got != http.StatusConflict {
			t.Fatalf("extending a revoked token: %d", got)
		}
		if _, err := admission.ResolveLease(ctx, live.Token); !errors.Is(err, core.ErrKeyRefused) {
			t.Fatalf("a revoked token on the proxy: %v", err)
		}
		// A lapsed token's revocation is a 204 too, and the proxy refuses it as revoked from then on.
		app.lapse(t, lapsed.ID, time.Minute)
		key.must(http.MethodDelete, "/api/v1/tokens/"+lapsed.ID, nil, http.StatusNoContent, nil)
		if _, err := admission.ResolveLease(ctx, lapsed.Token); !errors.Is(err, core.ErrKeyRefused) {
			t.Fatalf("a revoked lapsed token on the proxy: %v", err)
		}
		if _, err := admission.ResolveLease(ctx, live.Token[:40]+strings.Repeat("A", 39)); !errors.Is(err, core.ErrKeyRefused) {
			t.Fatalf("a wrong secret: %v", err)
		}
	})
}

// A token belongs to the user, not to the key: a second lease key of the user extends and revokes it,
// and revoking the minting key leaves it admitted. A deactivated user's tokens are refused at once.
func TestLeaseTokenBelongsToTheUser(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, app *testApplication) {
		ada, bob := app.signIn(t, "ada"), app.signIn(t, "bob")
		first, second := bob.withKey("lease"), bob.withKey("lease")
		admission := keyAdmission(app.services)
		ctx := context.Background()
		one, two := first.mint("run-1", 0), first.mint("run-2", 0)
		second.must(http.MethodPost, "/api/v1/tokens/"+one.ID+"/extend", map[string]any{}, http.StatusOK, nil)
		second.must(http.MethodDelete, "/api/v1/tokens/"+one.ID, nil, http.StatusNoContent, nil)

		var keys struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		bob.must(http.MethodGet, "/api/v1/keys", nil, http.StatusOK, &keys)
		for _, k := range keys.Items {
			if strings.HasPrefix(first.key, "vmk_"+k.ID) {
				bob.must(http.MethodDelete, "/api/v1/keys/"+k.ID, nil, http.StatusNoContent, nil)
			}
		}
		if got, _ := first.do(http.MethodGet, "/api/v1/usage?label=run-2", nil); got != http.StatusUnauthorized {
			t.Fatalf("the revoked key: %d", got)
		}
		if grant, err := admission.ResolveLease(ctx, two.Token); err != nil || grant.TokenID != two.ID {
			t.Fatalf("a token of a revoked key: %v", err)
		}
		second.must(http.MethodPost, "/api/v1/tokens/"+two.ID+"/extend", map[string]any{}, http.StatusOK, nil)

		ada.must(http.MethodPut, "/api/v1/users/"+bob.me()+"/active", map[string]any{"active": false}, http.StatusOK, nil)
		if _, err := admission.ResolveLease(ctx, two.Token); !errors.Is(err, core.ErrKeyRefused) {
			t.Fatalf("a deactivated user's token: %v", err)
		}
	})
}

// Every lease route refuses a revoked key, an expired one and a deactivated user's with 401, and a key
// without the scope lease with 403.
func TestLeaseRoutesRefuseKeys(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, app *testApplication) {
		ada, bob, carol := app.signIn(t, "ada"), app.signIn(t, "bob"), app.signIn(t, "carol")
		owner := bob.withKey("lease")
		token := owner.mint("run-1", 0)
		routes := []struct {
			method, path string
			body         any
		}{
			{http.MethodPost, "/api/v1/tokens", map[string]any{"label": "x"}},
			{http.MethodPost, "/api/v1/tokens/" + token.ID + "/extend", map[string]any{}},
			{http.MethodDelete, "/api/v1/tokens/" + token.ID, nil},
			{http.MethodGet, "/api/v1/usage?label=run-1", nil},
		}
		revoked, expired, deactivated := bob.withKey("lease"), bob.withKey("lease"), carol.withKey("lease")
		var keys struct {
			Items []struct {
				ID string `json:"id"`
			} `json:"items"`
		}
		bob.must(http.MethodGet, "/api/v1/keys", nil, http.StatusOK, &keys)
		for _, k := range keys.Items {
			switch {
			case strings.HasPrefix(revoked.key, "vmk_"+k.ID):
				bob.must(http.MethodDelete, "/api/v1/keys/"+k.ID, nil, http.StatusNoContent, nil)
			case strings.HasPrefix(expired.key, "vmk_"+k.ID):
				app.sql(t, "UPDATE api_keys SET expires_at = ? WHERE id = ?", time.Now().UTC().Add(-time.Minute), k.ID)
			}
		}
		ada.must(http.MethodPut, "/api/v1/users/"+carol.me()+"/active", map[string]any{"active": false}, http.StatusOK, nil)
		for name, c := range map[string]struct {
			who  *caller
			want int
		}{
			"revoked": {revoked, 401}, "expired": {expired, 401}, "deactivated": {deactivated, 401},
			"read": {bob.withKey("read"), 403}, "write": {bob.withKey("write"), 403}, "inference": {bob.withKey("inference"), 403},
			"all but lease": {bob.withKey("read", "write", "inference"), 403},
		} {
			for _, route := range routes {
				if got, raw := c.who.do(route.method, route.path, route.body); got != c.want {
					t.Errorf("%s key, %s %s: %d, want %d: %s", name, route.method, route.path, got, c.want, raw)
				}
			}
		}
		owner.must(http.MethodPost, "/api/v1/tokens/"+token.ID+"/extend", map[string]any{}, http.StatusOK, nil)
	})
}

// A client of the lease routes (a factory) calls without Origin or Idempotency-Key: the lease routes answer it.
func TestLeaseRoutesWithoutBrowserHeaders(t *testing.T) {
	app := startTestApplication(t, "")
	key := app.signIn(t, "bob").withKey("lease").key
	request, _ := http.NewRequest(http.MethodPost, app.server.URL+"/api/v1/tokens", strings.NewReader(`{"label":"run-1","leaseSeconds":900}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+key)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		t.Fatalf("a mint without browser headers: %d", response.StatusCode)
	}
}

type labelUsage struct {
	Label     string `json:"label"`
	Final     bool   `json:"final"`
	Unmetered int64  `json:"unmetered"`
	Entries   []struct {
		Model        string `json:"model"`
		Kind         string `json:"kind"`
		Billing      string `json:"billing"`
		Tokens       int64  `json:"tokens"`
		CostMicroUSD int64  `json:"costMicroUsd"`
		Unpriced     bool   `json:"unpriced"`
	} `json:"entries"`
}

func (c *caller) usage(label string) labelUsage {
	c.t.Helper()
	var u labelUsage
	c.must(http.MethodGet, "/api/v1/usage?label="+label, nil, http.StatusOK, &u)
	return u
}

// entries renders a usage's lines as model/kind/billing=tokens:cost(:unpriced), in order.
func (u labelUsage) entries() string {
	var parts []string
	for _, e := range u.Entries {
		part := fmt.Sprintf("%s/%s/%s=%d:%d", e.Model, e.Kind, e.Billing, e.Tokens, e.CostMicroUSD)
		if e.Unpriced {
			part += ":unpriced"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, " ")
}

// The usage of a label: the totals of the user's tokens with it, what the database holds and what the
// proxy holds unwritten (a request completed just before the read is in it), per model, kind and
// billing; final only once every token is revoked or lapsed and none has a request in flight;
// unmetered summed; nothing of another user's token of the same label; an unknown label is empty and
// final. A flush moves the usage into the database and changes nothing of the answer.
func TestLeaseUsageByLabel(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, app *testApplication) {
		bob := app.signIn(t, "bob")
		key, carol := bob.withKey("lease"), app.signIn(t, "carol").withKey("lease")
		if u := key.usage("unknown"); !u.Final || u.Unmetered != 0 || u.Entries == nil || len(u.Entries) != 0 || u.Label != "unknown" {
			t.Fatalf("an unknown label: %+v", u)
		}
		if got, _ := key.do(http.MethodGet, "/api/v1/usage?label=a%20b", nil); got != http.StatusBadRequest {
			t.Errorf("a label outside the pattern: %d", got)
		}
		one, two := key.mint("worker-1", 0), key.mint("worker-1", 0)
		other := carol.mint("worker-1", 0)
		// one answered on a subscription, then moved to a key account (two billings); two ran an unpriced
		// model and lost a usage event; carol's token of the same label is not bob's.
		app.meter.put(model.LeaseUsage{TokenID: one.ID, Lines: []model.LeaseUsageLine{
			modelLine("claude-opus-5-5", "input", "list", 10, 50, false), modelLine("claude-opus-5-5", "output", "list", 20, 500, false),
			modelLine("claude-opus-5-5", "input", "billed", 5, 25, false)}})
		app.meter.put(model.LeaseUsage{TokenID: two.ID, Unmetered: 1, InFlight: 1, Lines: []model.LeaseUsageLine{
			modelLine("claude-opus-5-5", "input", "list", 1, 5, false), modelLine("claude-new-9", "output", "list", 7, 700, true)}})
		app.meter.put(model.LeaseUsage{TokenID: other.ID, Unmetered: 5, Lines: []model.LeaseUsageLine{modelLine("claude-opus-5-5", "input", "list", 1000, 1, false)}})
		want := "claude-new-9/output/list=7:700:unpriced claude-opus-5-5/input/billed=5:25 claude-opus-5-5/input/list=11:55 claude-opus-5-5/output/list=20:500"
		u := key.usage("worker-1")
		if u.Final || u.Unmetered != 1 || u.entries() != want {
			t.Fatalf("while the tokens live: %+v\n%s", u, u.entries())
		}
		if err := app.services.leases.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
		if held, batches := app.meter.HeldLeaseUsage([]string{one.ID, two.ID}); len(held[one.ID].Lines) != 0 || held[two.ID].InFlight != 1 || len(batches) != 0 {
			t.Fatalf("a flush takes the usage, not what is in flight: %+v %+v", held, batches)
		}
		if u := key.usage("worker-1"); u.Final || u.Unmetered != 1 || u.entries() != want {
			t.Fatalf("after a flush: %+v\n%s", u, u.entries())
		}
		// A request that completed after the flush, before the read, is in it.
		app.meter.put(model.LeaseUsage{TokenID: one.ID, Lines: []model.LeaseUsageLine{modelLine("claude-opus-5-5", "output", "list", 1, 25, false)}})
		key.must(http.MethodDelete, "/api/v1/tokens/"+one.ID, nil, http.StatusNoContent, nil)
		key.must(http.MethodDelete, "/api/v1/tokens/"+two.ID, nil, http.StatusNoContent, nil)
		if u := key.usage("worker-1"); u.Final || !strings.Contains(u.entries(), "output/list=21:525") {
			t.Fatalf("revoked with a request in flight: %+v", u)
		}
		app.meter.put(model.LeaseUsage{TokenID: two.ID, Unmetered: 1}) // its answer ended without its usage event
		u = key.usage("worker-1")
		if !u.Final || u.Unmetered != 2 || !strings.Contains(u.entries(), "output/list=21:525") {
			t.Fatalf("revoked and quiet: %+v\n%s", u, u.entries())
		}
		if err := app.services.leases.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
		if again := key.usage("worker-1"); again.entries() != u.entries() || again.Unmetered != 2 || !again.Final {
			t.Fatalf("after the last flush: %+v", again)
		}
		// A lapsed token is quiet too, and a revival makes the label live again.
		three := key.mint("worker-2", 60)
		app.lapse(t, three.ID, time.Second)
		if !key.usage("worker-2").Final {
			t.Fatal("a lapsed token is quiet")
		}
		key.must(http.MethodPost, "/api/v1/tokens/"+three.ID+"/extend", map[string]any{}, http.StatusOK, nil)
		if key.usage("worker-2").Final {
			t.Fatal("a revived token is live")
		}
		if u := carol.usage("worker-1"); u.Unmetered != 5 || u.entries() != "claude-opus-5-5/input/list=1000:1" {
			t.Fatalf("carol's own: %+v", u)
		}
	})
}

func modelLine(name, kind, billing string, tokens, cost int64, unpriced bool) model.LeaseUsageLine {
	return model.LeaseUsageLine{Model: name, Kind: kind, Billing: billing, Tokens: tokens, CostMicroUSD: cost, Unpriced: unpriced}
}

// Tokens and their usage are kept 90 days after their lease ran out (a revocation ends it), then the
// housekeeping deletes them.
func TestLeaseHousekeeping(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, app *testApplication) {
		key := app.signIn(t, "bob").withKey("lease")
		old, recent := key.mint("old", 0), key.mint("recent", 0)
		for _, id := range []string{old.ID, recent.ID} {
			app.meter.put(model.LeaseUsage{TokenID: id, Unmetered: 1, Lines: []model.LeaseUsageLine{modelLine("m", "input", "list", 3, 3, false)}})
		}
		if err := app.services.leases.Flush(context.Background()); err != nil {
			t.Fatal(err)
		}
		app.lapse(t, old.ID, 91*24*time.Hour)
		app.lapse(t, recent.ID, 89*24*time.Hour)
		deleted, err := app.services.leases.DeleteExpired(context.Background())
		if err != nil || deleted != 1 {
			t.Fatalf("deleted %d: %v", deleted, err)
		}
		if u := key.usage("old"); len(u.Entries) != 0 || u.Unmetered != 0 {
			t.Fatalf("the old token's usage: %+v", u)
		}
		if u := key.usage("recent"); u.entries() != "m/input/list=3:3" || u.Unmetered != 1 {
			t.Fatalf("the recent token's usage: %+v", u)
		}
		if got, _ := key.do(http.MethodDelete, "/api/v1/tokens/"+old.ID, nil); got != http.StatusNotFound {
			t.Fatalf("a deleted token: %d", got)
		}
	})
}

// Review round 1, major 2: a batch is applied once. A crash after the commit loses the
// acknowledgement: the batch is read once (the database holds it), and its replay adds nothing. A
// batch the database refuses stays the proxy's, read from there, and is answered again.
func TestLeaseBatchesAreAppliedOnce(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, app *testApplication) {
		key := app.signIn(t, "bob").withKey("lease")
		token := key.mint("worker-1", 0)
		ctx := context.Background()
		app.meter.put(model.LeaseUsage{TokenID: token.ID, Unmetered: 1, Lines: []model.LeaseUsageLine{modelLine("m", "input", "list", 3, 30, false)}})
		app.meter.failAcks = 1
		if err := app.services.leases.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		want := "m/input/list=3:30"
		if u := key.usage("worker-1"); u.entries() != want || u.Unmetered != 1 {
			t.Fatalf("committed, not acknowledged: %+v", u)
		}
		if err := app.services.leases.Flush(ctx); err != nil { // the replay
			t.Fatal(err)
		}
		if _, batches := app.meter.HeldLeaseUsage(nil); len(batches) != 0 {
			t.Fatalf("the replay is acknowledged: %+v", batches)
		}
		if u := key.usage("worker-1"); u.entries() != want || u.Unmetered != 1 {
			t.Fatalf("after the replay: %+v", u)
		}

		app.meter.put(model.LeaseUsage{TokenID: token.ID, Lines: []model.LeaseUsageLine{modelLine("m", "thinking", "list", 5, 5, false)}})
		if err := app.services.leases.Flush(ctx); err == nil {
			t.Fatal("a batch the database refuses")
		}
		if _, batches := app.meter.HeldLeaseUsage(nil); len(batches) != 1 {
			t.Fatalf("a refused batch stays the proxy's: %+v", batches)
		}
		if u := key.usage("worker-1"); !strings.Contains(u.entries(), "m/thinking/list=5:5") || !strings.Contains(u.entries(), want) {
			t.Fatalf("a refused batch is read from the proxy: %+v", u.entries())
		}
	})
}
