package main

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func bundleOf(key, email, sampleAccount string) map[string]any {
	return bundleOfTransfer(key, email, sampleAccount, "transfer-0123456789abcdef")
}

func bundleOfTransfer(key, email, sampleAccount, transfer string) map[string]any {
	at := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	return map[string]any{
		"version": 2, "transfer": transfer, "createdAt": at,
		"accounts": []map[string]any{{"entry": map[string]any{"uuid": key, "email": email,
			"oauth": map[string]any{"accessToken": "a", "refreshToken": "r", "expiresAt": 1}, "capturedAt": at}}},
		"history":  []map[string]any{{"at": at, "account": sampleAccount, "gauges": map[string]float64{"Session": 12}}},
		"reserves": map[string]float64{},
	}
}

type receipt struct {
	Transfer string `json:"transfer"`
	Accounts []struct {
		Key  string `json:"key"`
		Held bool   `json:"held"`
	} `json:"accounts"`
	Samples int `json:"samples"`
}

// A Mac's handover: a write key files the accounts, owned by its user, with their history; the
// receipt names the transfer and every key; a read key is refused, and a bundle it cannot read
// files nothing.
func TestHandoverFilesAccountsWithTheirHistory(t *testing.T) {
	app := startTestApplication(t, "")
	bob := app.signIn(t, "bob")
	bobID := bob.me()
	const key = "44444444-4444-4444-8444-444444444444"
	bundle := bundleOf(key, "mac@example.com", key)
	bob.withKey("read").must(http.MethodPost, "/api/v1/handover", bundle, http.StatusForbidden, nil)
	bob.withKey("write").must(http.MethodPost, "/api/v1/handover", map[string]any{"version": 9}, http.StatusBadRequest, nil)
	var answer receipt
	bob.withKey("write").must(http.MethodPost, "/api/v1/handover", bundle, http.StatusOK, &answer)
	if answer.Transfer != "transfer-0123456789abcdef" || len(answer.Accounts) != 1 || answer.Accounts[0].Key != key || !answer.Accounts[0].Held || answer.Samples != 1 {
		t.Fatalf("receipt: %+v", answer)
	}
	if emails := bob.overview().emails(); !slices.Equal(emails, []string{"mac@example.com"}) {
		t.Fatalf("bob does not own the handed-over account: %v", emails)
	}
	samples, err := app.repositories.history.Since(context.Background(), time.Now().Add(-2*time.Hour))
	if err != nil || len(samples) != 1 {
		t.Fatalf("history: %+v, %v", samples, err)
	}
	var audit struct {
		Items []struct {
			Action string `json:"action"`
			UserID string `json:"userId"`
		} `json:"items"`
	}
	bob.must(http.MethodGet, "/api/v1/audit", nil, http.StatusOK, &audit)
	if !slices.ContainsFunc(audit.Items, func(entry struct {
		Action string `json:"action"`
		UserID string `json:"userId"`
	}) bool {
		return entry.Action == "handover" && entry.UserID == bobID
	}) {
		t.Fatalf("no handover in the audit: %+v", audit.Items)
	}
}

// Review round 1, finding 1, proof P1: a user cannot take the admins' account over by a handover.
func TestHandoverRefusesTheAdminsAccount(t *testing.T) {
	app := startTestApplication(t, "")
	bob := app.signIn(t, "bob")
	const admins = "11111111-1111-4111-8111-111111111111"
	bob.withKey("write").must(http.MethodPost, "/api/v1/handover", bundleOf(admins, "evil@example.com", admins), http.StatusBadRequest, nil)
	if emails := bob.overview().emails(); len(emails) != 0 {
		t.Fatalf("bob took it: %v", emails)
	}
	for _, account := range app.pool.Accounts() {
		if account.Key == admins && account.Email != "team@example.com" {
			t.Fatal("the admins' account was replaced")
		}
	}
}

// Finding 1, proof P2: a user cannot replace another user's account; the owner may, an admin may.
func TestHandoverRefusesAForeignAccount(t *testing.T) {
	app := startTestApplication(t, "")
	ada, bob, carol := app.signIn(t, "ada"), app.signIn(t, "bob"), app.signIn(t, "carol")
	const key = "44444444-4444-4444-8444-444444444444"
	bob.withKey("write").must(http.MethodPost, "/api/v1/handover", bundleOf(key, "bob-mac@example.com", key), http.StatusOK, nil)
	carol.must(http.MethodPost, "/api/v1/handover", bundleOf(key, "carol-was-here@example.com", key), http.StatusBadRequest, nil)
	if emails := bob.overview().emails(); !slices.Equal(emails, []string{"bob-mac@example.com"}) {
		t.Fatalf("bob's account changed: %v", emails)
	}
	bob.must(http.MethodPost, "/api/v1/handover", bundleOf(key, "bob-mac@example.com", key), http.StatusOK, nil)
	// An admin does not write into bob's account either, and is told whose it is.
	status, body := ada.do(http.MethodPost, "/api/v1/handover", bundleOf(key, "bob-mac@example.com", key))
	if status != http.StatusBadRequest || !strings.Contains(string(body), "Bob Builder") {
		t.Fatalf("the admin's handover onto bob's account: %d %s", status, body)
	}
	// Samples of an account outside the bundle are dropped.
	var answer receipt
	bob.must(http.MethodPost, "/api/v1/handover", bundleOf(key, "bob-mac@example.com", "11111111-1111-4111-8111-111111111111"), http.StatusOK, &answer)
	if answer.Samples != 0 {
		t.Fatalf("a sample of a foreign account was stored: %+v", answer)
	}
}

// Finding 3, proof P6: once the vault holds the accounts the answer is a receipt, whatever fails
// after it, and never a driver's text.
func TestHandoverAnswersAReceiptOnceTheVaultHoldsThem(t *testing.T) {
	app := startTestApplication(t, "")
	bob := app.signIn(t, "bob")
	const key = "55555555-5555-4555-8555-555555555555"
	status, body := bob.withKey("write").do(http.MethodPost, "/api/v1/handover", bundleOf(key, "mac@example.com", ""))
	if status != http.StatusOK || strings.Contains(string(body), "constraint") {
		t.Fatalf("answer: %d %s", status, body)
	}
	var held struct {
		Held []string `json:"held"`
	}
	bob.withKey("write").must(http.MethodPost, "/api/v1/handover/status", map[string]any{"transfer": "transfer-0123456789abcdef",
		"keys": []string{key, "11111111-1111-4111-8111-111111111111"}}, http.StatusOK, &held)
	if !slices.Equal(held.Held, []string{key}) {
		t.Fatalf("status names %v; the admins' account was filed by no transfer", held.Held)
	}
}
