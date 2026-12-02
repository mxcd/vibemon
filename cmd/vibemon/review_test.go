package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/actor"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/testdatabase"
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
		"email": "bob.max@example.com"}, http.StatusBadRequest, nil)
	carol.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "key", "credential": "sk-ant-api03-c",
		"name": "shared-key"}, http.StatusCreated, nil)
	bob.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "key", "credential": "sk-ant-api03-b",
		"name": "shared-key"}, http.StatusBadRequest, nil)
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
	// bob is told why, without learning whose it is (review round 3, finding 5)
	status, body := bob.do(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "sk-ant-oat01-real",
		"email": "victim@example.com"})
	if status != http.StatusBadRequest || !strings.Contains(string(body), "is not yours: ask an admin") || strings.Contains(string(body), "Carol") {
		t.Fatalf("bob's token for the squatted email: %d %s", status, body)
	}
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
		_ = response.Body.Close()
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
	_ = response.Body.Close()
	for header, want := range map[string]string{
		"Content-Security-Policy": "frame-ancestors 'none'", "X-Content-Type-Options": "nosniff", "Referrer-Policy": "same-origin",
	} {
		if !strings.Contains(response.Header.Get(header), want) {
			t.Errorf("%s: %q", header, response.Header.Get(header))
		}
	}
}

// Finding 18: a user who is no admin gets the active users' ids and names, nothing more.
func TestUsersListShowsNonAdminsNamesOnly(t *testing.T) {
	app := startTestApplication(t, "")
	ada, bob := app.signIn(t, "ada"), app.signIn(t, "bob")
	var list struct {
		Items []struct {
			Email string `json:"email"`
			Name  string `json:"name"`
			Role  string `json:"role"`
		} `json:"items"`
	}
	bob.must(http.MethodGet, "/api/v1/users", nil, http.StatusOK, &list)
	for _, user := range list.Items {
		if user.Email != "" || user.Role != "" || user.Name == "" {
			t.Fatalf("bob sees %+v", user)
		}
	}
	ada.must(http.MethodGet, "/api/v1/users", nil, http.StatusOK, &list)
	if list.Items[0].Email == "" {
		t.Fatal("the admin lost the emails")
	}
}

// Finding 20: a committed change of a share tells the proxy to ask again.
func TestAccessChangesReachTheProxyAtOnce(t *testing.T) {
	app := startTestApplication(t, "")
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var forgot atomic.Int32
	followAccessChanges(ctx, app.application, func() { forgot.Add(1) })
	time.Sleep(50 * time.Millisecond) // the feed's subscription is in place
	ada := app.signIn(t, "ada")
	carolID := app.signIn(t, "carol").me()
	before := forgot.Load()
	ada.must(http.MethodPost, "/api/v1/accounts/11111111-1111-4111-8111-111111111111/shares", map[string]any{"userId": carolID}, http.StatusNoContent, nil)
	ada.must(http.MethodDelete, "/api/v1/accounts/11111111-1111-4111-8111-111111111111/shares/"+carolID, nil, http.StatusNoContent, nil)
	deadline := time.Now().Add(5 * time.Second)
	for forgot.Load() < before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if forgot.Load() < before+2 {
		t.Fatalf("the proxy was told %d times", forgot.Load()-before)
	}
}

