package main

import (
	"net/http"
	"strings"
	"testing"
)

// Regression tests of review round 1: each proof of a BLOCKER or MAJOR finding, turned around.

// Finding 2, proof P3: a user cannot write a token into an account another user owns.
func TestAddAccountRefusesAForeignAccount(t *testing.T) {
	app := startTestApplication(t, "")
	bob, carol := app.signIn(t, "bob"), app.signIn(t, "carol")
	var added struct{ ID, OwnerID string }
	bob.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "sk-ant-oat01-bob",
		"email": "bob.max@example.com"}, http.StatusCreated, &added)
	carol.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "sk-ant-oat01-carol",
		"email": "bob.max@example.com"}, http.StatusForbidden, nil)
	carol.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "key", "credential": "sk-ant-api03-c",
		"name": "shared-key"}, http.StatusCreated, nil)
	bob.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "key", "credential": "sk-ant-api03-b",
		"name": "shared-key"}, http.StatusForbidden, nil)
	if emails := carol.overview().emails(); len(emails) != 1 || emails[0] != "shared-key" {
		t.Fatalf("carol sees %v", emails)
	}
}

// Finding 2, proof P3b: an email someone else claimed first never receives another user's token;
// the second writer is refused instead of filing into the squatter's account.
func TestAddAccountNeverFilesIntoASquattedAccount(t *testing.T) {
	app := startTestApplication(t, "")
	bob, carol := app.signIn(t, "bob"), app.signIn(t, "carol")
	carol.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "sk-ant-oat01-squat",
		"email": "victim@example.com"}, http.StatusCreated, nil)
	bob.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "sk-ant-oat01-real",
		"email": "victim@example.com"}, http.StatusForbidden, nil)
	for _, account := range app.pool.Accounts() {
		if account.Email == "victim@example.com" && !account.HasToken {
			t.Fatal("the squatted account changed")
		}
	}
}

// Finding 21: a refusal shows the domain's reason and never a driver's text.
func TestRefusalsShowTheReasonOnly(t *testing.T) {
	app := startTestApplication(t, "")
	bob := app.signIn(t, "bob")
	status, body := bob.do(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "bad",
		"email": "x@example.com"})
	if status != http.StatusBadRequest || !strings.Contains(string(body), "setup-token") {
		t.Fatalf("a refused token: %d %s", status, body)
	}
}

// Finding 4, proof P4: a cookie-authenticated change from another origin, or not as JSON, is refused;
// the dashboard's own origin with JSON passes, and so does an API key without an origin.
func TestSessionChangesNeedTheOwnOriginAndJSON(t *testing.T) {
	app := startTestApplication(t, "")
	ada := app.signIn(t, "ada")
	carolID := app.signIn(t, "carol").me()
	send := func(client *http.Client, origin, contentType, key string) int {
		request, _ := http.NewRequest(http.MethodPost, app.server.URL+"/api/v1/accounts/11111111-1111-4111-8111-111111111111/shares",
			strings.NewReader(`{"userId":"`+carolID+`"}`))
		request.Header.Set("Content-Type", contentType)
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		if key != "" {
			request.Header.Set("Authorization", "Bearer "+key)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response.StatusCode
	}
	if status := send(ada.client, "https://evil.mxcd.de", "text/plain", ""); status != http.StatusForbidden {
		t.Fatalf("a sibling origin: %d", status)
	}
	if status := send(ada.client, "", "application/json", ""); status != http.StatusForbidden {
		t.Fatalf("no origin: %d", status)
	}
	if status := send(ada.client, app.server.URL, "text/plain", ""); status != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain from the own origin: %d", status)
	}
	if status := send(ada.client, app.server.URL, "application/json", ""); status != http.StatusNoContent {
		t.Fatalf("the dashboard's own change: %d", status)
	}
	key := ada.withKey("write")
	if status := send(&http.Client{}, "", "application/json", key.key); status != http.StatusNoContent {
		t.Fatalf("an API key: %d", status)
	}
}

// Finding 17: the dashboard answers with its security headers.
func TestDashboardSecurityHeaders(t *testing.T) {
	app := startTestApplication(t, "")
	response, err := http.Get(app.server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	for header, want := range map[string]string{
		"Content-Security-Policy": "frame-ancestors 'none'", "X-Content-Type-Options": "nosniff", "Referrer-Policy": "same-origin",
	} {
		if !strings.Contains(response.Header.Get(header), want) {
			t.Errorf("%s: %q", header, response.Header.Get(header))
		}
	}
}
