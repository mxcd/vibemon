package main

import (
	"encoding/json"
	"net/http"
	"testing"
)

// answer is the JSON of an answer, its keys sorted: what a test compares a shape with, field for field.
func answer(t *testing.T, raw []byte, leaveOut ...string) string {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	for _, field := range leaveOut {
		if _, there := decoded[field]; !there {
			t.Fatalf("no field %s: %s", field, raw)
		}
		delete(decoded, field)
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// Without a named pool GET /pools says that the caller is not pooled, to a browser session and to a
// key of either scope that opens it.
func TestPoolsShape(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, app *testApplication) {
		bob := app.signIn(t, "bob")
		for name, who := range map[string]*caller{"session": bob, "lease key": bob.withKey("lease"), "inference key": bob.withKey("inference")} {
			got, raw := who.do(http.MethodGet, "/api/v1/pools", nil)
			if got != http.StatusOK {
				t.Fatalf("%s: %d: %s", name, got, raw)
			}
			if shape := answer(t, raw); shape != `{"items":[],"pooled":false}` {
				t.Errorf("%s: %s", name, shape)
			}
		}
	})
}

// A mint always says the pool of the lease, "" without one; a named pool that the key may not use is
// a 403 and mints nothing. Only an API key extends a lease, a browser session never.
func TestMintAnswersThePool(t *testing.T) {
	forEachDatabase(t, func(t *testing.T, app *testApplication) {
		bob := app.signIn(t, "bob")
		key := bob.withKey("lease")
		for name, body := range map[string]map[string]any{"no pool": {"label": "run-1"}, "an empty pool": {"label": "run-1", "pool": ""}} {
			got, raw := key.do(http.MethodPost, "/api/v1/tokens", body)
			if got != http.StatusCreated {
				t.Fatalf("%s: %d: %s", name, got, raw)
			}
			if shape := answer(t, raw, "id", "token", "leaseUntil"); shape != `{"label":"run-1","pool":""}` {
				t.Errorf("%s: %s", name, shape)
			}
		}
		for name, who := range map[string]*caller{"session": bob, "key": key} {
			if got, raw := who.do(http.MethodPost, "/api/v1/tokens", map[string]any{"label": "run-2", "pool": "fast"}); got != http.StatusForbidden {
				t.Errorf("%s, a named pool: %d, want 403: %s", name, got, raw)
			}
		}
		var tokens int
		if err := app.database.Executor(t.Context()).QueryRowContext(t.Context(), "SELECT count(*) FROM lease_tokens").Scan(&tokens); err != nil {
			t.Fatal(err)
		}
		if tokens != 2 {
			t.Errorf("%d tokens, want the 2 without a pool", tokens)
		}
		token := key.mint("run-3", 0)
		path := "/api/v1/tokens/" + token.ID + "/extend"
		if got, raw := bob.do(http.MethodPost, path, map[string]any{}); got != http.StatusForbidden {
			t.Errorf("an extension by a browser session: %d, want 403: %s", got, raw)
		}
		got, raw := key.do(http.MethodPost, path, map[string]any{})
		if got != http.StatusOK {
			t.Fatalf("an extension by the key: %d: %s", got, raw)
		}
		if shape := answer(t, raw, "leaseUntil"); shape != `{"id":"`+token.ID+`"}` {
			t.Errorf("an extension: %s", shape)
		}
	})
}