// Finding 26: an account removed inside a transaction that rolls back stays in the vault.
func TestRemovedAccountStaysWhenTheTransactionRollsBack(t *testing.T) {
	app := startTestApplication(t, "")
	ada := app.signIn(t, "ada")
	adaID := ada.me()
	failed := errors.New("a later call of the batch failed")
	err := app.database.InTransaction(actor.WithUser(context.Background(), adaID, true), func(ctx context.Context) error {
		if err := app.services.pool.RemoveAccount(ctx, "11111111-1111-4111-8111-111111111111"); err != nil {
			return err
		}
		return failed
	})
	if !errors.Is(err, failed) {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(app.pool.Accounts(), func(a model.PoolAccount) bool { return a.Key == "11111111-1111-4111-8111-111111111111" }) {
		t.Fatal("the vault forgot an account whose removal rolled back")
	}
}

// Findings 15 and 16: an audit entry says what happened in a sentence with names, and who acted by
// name; no credential in it.
func TestAuditSaysWhatHappenedWithNames(t *testing.T) {
	app := startTestApplication(t, "")
	ada := app.signIn(t, "ada")
	carolID := app.signIn(t, "carol").me()
	ada.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "sk-ant-oat01-secret",
		"email": "max@example.com"}, http.StatusCreated, nil)
	ada.must(http.MethodPost, "/api/v1/accounts/11111111-1111-4111-8111-111111111111/shares", map[string]any{"userId": carolID}, http.StatusNoContent, nil)
	ada.must(http.MethodPut, "/api/v1/users/"+carolID+"/role", map[string]any{"role": "admin"}, http.StatusOK, nil)
	ada.withKey("read", "inference")
	var audit struct {
		Items []struct {
			ActorName string `json:"actorName"`
			Action    string `json:"action"`
			Summary   string `json:"summary"`
		} `json:"items"`
	}
	ada.must(http.MethodGet, "/api/v1/audit", nil, http.StatusOK, &audit)
	said := map[string]string{}
	for _, entry := range audit.Items {
		if entry.ActorName == "" || strings.Contains(entry.Summary, "sk-ant") {
			t.Fatalf("entry %+v", entry)
		}
		said[entry.Action] = entry.ActorName + ": " + entry.Summary
	}
	for action, want := range map[string]string{
		"addAccount":   "Ada Lovelace: added the Claude account max@example.com (setup-token)",
		"shareAccount": "Ada Lovelace: shared team@example.com with Carol Shaw",
		"setUserRole":  "Ada Lovelace: made Carol Shaw an admin",
		"createApiKey": "Ada Lovelace: issued the API key test read+inference (read, inference)",
		"createUser":   "Ada Lovelace: signed in for the first time",
	} {
		if said[action] != want {
			t.Errorf("%s: %q, want %q", action, said[action], want)
		}
	}
}

// Finding 27: on PostgreSQL a session outlives the process: a second application on the same
// database knows the cookie the first one issued.
func TestSessionsOutliveARestartOnPostgres(t *testing.T) {
	databaseURL := testdatabase.PostgresURL(t)
	first := startTestApplication(t, databaseURL)
	ada := first.signIn(t, "ada")
	second := startTestApplication(t, databaseURL)
	request, _ := http.NewRequest(http.MethodGet, second.server.URL+"/api/v1/me", nil)
	for _, cookie := range ada.client.Jar.Cookies(mustURL(t, first.server.URL)) {
		request.AddCookie(cookie)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("the session after a restart: %d", response.StatusCode)
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// Review round 2, B (proof N1a): an admin's credential never lands in an account another user owns;
// the refusal names the owner.
func TestAdminNeverWritesIntoAnotherUsersAccount(t *testing.T) {
	app := startTestApplication(t, "")
	ada, carol := app.signIn(t, "ada"), app.signIn(t, "carol")
	carol.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "sk-ant-oat01-squat",
		"email": "boss@example.com"}, http.StatusCreated, nil)
	status, body := ada.do(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token",
		"credential": "sk-ant-oat01-the-admins-real-token", "email": "boss@example.com"})
	if status != http.StatusBadRequest || !strings.Contains(string(body), "Carol Shaw") {
		t.Fatalf("the admin's token for carol's account: %d %s", status, body)
	}
	// the admins' own accounts stay writable by an admin
	ada.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "key", "credential": "sk-ant-api03-a",
		"name": "admins-key"}, http.StatusCreated, nil)
	ada.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "key", "credential": "sk-ant-api03-b",
		"name": "admins-key"}, http.StatusCreated, nil)
}

