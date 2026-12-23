package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	livewireclient "github.com/govengers/livewire/client"

	"github.com/mxcd/vibemon/internal/controller"
	"github.com/mxcd/vibemon/internal/core"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

// The accounts of the fake pool that the tests put into named pools.
const (
	claudeAccount = "11111111-1111-4111-8111-111111111111"
	codexAccount  = "codex:ops@example.com"
)

type settings struct {
	Pools []struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Title    string   `json:"title"`
		Accounts []string `json:"accounts"`
		Keys     []string `json:"keys"`
		Kinds    []struct {
			Kind     string `json:"kind"`
			Accounts int    `json:"accounts"`
			Ready    int    `json:"ready"`
		} `json:"kinds"`
	} `json:"pools"`
	Accounts []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"accounts"`
	Keys []struct {
		ID    string   `json:"id"`
		User  string   `json:"user"`
		Pools []string `json:"pools"`
	} `json:"keys"`
}

func (c *caller) settings() (s settings) {
	c.t.Helper()
	c.must(http.MethodGet, "/api/v1/pools/settings", nil, http.StatusOK, &s)
	return s
}

// idOf is the id of the named pool with the name.
func (c *caller) idOf(name string) string {
	c.t.Helper()
	for _, pool := range c.settings().Pools {
		if pool.Name == name {
			return pool.ID
		}
	}
	c.t.Fatalf("no pool %s", name)
	return ""
}

// idsOf are the ids of the named pools with the names; a name of no pool stands for an id of none.
func (c *caller) idsOf(names ...string) []string {
	c.t.Helper()
	ids := make([]string, 0, len(names))
	pools := c.settings().Pools
	for _, name := range names {
		id := name
		for _, pool := range pools {
			if pool.Name == name {
				id = pool.ID
			}
		}
		ids = append(ids, id)
	}
	return ids
}

// poolPath is the admin route of the named pool with the name.
func (c *caller) poolPath(name string) string {
	c.t.Helper()
	return "/api/v1/pools/" + c.idOf(name)
}

// filingOf is the filing id of the account with the name, as the settings page shows it.
func (c *caller) filingOf(name string) string {
	c.t.Helper()
	for _, account := range c.settings().Accounts {
		if account.Name == name {
			return account.ID
		}
	}
	c.t.Fatalf("no account %s", name)
	return ""
}

// makePool makes a named pool with the accounts of the names.
func (c *caller) makePool(name string, accounts ...string) {
	c.t.Helper()
	c.must(http.MethodPost, "/api/v1/pools", map[string]any{"name": name, "title": strings.ToUpper(name)}, http.StatusCreated, nil)
	for _, account := range accounts {
		c.must(http.MethodPut, c.poolPath(name)+"/accounts/"+c.filingOf(account), nil, http.StatusNoContent, nil)
	}
}

// pooledKey is a new pooled key of the signed-in admin with the scopes inference and lease, and its id.
func (c *caller) pooledKey(pools ...string) (*caller, string) {
	c.t.Helper()
	var created struct {
		ID     string   `json:"id"`
		Secret string   `json:"secret"`
		Pooled bool     `json:"pooled"`
		Pools  []string `json:"pools"`
	}
	c.must(http.MethodPost, "/api/v1/keys", map[string]any{"name": "pooled", "scopes": []string{"inference", "lease"}, "pools": c.idsOf(pools...)},
		http.StatusCreated, &created)
	if !created.Pooled || !slices.Equal(created.Pools, slices.Compact(slices.Sorted(slices.Values(pools)))) {
		c.t.Fatalf("a key of %v: %+v", pools, created)
	}
	return &caller{t: c.t, app: c.app, client: &http.Client{}, key: created.Secret}, created.ID
}

func (c *caller) expect(method, path string, body any, status int, contains ...string) {
	c.t.Helper()
	got, raw := c.do(method, path, body)
	if got != status {
		c.t.Errorf("%s %s %v: %d, want %d: %s", method, path, body, got, status, raw)
	}
	for _, part := range contains {
		if !strings.Contains(string(raw), part) {
			c.t.Errorf("%s %s: no %q in %s", method, path, part, raw)
		}
	}
}

// An admin makes, renames and deletes named pools and puts accounts into them; the pool holds the
// filing of an account, so one removed and added again is not in it.
func TestNamedPoolsAreManaged(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, app *testApplication) {
		ada := app.signIn(t, "ada")
		ada.makePool("fast", "team@example.com", "ops@example.com")
		ada.expect(http.MethodPost, "/api/v1/pools", map[string]any{"name": "fast", "title": "again"}, http.StatusConflict)
		for _, name := range []string{"Fast", "-a", "a-", "a_b", strings.Repeat("a", 64)} {
			ada.expect(http.MethodPost, "/api/v1/pools", map[string]any{"name": name, "title": "x"}, http.StatusBadRequest)
		}
		ada.expect(http.MethodPut, ada.poolPath("fast"), map[string]any{"title": "Faster"}, http.StatusOK, `"title":"Faster"`, `"name":"fast"`)
		ada.expect(http.MethodPut, ada.poolPath("fast")+"/accounts/22222222-2222-4222-8222-222222222222", nil, http.StatusNotFound)
		ada.expect(http.MethodPut, ada.poolPath("fast")+"/accounts/"+ada.filingOf("ops@example.com"), nil, http.StatusNoContent)

		s := ada.settings()
		if len(s.Pools) != 1 || len(s.Pools[0].Accounts) != 2 || s.Pools[0].Kinds[0].Accounts != 1 || s.Pools[0].Kinds[0].Ready != 1 ||
			s.Pools[0].Kinds[1].Accounts != 1 {
			t.Fatalf("settings: %+v", s)
		}
		ada.expect(http.MethodGet, "/api/v1/overview", nil, http.StatusOK, `"pools":["fast"]`)
		ada.expect(http.MethodDelete, ada.poolPath("fast")+"/accounts/"+ada.filingOf("ops@example.com"), nil, http.StatusNoContent)
		ada.expect(http.MethodDelete, ada.poolPath("fast")+"/accounts/22222222-2222-4222-8222-222222222222", nil, http.StatusNoContent)

		add := map[string]any{"kind": "claude", "method": "key", "credential": "sk-ant-api-x", "name": "ci"}
		ada.must(http.MethodPost, "/api/v1/accounts", add, http.StatusCreated, nil)
		first := ada.filingOf("ci")
		ada.expect(http.MethodPut, ada.poolPath("fast")+"/accounts/"+first, nil, http.StatusNoContent)
		ada.expect(http.MethodDelete, "/api/v1/accounts/key:ci", nil, http.StatusNoContent)
		var rows int
		if err := app.database.Executor(t.Context()).QueryRowContext(t.Context(), "SELECT count(*) FROM pool_accounts").Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 1 {
			t.Errorf("%d members after the removal, want the one other account", rows)
		}
		ada.must(http.MethodPost, "/api/v1/accounts", add, http.StatusCreated, nil)
		if again := ada.filingOf("ci"); again == first || slices.Contains(ada.settings().Pools[0].Accounts, again) {
			t.Error("an account filed again is in the pool")
		}
		// A pool made again under the name is another one: what still holds the old id reaches nothing.
		old := ada.poolPath("fast")
		ada.expect(http.MethodDelete, old, nil, http.StatusNoContent)
		ada.makePool("fast", "ops@example.com")
		_, keyID := ada.pooledKey("fast")
		filing := ada.filingOf("ops@example.com")
		for _, stale := range []struct {
			method, path string
			body         any
		}{
			{http.MethodPut, old, map[string]any{"title": "stale"}},
			{http.MethodDelete, old, nil},
			{http.MethodPut, old + "/accounts/" + ada.filingOf("team@example.com"), nil},
			{http.MethodDelete, old + "/accounts/" + filing, nil},
			{http.MethodPut, old + "/keys/" + keyID, nil},
			{http.MethodDelete, old + "/keys/" + keyID, nil},
		} {
			ada.expect(stale.method, stale.path, stale.body, http.StatusNotFound)
		}
		if pools := ada.settings().Pools; len(pools) != 1 || pools[0].Title != "FAST" || !slices.Equal(pools[0].Accounts, []string{filing}) ||
			!slices.Equal(pools[0].Keys, []string{keyID}) {
			t.Errorf("the pool made again: %+v", pools)
		}
		ada.expect(http.MethodDelete, ada.poolPath("fast"), nil, http.StatusNoContent)
		ada.expect(http.MethodGet, "/api/v1/audit", nil, http.StatusOK, "made the named pool fast", "into the named pool fast",
			"deleted the named pool fast")
	})
}

// A pooled key is made with its pools by an admin, takes neither read nor write, never becomes pooled
// later, names none of its user, and reaches nothing once its last pool is gone.
func TestPooledKeys(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, app *testApplication) {
		ada, bob := app.signIn(t, "ada"), app.signIn(t, "bob")
		ada.makePool("fast", "team@example.com")
		ada.makePool("large")
		create := func(scopes []string, pools ...string) map[string]any {
			return map[string]any{"name": "k", "scopes": scopes, "pools": ada.idsOf(pools...)}
		}
		bob.expect(http.MethodPost, "/api/v1/keys", create([]string{"inference"}, "fast"), http.StatusForbidden)
		for _, scope := range []string{"read", "write"} {
			ada.expect(http.MethodPost, "/api/v1/keys", create([]string{"inference", scope}, "fast"), http.StatusBadRequest)
		}
		ada.expect(http.MethodPost, "/api/v1/keys", create([]string{"inference"}, "fast", "none"), http.StatusBadRequest, "there is no such pool")

		plain := ada.withKey("inference")
		var keys struct {
			Items []struct {
				ID     string `json:"id"`
				Pooled bool   `json:"pooled"`
			} `json:"items"`
		}
		ada.must(http.MethodGet, "/api/v1/keys", nil, http.StatusOK, &keys)
		ada.expect(http.MethodPut, ada.poolPath("fast")+"/keys/"+keys.Items[0].ID, nil, http.StatusBadRequest, "never gets one")
		plain.expect(http.MethodGet, "/api/v1/pools", nil, http.StatusOK, `"pooled":false`, `"items":[]`)

		key, id := ada.pooledKey("fast", "fast")
		key.expect(http.MethodGet, "/api/v1/pools", nil, http.StatusOK, `"pooled":true`,
			`"name":"fast","title":"FAST","kinds":[{"kind":"claude","accounts":1,"ready":1},{"kind":"codex","accounts":0,"ready":0}]`)
		if _, raw := key.do(http.MethodGet, "/auth/me", nil); strings.Contains(string(raw), "ada@example.com") || strings.Contains(string(raw), "Lovelace") {
			t.Errorf("a pooled key's identity names its user: %s", raw)
		}
		grant, err := keyAdmission(app.services).Resolve(t.Context(), key.key)
		if err != nil || !grant.Pooled || len(grant.Pools) != 1 || grant.Pools[0].Name != "fast" {
			t.Fatalf("grant: %+v, %v", grant, err)
		}
		accounts, err := keyAdmission(app.services).KeyPoolAccounts(t.Context(), grant.Pools[0].ID, grant.KeyID)
		if err != nil || len(accounts) != 1 || !accounts[ada.filingOf("team@example.com")] {
			t.Errorf("accounts: %v, %v", accounts, err)
		}
		if s := ada.settings(); len(s.Keys) != 1 || s.Keys[0].User != "Ada Lovelace" || !slices.Equal(s.Keys[0].Pools, []string{"fast"}) ||
			!slices.Equal(s.Pools[0].Keys, []string{id}) {
			t.Errorf("settings: %+v", s)
		}

		ada.expect(http.MethodPut, ada.poolPath("large")+"/keys/"+id, nil, http.StatusNoContent)
		ada.expect(http.MethodPut, ada.poolPath("large")+"/keys/"+id, nil, http.StatusNoContent)
		ada.expect(http.MethodPut, ada.poolPath("large")+"/keys/00000000000000000000000000000000", nil, http.StatusNotFound)
		// Several pools need a name, on a mint as on the proxy; an unknown and a foreign pool look alike.
		key.expect(http.MethodPost, "/api/v1/tokens", map[string]any{"label": "r"}, http.StatusBadRequest,
			"the key may use several pools, name one: fast, large")
		key.expect(http.MethodPost, "/api/v1/tokens", map[string]any{"label": "r", "pool": "large"}, http.StatusCreated, `"pool":"large"`)
		ada.makePool("foreign")
		_, foreign := key.do(http.MethodPost, "/api/v1/tokens", map[string]any{"label": "r", "pool": "foreign"})
		_, unknown := key.do(http.MethodPost, "/api/v1/tokens", map[string]any{"label": "r", "pool": "unknown"})
		key.expect(http.MethodPost, "/api/v1/tokens", map[string]any{"label": "r", "pool": "foreign"}, http.StatusForbidden)
		if string(foreign) != string(unknown) {
			t.Errorf("a foreign and an unknown pool differ: %s, %s", foreign, unknown)
		}

		ada.expect(http.MethodDelete, ada.poolPath("large")+"/keys/"+id, nil, http.StatusNoContent)
		key.expect(http.MethodPost, "/api/v1/tokens", map[string]any{"label": "r"}, http.StatusCreated, `"pool":"fast"`)
		ada.expect(http.MethodDelete, ada.poolPath("fast"), nil, http.StatusNoContent)
		key.expect(http.MethodGet, "/api/v1/pools", nil, http.StatusOK, `"pooled":true`, `"items":[]`)
		key.expect(http.MethodPost, "/api/v1/tokens", map[string]any{"label": "r"}, http.StatusForbidden)
		if grant, err := keyAdmission(app.services).Resolve(t.Context(), key.key); err != nil || !grant.Pooled || len(grant.Pools) != 0 {
			t.Errorf("a key without a pool left: %+v, %v", grant, err)
		}
	})
}

// A key extends a lease of its own kind alone: without pools one without, pooled one of a pool it is
// on. A lapsed lease is no other.
func TestExtendMatrix(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, app *testApplication) {
		ada := app.signIn(t, "ada")
		ada.makePool("fast")
		ada.makePool("large")
		plain := ada.withKey("lease")
		fast, _ := ada.pooledKey("fast")
		large, _ := ada.pooledKey("large")
		unpooled, pooled := plain.mint("plain", 0), fast.mint("pooled", 0)
		for _, lapsed := range []bool{false, true} {
			if lapsed {
				lapse(t, app, unpooled.ID, pooled.ID)
			}
			for _, cell := range []struct {
				name  string
				token mintedToken
				by    *caller
				want  int
			}{
				{"a lease without a pool by a key with one", unpooled, fast, http.StatusForbidden},
				{"a lease of a pool by a key without", pooled, plain, http.StatusForbidden},
				{"a lease of a pool by a key of another", pooled, large, http.StatusForbidden},
				{"a lease of a pool by a browser session", pooled, ada, http.StatusForbidden},
				{"a lease without a pool", unpooled, plain, http.StatusOK},
				{"a lease of a pool", pooled, fast, http.StatusOK},
			} {
				if got, raw := cell.by.do(http.MethodPost, "/api/v1/tokens/"+cell.token.ID+"/extend", map[string]any{}); got != cell.want {
					t.Errorf("%s (lapsed %v): %d, want %d: %s", cell.name, lapsed, got, cell.want, raw)
				}
			}
		}
	})
}

// lapse ends the leases of the tokens an hour ago.
func lapse(t *testing.T, app *testApplication, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := app.database.Executor(t.Context()).ExecContext(t.Context(), "UPDATE lease_tokens SET lease_until = $1 WHERE id = $2",
			time.Now().Add(-time.Hour).UTC(), id); err != nil {
			t.Fatal(err)
		}
	}
}

// A lease lasts while any key of its user that is not revoked and may lease is on its pool, expired
// or not; a closed pool is judged before a lapsed lease, and a pool made again opens nothing.
func TestLeaseFollowsItsPool(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, app *testApplication) {
		ada := app.signIn(t, "ada")
		ada.makePool("fast")
		first, firstID := ada.pooledKey("fast")
		token := first.mint("run", 0)
		resolve := func() error {
			grant, err := keyAdmission(app.services).ResolveLease(context.Background(), token.Token)
			if err == nil && (grant.Pool == nil || grant.Pool.Name != "fast") {
				t.Fatalf("grant: %+v", grant)
			}
			return err
		}
		second, secondID := ada.pooledKey("fast")
		ada.expect(http.MethodDelete, "/api/v1/keys/"+firstID, nil, http.StatusNoContent)
		if err := resolve(); err != nil {
			t.Fatalf("after the first key is replaced: %v", err)
		}
		if _, err := app.database.Executor(t.Context()).ExecContext(t.Context(), "UPDATE api_keys SET expires_at = $1 WHERE id = $2",
			time.Now().Add(-time.Hour).UTC(), secondID); err != nil {
			t.Fatal(err)
		}
		if err := resolve(); err != nil {
			t.Fatalf("with an expired key: %v", err)
		}
		if got, raw := second.do(http.MethodGet, "/api/v1/pools", nil); got != http.StatusUnauthorized {
			t.Errorf("an expired key: %d: %s", got, raw)
		}
		var inference struct {
			ID string `json:"id"`
		}
		ada.must(http.MethodPost, "/api/v1/keys", map[string]any{"name": "i", "scopes": []string{"inference"}, "pools": ada.idsOf("fast")},
			http.StatusCreated, &inference)
		ada.expect(http.MethodDelete, "/api/v1/keys/"+secondID, nil, http.StatusNoContent)
		if err := resolve(); !errors.Is(err, core.ErrLeasePool) {
			t.Errorf("after the last key that may lease: %v", err)
		}
		lapse(t, app, token.ID)
		if err := resolve(); !errors.Is(err, core.ErrLeasePool) {
			t.Errorf("a lapsed lease of a closed pool: %v", err)
		}
		_, thirdID := ada.pooledKey("fast")
		if err := resolve(); !errors.Is(err, core.ErrLeaseLapsed) {
			t.Errorf("a lapsed lease of an open pool: %v", err)
		}
		ada.expect(http.MethodDelete, ada.poolPath("fast"), nil, http.StatusNoContent)
		ada.makePool("fast")
		ada.expect(http.MethodPut, ada.poolPath("fast")+"/keys/"+thirdID, nil, http.StatusNoContent)
		if err := resolve(); !errors.Is(err, core.ErrLeasePool) {
			t.Errorf("a pool made again under the name: %v", err)
		}
	})
}

// A run's account goes to those who may see the account, its pool to admins and the run's user; an
// account's pools to those who manage it.
func TestRunHidesForeignNames(t *testing.T) {
	app := startTestApplication(t, "")
	ada, bob, carol := app.signIn(t, "ada"), app.signIn(t, "bob"), app.signIn(t, "carol")
	ada.makePool("fast", "team@example.com", "ops@example.com")
	ada.expect(http.MethodPost, "/api/v1/accounts/"+codexAccount+"/shares", map[string]any{"userId": carol.me()}, http.StatusNoContent)
	app.pool.mutex.Lock()
	app.pool.runs = []model.PoolRun{
		{ID: "on-a-foreign-account", Account: claudeAccount, UserID: bob.me(), Pool: "fast"},
		{ID: "on-a-shared-account", Account: codexAccount, UserID: bob.me(), Pool: "fast"},
	}
	app.pool.mutex.Unlock()
	type overview struct {
		Accounts []struct {
			Pools []string `json:"pools"`
		} `json:"accounts"`
		Runs []struct{ ID, Account, Pool string } `json:"runs"`
	}
	seen := func(who *caller) (o overview) {
		who.must(http.MethodGet, "/api/v1/overview", nil, http.StatusOK, &o)
		return o
	}
	if o := seen(bob); len(o.Runs) != 2 || o.Runs[0].Account != "" || o.Runs[1].Account != "" || o.Runs[0].Pool != "fast" {
		t.Errorf("the run's user: %+v", o.Runs)
	}
	if o := seen(carol); len(o.Runs) != 1 || o.Runs[0].Account != codexAccount || o.Runs[0].Pool != "" || len(o.Accounts) != 1 || len(o.Accounts[0].Pools) != 0 {
		t.Errorf("a user of the account: %+v", o)
	}
	if o := seen(ada); len(o.Runs) != 2 || o.Runs[0].Account != claudeAccount || o.Runs[0].Pool != "fast" {
		t.Errorf("an admin: %+v", o.Runs)
	}
}

// A subscription to the pools is loaded again for every change, with the key read anew.
func TestPoolsOverTheSocket(t *testing.T) {
	app := startTestApplication(t, "")
	ada := app.signIn(t, "ada")
	ada.makePool("fast")
	key, id := ada.pooledKey("fast")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	client, err := livewireclient.New(&livewireclient.Options{BaseURL: app.server.URL + controller.BasePath, APIKey: key.key})
	if err != nil {
		t.Fatal(err)
	}
	pushes, err := livewireclient.Subscribe[struct {
		Pooled bool `json:"pooled"`
		Items  []struct {
			Name string `json:"name"`
		} `json:"items"`
	}](ctx, client, "pools", nil)
	if err != nil {
		t.Fatal(err)
	}
	until := func(pools int) {
		t.Helper()
		for push := range pushes {
			if push.Err == nil && len(push.Data.Items) == pools && push.Data.Pooled {
				return
			}
		}
		t.Fatalf("no push with %d pools", pools)
	}
	until(1)
	ada.expect(http.MethodDelete, ada.poolPath("fast")+"/keys/"+id, nil, http.StatusNoContent)
	until(0)
}

// A database that is away is no refused credential: the proxy answers 503 on it, and a harness keeps
// its key.
func TestDatabaseAwayIsNot401(t *testing.T) {
	app := startTestApplication(t, "")
	ada := app.signIn(t, "ada")
	ada.makePool("fast")
	key, _ := ada.pooledKey("fast")
	token := key.mint("run", 0)
	admission := keyAdmission(app.services)
	if err := app.database.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if _, err := admission.Resolve(ctx, key.key); err == nil || errors.Is(err, core.ErrKeyRefused) || errors.Is(err, core.ErrKeyNotForInference) {
		t.Errorf("a key: %v", err)
	}
	if _, err := admission.ResolveLease(ctx, token.Token); err == nil || errors.Is(err, core.ErrKeyRefused) || errors.Is(err, core.ErrLeasePool) {
		t.Errorf("a lease: %v", err)
	}
	if _, err := admission.KeyPoolAccounts(ctx, "x", "y"); err == nil || errors.Is(err, core.ErrPoolClosed) {
		t.Errorf("a key's accounts without a database: %v", err)
	}
	if _, err := admission.LeasePoolAccounts(ctx, "x", "y"); err == nil || errors.Is(err, core.ErrLeasePool) {
		t.Errorf("a lease's accounts without a database: %v", err)
	}
}

// Withdrawn between the resolution and the read of the pool's accounts, a key and a lease are answered
// no account, also none put into the pool meanwhile.
func TestPoolAccountsAreAuthorizedInTheirRead(t *testing.T) {
	app := startTestApplication(t, "")
	ada := app.signIn(t, "ada")
	ada.makePool("fast")
	key, id := ada.pooledKey("fast")
	token := key.mint("run", 0)
	admission := keyAdmission(app.services)
	grant, err := admission.Resolve(t.Context(), key.key)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := admission.ResolveLease(t.Context(), token.Token)
	if err != nil || lease.Pool == nil {
		t.Fatalf("%+v, %v", lease, err)
	}
	// Another key stays on the pool: that somebody may use it opens it to nobody else.
	ada.expect(http.MethodPost, "/api/v1/keys", map[string]any{"name": "stays", "scopes": []string{"inference"}, "pools": ada.idsOf("fast")},
		http.StatusCreated)
	ada.expect(http.MethodDelete, ada.poolPath("fast")+"/keys/"+id, nil, http.StatusNoContent)
	ada.expect(http.MethodPut, ada.poolPath("fast")+"/accounts/"+ada.filingOf("team@example.com"), nil, http.StatusNoContent)
	if accounts, err := admission.KeyPoolAccounts(t.Context(), grant.Pools[0].ID, grant.KeyID); !errors.Is(err, core.ErrPoolClosed) || accounts != nil {
		t.Errorf("a key: %v, %v", accounts, err)
	}
	if accounts, err := admission.LeasePoolAccounts(t.Context(), lease.Pool.ID, lease.TokenID); !errors.Is(err, core.ErrLeasePool) || accounts != nil {
		t.Errorf("a lease: %v, %v", accounts, err)
	}
}

// socketFrame is what the server sends: the answer to a request (ID) or a push (Kind).
type socketFrame struct {
	ID      string          `json:"id"`
	OK      bool            `json:"ok"`
	Status  int             `json:"status"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
	Error   json.RawMessage `json:"error"`
}

