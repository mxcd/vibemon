package main

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
)

type overviewBody struct {
	Accounts []struct {
		ID         string   `json:"id"`
		Email      string   `json:"email"`
		OwnerID    string   `json:"ownerId"`
		SharedWith []string `json:"sharedWith"`
		Reserve    float64  `json:"reserve"`
	} `json:"accounts"`
	Runs  []struct{ ID string } `json:"runs"`
	Order []string              `json:"order"`
}

func (c *caller) overview() overviewBody {
	c.t.Helper()
	var body overviewBody
	c.must(http.MethodGet, "/api/v1/overview", nil, http.StatusOK, &body)
	return body
}

func (b overviewBody) emails() []string {
	var emails []string
	for _, account := range b.Accounts {
		emails = append(emails, account.Email)
	}
	return emails
}

// An account belongs to who added it; its owner shares it, the user it is shared with sees it and
// may send with it but not change it; the admins see and manage every account.
func TestOwnersShareAccounts(t *testing.T) {
	app := startTestApplication(t, "")
	ada, bob, carol := app.signIn(t, "ada"), app.signIn(t, "bob"), app.signIn(t, "carol")
	bobID, carolID := bob.me(), carol.me()

	if emails := bob.overview().emails(); len(emails) != 0 {
		t.Fatalf("a new user sees accounts: %v", emails)
	}
	if emails := ada.overview().emails(); len(emails) != 2 {
		t.Fatalf("the admin sees the admins' accounts: %v", emails)
	}
	var added struct {
		ID      string `json:"id"`
		OwnerID string `json:"ownerId"`
	}
	bob.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "sk-ant-oat01-secret",
		"email": "bob.max@example.com"}, http.StatusCreated, &added)
	if added.OwnerID != bobID {
		t.Fatalf("the new account's owner is %q, not bob", added.OwnerID)
	}
	bob.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "bad",
		"email": "broken@example.com"}, http.StatusBadRequest, nil)

	if emails := bob.overview().emails(); !slices.Equal(emails, []string{"bob.max@example.com"}) {
		t.Fatalf("bob sees %v", emails)
	}
	if emails := carol.overview().emails(); len(emails) != 0 {
		t.Fatalf("carol sees bob's account before it is shared: %v", emails)
	}
	carol.must(http.MethodPost, "/api/v1/accounts/"+added.ID+"/shares", map[string]any{"userId": carolID}, http.StatusNotFound, nil)
	bob.must(http.MethodPost, "/api/v1/accounts/"+added.ID+"/shares", map[string]any{"userId": bobID}, http.StatusBadRequest, nil)
	bob.must(http.MethodPost, "/api/v1/accounts/"+added.ID+"/shares", map[string]any{"userId": carolID}, http.StatusNoContent, nil)

	shared := carol.overview()
	if emails := shared.emails(); !slices.Equal(emails, []string{"bob.max@example.com"}) {
		t.Fatalf("carol sees %v after the share", emails)
	}
	if shared.Accounts[0].SharedWith == nil || len(shared.Accounts[0].SharedWith) != 0 {
		t.Fatalf("carol learns who else it is shared with: %v", shared.Accounts[0].SharedWith)
	}
	if owned := bob.overview(); !slices.Equal(owned.Accounts[0].SharedWith, []string{carolID}) {
		t.Fatalf("bob's view of the shares: %v", owned.Accounts[0].SharedWith)
	}
	usable, err := app.services.pool.UsableAccounts(context.Background(), carolID)
	if err != nil || !usable[added.ID] || len(usable) != 1 {
		t.Fatalf("carol may send with %v, %v", usable, err)
	}
	carol.must(http.MethodDelete, "/api/v1/accounts/"+added.ID, nil, http.StatusForbidden, nil)
	// Reserves rank every user's runs: an admin's to set, not the owner's (plan D8).
	bob.must(http.MethodPut, "/api/v1/accounts/"+added.ID+"/reserve", map[string]any{"percent": 25}, http.StatusForbidden, nil)
	ada.must(http.MethodPut, "/api/v1/accounts/"+added.ID+"/reserve", map[string]any{"percent": 25}, http.StatusNoContent, nil)
	ada.must(http.MethodPut, "/api/v1/accounts/"+added.ID+"/reserve", map[string]any{"percent": 101}, http.StatusBadRequest, nil)

	if emails := ada.overview().emails(); len(emails) != 3 {
		t.Fatalf("the admin sees every account: %v", emails)
	}
	bob.must(http.MethodDelete, "/api/v1/accounts/"+added.ID+"/shares/"+carolID, nil, http.StatusNoContent, nil)
	if emails := carol.overview().emails(); len(emails) != 0 {
		t.Fatalf("carol still sees %v after the unshare", emails)
	}
	bob.must(http.MethodDelete, "/api/v1/accounts/"+added.ID, nil, http.StatusNoContent, nil)
	if emails := ada.overview().emails(); len(emails) != 2 {
		t.Fatalf("after the removal the admin sees %v", emails)
	}

	// Every mutation is in the audit log, by user; the credential never is.
	var audit struct {
		Items []struct {
			Action     string `json:"action"`
			UserID     string `json:"userId"`
			Parameters string `json:"parameters"`
			Status     int    `json:"status"`
		} `json:"items"`
	}
	bob.must(http.MethodGet, "/api/v1/audit", nil, http.StatusOK, &audit)
	var actions []string
	for _, entry := range audit.Items {
		if entry.UserID != bobID {
			t.Fatalf("bob's audit holds another user's entry: %+v", entry)
		}
		if strings.Contains(entry.Parameters, "sk-ant-oat01-secret") {
			t.Fatal("a credential reached the audit log")
		}
		actions = append(actions, entry.Action)
	}
	for _, want := range []string{"createUser", "addAccount", "shareAccount", "unshareAccount", "removeAccount"} {
		if !slices.Contains(actions, want) {
			t.Errorf("no %s in bob's audit: %v", want, actions)
		}
	}
	var everyone struct {
		Items []struct{ UserID string } `json:"items"`
	}
	ada.must(http.MethodGet, "/api/v1/audit", nil, http.StatusOK, &everyone)
	users := map[string]bool{}
	for _, entry := range everyone.Items {
		users[entry.UserID] = true
	}
	if !users[bobID] || !users[carolID] {
		t.Fatalf("the admin's audit lacks users: %v", users)
	}
}