// Review round 2, B (proof N1b): an admin's handover onto a key another user filed is refused.
func TestAdminsHandoverNeverLandsInASquattedKey(t *testing.T) {
	app := startTestApplication(t, "")
	ada, carol := app.signIn(t, "ada"), app.signIn(t, "carol")
	const squatted = "66666666-6666-4666-8666-666666666666"
	carol.withKey("write").must(http.MethodPost, "/api/v1/handover", bundleOf(squatted, "junk@example.com", squatted), http.StatusOK, nil)
	status, body := ada.withKey("write").do(http.MethodPost, "/api/v1/handover", bundleOf(squatted, "admins-real-login@example.com", squatted))
	if status != http.StatusBadRequest || !strings.Contains(string(body), "Carol Shaw") {
		t.Fatalf("the admin's handover onto carol's key: %d %s", status, body)
	}
	if emails := carol.overview().emails(); !slices.Equal(emails, []string{"junk@example.com"}) {
		t.Fatalf("carol's account changed: %v", emails)
	}
}

// Review round 2, C (proof N2): the status answers by transfer, so a key an earlier handover filed is
// not held for a transfer the server never received.
func TestHandoverStatusAnswersByTransfer(t *testing.T) {
	app := startTestApplication(t, "")
	bob := app.signIn(t, "bob").withKey("write")
	const key = "77777777-7777-4777-8777-777777777777"
	bob.must(http.MethodPost, "/api/v1/handover", bundleOfTransfer(key, "first-login@example.com", key, "first-transfer-0123456789"), http.StatusOK, nil)
	var held struct{ Held []string }
	bob.must(http.MethodPost, "/api/v1/handover/status", map[string]any{"transfer": "lost-transfer-0123456789", "keys": []string{key}},
		http.StatusOK, &held)
	if len(held.Held) != 0 {
		t.Fatalf("a transfer never received reads as held: %v", held.Held)
	}
	bob.must(http.MethodPost, "/api/v1/handover/status", map[string]any{"transfer": "first-transfer-0123456789", "keys": []string{key}},
		http.StatusOK, &held)
	if !slices.Equal(held.Held, []string{key}) {
		t.Fatalf("the transfer that filed it: %v", held.Held)
	}
}

// Review round 2, D (proof N4): an owner row that outlived its account never decides who owns the
// next account under that key.
func TestAStaleOwnerRowNeverTakesTheNextAccount(t *testing.T) {
	app := startTestApplication(t, "")
	bob, carol := app.signIn(t, "bob"), app.signIn(t, "carol")
	var added struct{ ID, OwnerID string }
	carol.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "sk-ant-oat01-carols",
		"email": "shared-box@example.com"}, http.StatusCreated, &added)
	if err := app.pool.Remove(added.ID); err != nil { // the CLI on the server: the vault forgets, the row stays
		t.Fatal(err)
	}
	var later struct{ ID, OwnerID string }
	bob.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "sk-ant-oat01-bobs",
		"email": "shared-box@example.com"}, http.StatusCreated, &later)
	if later.OwnerID != bob.me() {
		t.Fatalf("the account went to %s, bob is %s", later.OwnerID, bob.me())
	}
	if emails := carol.overview().emails(); len(emails) != 0 {
		t.Fatalf("carol sees %v", emails)
	}
}

// Review round 2, M: a refused change has a sentence too.
func TestARefusedChangeHasASentence(t *testing.T) {
	app := startTestApplication(t, "")
	ada := app.signIn(t, "ada")
	ada.must(http.MethodPut, "/api/v1/order/codex", map[string]any{"keys": []string{"auto"}}, http.StatusBadRequest, nil)
	var audit struct {
		Items []struct {
			Action  string `json:"action"`
			Summary string `json:"summary"`
			Status  int    `json:"status"`
		} `json:"items"`
	}
	ada.must(http.MethodGet, "/api/v1/audit", nil, http.StatusOK, &audit)
	for _, entry := range audit.Items {
		if entry.Action == "setOrder" && entry.Status == http.StatusBadRequest && entry.Summary == "tried to set an order" {
			return
		}
	}
	t.Fatalf("no sentence for the refused order: %+v", audit.Items)
}