// dialSocket opens the live socket as the caller: with its API key, or as a browser with its session
// and the dashboard's origin. The Go client of livewire takes API keys only, so the frames are spoken
// here.
func dialSocket(t *testing.T, c *caller) *websocket.Conn {
	t.Helper()
	address, err := url.Parse(c.app.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{}
	if c.key != "" {
		header.Set("Authorization", "Bearer "+c.key)
	} else {
		header.Set("Origin", c.app.server.URL)
		for _, cookie := range c.client.Jar.Cookies(address) {
			header.Add("Cookie", cookie.String())
		}
	}
	connection, response, err := websocket.DefaultDialer.DialContext(t.Context(), "ws://"+address.Host+controller.BasePath+"/socket", header)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	t.Cleanup(func() { _ = connection.Close() })
	_ = connection.SetReadDeadline(time.Now().Add(30 * time.Second))
	return connection
}

// settingsSocket subscribes the browser session to the settings page's live read and answers a wait
// for a push of which holds is true.
func settingsSocket(t *testing.T, c *caller) func(t *testing.T, holds func(s settings) bool) {
	t.Helper()
	connection := dialSocket(t, c)
	if err := connection.WriteJSON(map[string]string{"id": "1", "op": "subscribe", "target": "namedPoolSettings"}); err != nil {
		t.Fatal(err)
	}
	return func(t *testing.T, holds func(s settings) bool) {
		t.Helper()
		last := ""
		_ = connection.SetReadDeadline(time.Now().Add(15 * time.Second))
		for {
			var frame socketFrame
			if err := connection.ReadJSON(&frame); err != nil {
				t.Fatalf("no push showed the change (%v); the last one: %s", err, last)
			}
			if frame.Error != nil || frame.Kind == "error" {
				t.Fatalf("the live read failed: %s %s", frame.Error, frame.Payload)
			}
			if frame.Kind == "" {
				continue // the answer to the subscribe
			}
			last = string(frame.Payload)
			var s settings
			if err := json.Unmarshal(frame.Payload, &s); err != nil {
				t.Fatal(err)
			}
			if holds(s) {
				return
			}
		}
	}
}

// The socket opens the managing of named pools to the same caller as REST: an admin in a browser
// session, not a user and not an admin's key.
func TestOnlyAdminsInASessionManagePoolsOverTheSocket(t *testing.T) {
	app := startTestApplication(t, "")
	ada, bob := app.signIn(t, "ada"), app.signIn(t, "bob")
	ada.makePool("fast", "team@example.com")
	filing := ada.filingOf("team@example.com")
	_, keyID := ada.pooledKey("fast")
	fast := ada.idOf("fast")
	account := map[string]string{"id": fast, "accountId": filing}
	key := map[string]string{"id": fast, "keyId": keyID}
	named := map[string]string{"id": fast}
	requests := []map[string]any{
		{"op": "query", "target": "namedPoolSettings"},
		{"op": "subscribe", "target": "namedPoolSettings"},
		{"op": "call", "target": "createNamedPool", "body": map[string]any{"name": "large", "title": "Large"}},
		{"op": "call", "target": "renameNamedPool", "params": named, "body": map[string]any{"title": "Other"}},
		{"op": "call", "target": "removeNamedPoolAccount", "params": account},
		{"op": "call", "target": "addNamedPoolAccount", "params": account},
		{"op": "call", "target": "removeNamedPoolKey", "params": key},
		{"op": "call", "target": "addNamedPoolKey", "params": key},
		{"op": "call", "target": "deleteNamedPool", "params": named},
	}
	answers := func(who *caller) (statuses []int) {
		connection := dialSocket(t, who)
		for i, request := range requests {
			id := strconv.Itoa(i + 1)
			frame := maps.Clone(request)
			frame["id"] = id
			if frame["op"] == "call" {
				frame["idempotencyKey"] = uuid.NewString()
			}
			if err := connection.WriteJSON(frame); err != nil {
				t.Fatal(err)
			}
			for {
				var answer socketFrame
				if err := connection.ReadJSON(&answer); err != nil {
					t.Fatal(err)
				}
				if answer.ID == id {
					statuses = append(statuses, answer.Status)
					break
				}
			}
		}
		return statuses
	}
	before := ada.settings()
	for name, who := range map[string]*caller{"a user": bob, "an admin's write key": ada.withKey("write"), "a user's write key": bob.withKey("write")} {
		for i, status := range answers(who) {
			if status != http.StatusForbidden {
				t.Errorf("%s, %v: %d, want 403", name, requests[i]["target"], status)
			}
		}
	}
	if after := ada.settings(); !reflect.DeepEqual(before.Pools, after.Pools) {
		t.Errorf("a refused request changed the pools: %+v, %+v", before.Pools, after.Pools)
	}
	want := []int{200, 200, 201, 200, 204, 204, 204, 204, 204}
	if got := answers(ada); !slices.Equal(got, want) {
		t.Errorf("an admin's session: %v, want %v", got, want)
	}
}

// The README's way back to a version without named pools, as it is written there: every pooled key
// and every lease of a pool is revoked, lapsed ones too, nothing else is, and the count says 0.
func TestReadmeWayBack(t *testing.T) {
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, after, found := strings.Cut(string(readme), "#### Going back to a version without named pools")
	_, block, opened := strings.Cut(after, "```sql\n")
	block, _, closed := strings.Cut(block, "```")
	if !found || !opened || !closed {
		t.Fatal("the README has no SQL for the way back")
	}
	var statements []string
	for _, statement := range strings.Split(block, ";") {
		if statement = strings.TrimSpace(statement); statement != "" {
			statements = append(statements, statement)
		}
	}
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			databaseURL, driver := "", "sqlite"
			if dialect == "postgres" {
				databaseURL, driver = testdatabase.PostgresURL(t), "pgx"
			}
			app := startTestApplication(t, databaseURL)
			ada := app.signIn(t, "ada")
			ada.makePool("fast")
			plain := ada.withKey("inference", "lease")
			pooled, _ := ada.pooledKey("fast")
			kept, live, lapsed := plain.mint("kept", 0), pooled.mint("live", 0), pooled.mint("lapsed", 0)
			lapse(t, app, lapsed.ID)

			source := databaseURL
			if dialect == "sqlite" {
				source = app.sqlitePath
			}
			db, err := sql.Open(driver, source)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			connection, err := db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer connection.Close()
			last := len(statements) - 1
			for _, statement := range statements[:last] {
				if _, err := connection.ExecContext(t.Context(), statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
			var left int
			if err := connection.QueryRowContext(t.Context(), statements[last]).Scan(&left); err != nil {
				t.Fatalf("%s: %v", statements[last], err)
			}
			if left != 0 {
				t.Errorf("the count says %d", left)
			}

			admission := keyAdmission(app.services)
			if _, err := admission.Resolve(t.Context(), pooled.key); !errors.Is(err, core.ErrKeyRefused) {
				t.Errorf("the pooled key: %v", err)
			}
			for name, token := range map[string]mintedToken{"live": live, "lapsed": lapsed} {
				if _, err := admission.ResolveLease(t.Context(), token.Token); !errors.Is(err, core.ErrKeyRefused) {
					t.Errorf("the %s lease of a pool: %v", name, err)
				}
			}
			if _, err := admission.Resolve(t.Context(), plain.key); err != nil {
				t.Errorf("the key without pools: %v", err)
			}
			if _, err := admission.ResolveLease(t.Context(), kept.Token); err != nil {
				t.Errorf("the lease without a pool: %v", err)
			}
		})
	}
}

