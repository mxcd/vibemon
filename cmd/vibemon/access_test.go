package main

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/mxcd/vibemon/internal/testdatabase"
)

// Every route answers every kind of caller as the checks say (one row per route): nobody gets 401,
// a read key reads, a write key also writes, an inference key reads nothing, keys never manage
// keys, only an admin sets the order and the users' roles, and a lease key opens the four lease
// routes and the named pools and nothing else (a session holds every scope, but extends no lease).
func TestEveryRouteAuthorizes(t *testing.T) {
	app := startTestApplication(t, "")
	ada, bob := app.signIn(t, "ada"), app.signIn(t, "bob")
	carolID := app.signIn(t, "carol").me()
	callers := map[string]*caller{
		"anonymous": app.anonymous(t), "user": bob, "admin": ada,
		"read key": bob.withKey("read"), "write key": bob.withKey("write"), "inference key": bob.withKey("inference"),
		"admin write key": ada.withKey("write"), "lease key": bob.withKey("lease"),
	}
	const (
		ok        = 200
		created   = 201
		none      = 204
		denied    = 403
		anonymous = 401
	)
	account := "11111111-1111-4111-8111-111111111111"
	routes := []struct {
		method, path string
		body         any
		want         map[string]int // by caller; a missing caller is denied
	}{
		{"GET", "/api/v1/me", nil, map[string]int{"user": ok, "admin": ok, "read key": ok, "write key": ok, "admin write key": ok}},
		{"GET", "/api/v1/overview", nil, map[string]int{"user": ok, "admin": ok, "read key": ok, "write key": ok, "admin write key": ok}},
		{"GET", "/api/v1/rundown?range=24h", nil, map[string]int{"user": ok, "admin": ok, "read key": ok, "write key": ok, "admin write key": ok}},
		{"GET", "/api/v1/users", nil, map[string]int{"user": ok, "admin": ok, "read key": ok, "write key": ok, "admin write key": ok}},
		{"GET", "/api/v1/audit", nil, map[string]int{"user": ok, "admin": ok, "read key": ok, "write key": ok, "admin write key": ok}},
		{"GET", "/api/v1/keys", nil, map[string]int{"user": ok, "admin": ok}},
		{"POST", "/api/v1/keys", map[string]any{"name": "x", "scopes": []string{"read"}}, map[string]int{"user": created, "admin": created}},
		{"POST", "/api/v1/refresh", nil, map[string]int{"user": none, "admin": none, "write key": none, "admin write key": none}},
		// The admin adds the account first; an admin may write it again, bob may not write ada's account
		// and is told why (review round 3, finding 5).
		{"POST", "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "sk-ant-oat01-x", "email": "new@example.com"},
			map[string]int{"admin": created, "admin write key": created, "user": 400, "write key": 400}},
		// Bob does not own the admins' account: he may not see it, so it does not exist for him.
		{"PUT", "/api/v1/accounts/" + account + "/reserve", map[string]any{"percent": 20},
			map[string]int{"admin": none, "admin write key": none}},
		{"POST", "/api/v1/accounts/" + account + "/shares", map[string]any{"userId": carolID},
			map[string]int{"user": 404, "admin": none, "write key": 404, "admin write key": none}},
		{"DELETE", "/api/v1/accounts/" + account + "/shares/" + carolID, nil,
			map[string]int{"user": 404, "admin": none, "write key": 404, "admin write key": 404}},
		{"PUT", "/api/v1/order/claude", map[string]any{"keys": []string{"auto"}}, map[string]int{"admin": none, "admin write key": none}},
		{"PUT", "/api/v1/users/" + carolID + "/role", map[string]any{"role": "user"}, map[string]int{"admin": ok, "admin write key": ok}},
		{"PUT", "/api/v1/users/" + carolID + "/active", map[string]any{"active": true}, map[string]int{"admin": ok, "admin write key": ok}},
		{"DELETE", "/api/v1/keys/00000000000000000000000000000000", nil, map[string]int{"user": 404, "admin": 404}},
		{"DELETE", "/api/v1/accounts/no-such-account", nil, map[string]int{"user": 404, "admin": 404, "write key": 404, "admin write key": 404}},
		{"GET", "/api/v1/pools", nil, map[string]int{"user": ok, "admin": ok, "inference key": ok, "lease key": ok}},
		// The named pools are managed by an admin in a browser session: no key, not an admin's either.
		{"GET", "/api/v1/pools/settings", nil, map[string]int{"admin": ok}},
		{"POST", "/api/v1/pools", map[string]any{"name": "fast", "title": "Fast"}, map[string]int{"admin": created}},
		{"PUT", "/api/v1/pools/" + account, map[string]any{"title": "None"}, map[string]int{"admin": 404}},
		{"DELETE", "/api/v1/pools/" + account, nil, map[string]int{"admin": 404}},
		{"PUT", "/api/v1/pools/" + account + "/accounts/" + account, nil, map[string]int{"admin": 404}},
		{"DELETE", "/api/v1/pools/" + account + "/accounts/" + account, nil, map[string]int{"admin": 404}},
		{"PUT", "/api/v1/pools/" + account + "/keys/00000000000000000000000000000000", nil, map[string]int{"admin": 404}},
		{"DELETE", "/api/v1/pools/" + account + "/keys/00000000000000000000000000000000", nil, map[string]int{"admin": 404}},
		{"POST", "/api/v1/tokens", map[string]any{"label": "run-1"}, map[string]int{"user": created, "admin": created, "lease key": created}},
		{"POST", "/api/v1/tokens/00000000000000000000000000000000/extend", map[string]any{}, map[string]int{"lease key": 404}},
		{"DELETE", "/api/v1/tokens/00000000000000000000000000000000", nil, map[string]int{"user": 404, "admin": 404, "lease key": 404}},
		{"GET", "/api/v1/usage?label=run-1", nil, map[string]int{"user": ok, "admin": ok, "lease key": ok}},
	}
	names := slices.Sorted(maps.Keys(callers)) // in order: a share made by "admin" is gone for "admin write key"
	for _, route := range routes {
		for _, name := range names {
			who := callers[name]
			want, listed := route.want[name]
			switch {
			case name == "anonymous":
				want = anonymous
			case !listed:
				want = denied
			}
			t.Run(fmt.Sprintf("%s %s as %s", route.method, route.path, name), func(t *testing.T) {
				who.t = t
				if got, body := who.do(route.method, route.path, route.body); got != want {
					t.Fatalf("%d, want %d: %s", got, want, body)
				}
			})
		}
	}
}

// The same routes answer on PostgreSQL: the API's queries run on both dialects.
func TestAPIOnPostgres(t *testing.T) {
	app := startTestApplication(t, testdatabase.PostgresURL(t))
	bob := app.signIn(t, "bob")
	key := bob.withKey("read", "write")
	key.must(http.MethodGet, "/api/v1/overview", nil, http.StatusOK, nil)
	key.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "key", "credential": "sk-ant-api-x", "name": "bob-key"},
		http.StatusCreated, nil)
	var audit []struct {
		Action string `json:"action"`
	}
	bob.must(http.MethodGet, "/api/v1/audit", nil, http.StatusOK, &struct {
		Items *[]struct {
			Action string `json:"action"`
		} `json:"items"`
	}{Items: &audit})
	if len(audit) < 2 {
		t.Fatalf("audit: %+v", audit)
	}
}