// Review round 3, finding 1 (proof R1): a handover claims its new keys before the vault holds them,
// so an admin's write that lands right after the vault write finds the key the sender's and is
// refused instead of being claimed by the sender.
func TestHandoverClaimsBeforeTheVaultWrite(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { handoverClaimsBeforeTheVaultWrite(t, "") })
	t.Run("postgres", func(t *testing.T) { handoverClaimsBeforeTheVaultWrite(t, testdatabase.PostgresURL(t)) })
}

func handoverClaimsBeforeTheVaultWrite(t *testing.T, databaseURL string) {
	app := startTestApplication(t, databaseURL)
	ada, carol := app.signIn(t, "ada"), app.signIn(t, "carol")
	carolKey := carol.withKey("write")
	const key = "88888888-8888-4888-8888-888888888888"
	publish := app.pool.onChange
	var fired atomic.Bool
	var adminStatus int
	var adminBody []byte
	admin := make(chan struct{})
	app.pool.onChange = func() {
		publish()
		if fired.CompareAndSwap(false, true) { // the pool holds carol's entry: the admin writes now, beside her request
			go func() {
				defer close(admin)
				adminStatus, adminBody = ada.do(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token",
					"credential": "sk-ant-oat01-the-admins-real-token", "email": "boss@example.com"})
			}()
		}
	}
	carolKey.must(http.MethodPost, "/api/v1/handover", bundleOf(key, "boss@example.com", key), http.StatusOK, nil)
	<-admin
	if adminStatus != http.StatusBadRequest || !strings.Contains(string(adminBody), "belongs to Carol Shaw") {
		t.Fatalf("the admin's write right after the vault write: %d %s", adminStatus, adminBody)
	}
}

// Review round 3, finding 2 (proof R1b): a share row that outlived its account never reaches the
// next account under that key.
func TestAnOrphanShareNeverReachesTheNextAccount(t *testing.T) {
	app := startTestApplication(t, "")
	ada, bob, carol := app.signIn(t, "ada"), app.signIn(t, "bob"), app.signIn(t, "carol")
	const admins = "11111111-1111-4111-8111-111111111111"
	ada.must(http.MethodPost, "/api/v1/accounts/"+admins+"/shares", map[string]any{"userId": carol.me()}, http.StatusNoContent, nil)
	if err := app.pool.Remove(admins); err != nil { // the CLI on the server: the vault forgets, the share row stays
		t.Fatal(err)
	}
	bob.withKey("write").must(http.MethodPost, "/api/v1/handover", bundleOf(admins, "bobs-own-login@example.com", admins), http.StatusOK, nil)
	if emails := carol.overview().emails(); len(emails) != 0 {
		t.Fatalf("carol reaches bob's account through an old share: %v", emails)
	}
}

// The window left after review round 3, on PostgreSQL: a user's addAccount claims a new key; an
// admin's write of that account placed after the user's vault write and before the user's mutation
// commits finds the key the user's, because the claim committed before vault.lock was released.
func TestAddAccountClaimIsVisibleBeforeTheMutationCommits(t *testing.T) {
	app := startTestApplication(t, testdatabase.PostgresURL(t))
	ada, carol := app.signIn(t, "ada"), app.signIn(t, "carol")
	publish := app.pool.onChange
	var fired atomic.Bool
	var adminStatus int
	var adminBody []byte
	app.pool.onChange = func() {
		publish()
		if fired.CompareAndSwap(false, true) {
			// carol's vault write is done, her mutation has not committed: the admin writes now and
			// waits for the answer, which on PostgreSQL nothing of carol's holds up
			adminStatus, adminBody = ada.do(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token",
				"credential": "sk-ant-oat01-the-admins-real-token", "email": "boss@example.com"})
		}
	}
	carol.must(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token", "credential": "sk-ant-oat01-carols",
		"email": "boss@example.com"}, http.StatusCreated, nil)
	if adminStatus != http.StatusBadRequest || !strings.Contains(string(adminBody), "belongs to Carol Shaw") {
		t.Fatalf("the admin's write in the gap: %d %s", adminStatus, adminBody)
	}
}
