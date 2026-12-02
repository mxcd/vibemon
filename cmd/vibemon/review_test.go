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