// The settings page shows what its live read pushes and reloads nothing by itself: every kind of
// change must push, made through the API or in the vault alone.
func TestPoolSettingsFollowEveryChange(t *testing.T) {
	app := startTestApplication(t, "")
	ada := app.signIn(t, "ada")
	shows := settingsSocket(t, ada)
	shows(t, func(s settings) bool { return len(s.Pools) == 0 && len(s.Accounts) == 2 })

	var keyID, filing string
	add := map[string]any{"kind": "claude", "method": "key", "credential": "sk-ant-api-x", "name": "ci"}
	filed := func(s settings) string {
		for _, account := range s.Accounts {
			if account.Name == "ci" {
				return account.ID
			}
		}
		return ""
	}
	for _, step := range []struct {
		name   string
		change func(t *testing.T)
		holds  func(s settings) bool
	}{
		{"a pool made", func(t *testing.T) { ada.makePool("fast") },
			func(s settings) bool { return len(s.Pools) == 1 }},
		{"a pool renamed", func(t *testing.T) {
			ada.expect(http.MethodPut, ada.poolPath("fast"), map[string]any{"title": "Faster"}, http.StatusOK)
		}, func(s settings) bool { return len(s.Pools) == 1 && s.Pools[0].Title == "Faster" }},
		{"an account added to the vault", func(t *testing.T) {
			ada.must(http.MethodPost, "/api/v1/accounts", add, http.StatusCreated, nil)
		}, func(s settings) bool { filing = filed(s); return filing != "" }},
		{"an account put into a pool", func(t *testing.T) {
			ada.expect(http.MethodPut, ada.poolPath("fast")+"/accounts/"+filing, nil, http.StatusNoContent)
		}, func(s settings) bool { return len(s.Pools) == 1 && len(s.Pools[0].Accounts) == 1 }},
		{"an account that is ready no more", func(t *testing.T) {
			until := time.Now().Add(time.Hour)
			app.pool.mutex.Lock()
			for i := range app.pool.accounts {
				app.pool.accounts[i].BenchedUntil = &until
			}
			app.pool.mutex.Unlock()
			app.pool.changed()
		}, func(s settings) bool {
			return len(s.Pools) == 1 && s.Pools[0].Kinds[0].Accounts == 1 && s.Pools[0].Kinds[0].Ready == 0
		}},
		{"an account taken out of a pool", func(t *testing.T) {
			ada.expect(http.MethodDelete, ada.poolPath("fast")+"/accounts/"+filing, nil, http.StatusNoContent)
		}, func(s settings) bool { return len(s.Pools) == 1 && len(s.Pools[0].Accounts) == 0 }},
		{"an account removed", func(t *testing.T) {
			ada.expect(http.MethodDelete, "/api/v1/accounts/key:ci", nil, http.StatusNoContent)
		}, func(s settings) bool { return filed(s) == "" }},
		{"an account filed again", func(t *testing.T) {
			ada.must(http.MethodPost, "/api/v1/accounts", add, http.StatusCreated, nil)
		}, func(s settings) bool { again := filed(s); return again != "" && again != filing }},
		{"an account removed in the vault alone", func(t *testing.T) {
			if err := app.pool.Remove("key:ci"); err != nil {
				t.Fatal(err)
			}
			app.pool.changed()
		}, func(s settings) bool { return filed(s) == "" }},
		{"a pooled key made", func(t *testing.T) { _, keyID = ada.pooledKey("fast") },
			func(s settings) bool { return len(s.Keys) == 1 && len(s.Pools) == 1 && len(s.Pools[0].Keys) == 1 }},
		{"a pool withdrawn from a key", func(t *testing.T) {
			ada.expect(http.MethodDelete, ada.poolPath("fast")+"/keys/"+keyID, nil, http.StatusNoContent)
		}, func(s settings) bool { return len(s.Keys) == 1 && len(s.Keys[0].Pools) == 0 }},
		{"a pool opened to a key", func(t *testing.T) {
			ada.expect(http.MethodPut, ada.poolPath("fast")+"/keys/"+keyID, nil, http.StatusNoContent)
		}, func(s settings) bool { return len(s.Keys) == 1 && len(s.Keys[0].Pools) == 1 }},
		{"a key revoked", func(t *testing.T) {
			ada.expect(http.MethodDelete, "/api/v1/keys/"+keyID, nil, http.StatusNoContent)
		}, func(s settings) bool { return len(s.Keys) == 0 }},
		{"a pool deleted", func(t *testing.T) {
			ada.expect(http.MethodDelete, ada.poolPath("fast"), nil, http.StatusNoContent)
		}, func(s settings) bool { return len(s.Pools) == 0 }},
	} {
		t.Run(step.name, func(t *testing.T) {
			ada.t = t
			step.change(t)
			shows(t, step.holds)
		})
	}
}