// Only an admin sets the order, and the order is checked by the engine.
func TestAdminSetsTheOrder(t *testing.T) {
	app := startTestApplication(t, "")
	ada := app.signIn(t, "ada")
	ada.must(http.MethodPut, "/api/v1/order/claude", map[string]any{"keys": []string{"11111111-1111-4111-8111-111111111111", "auto"}},
		http.StatusNoContent, nil)
	if order := ada.overview().Order; !slices.Equal(order, []string{"11111111-1111-4111-8111-111111111111", "auto"}) {
		t.Fatalf("order: %v", order)
	}
	ada.must(http.MethodPut, "/api/v1/order/codex", map[string]any{"keys": []string{"auto"}}, http.StatusBadRequest, nil)
}

// A deactivated user's session and keys stop at once; the last admin cannot be demoted.
func TestDeactivationActsAtOnce(t *testing.T) {
	app := startTestApplication(t, "")
	ada, bob := app.signIn(t, "ada"), app.signIn(t, "bob")
	key := bob.withKey("read")
	bobID, adaID := bob.me(), ada.me()
	ada.must(http.MethodPut, "/api/v1/users/"+adaID+"/role", map[string]any{"role": "user"}, http.StatusConflict, nil)
	ada.must(http.MethodPut, "/api/v1/users/"+bobID+"/active", map[string]any{"active": false}, http.StatusOK, nil)
	bob.must(http.MethodGet, "/api/v1/me", nil, http.StatusUnauthorized, nil)
	key.must(http.MethodGet, "/api/v1/me", nil, http.StatusUnauthorized, nil)
	ada.must(http.MethodPut, "/api/v1/users/"+bobID+"/active", map[string]any{"active": true}, http.StatusOK, nil)
	key.must(http.MethodGet, "/api/v1/me", nil, http.StatusOK, nil)
}
