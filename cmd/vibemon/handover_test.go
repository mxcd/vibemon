package main

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"
)

// A Mac's handover: a write key files the accounts, owned by its user, with their history; a read
// key is refused, and a bundle it cannot read files nothing.
func TestHandoverFilesAccountsWithTheirHistory(t *testing.T) {
	app := startTestApplication(t, "")
	bob := app.signIn(t, "bob")
	bobID := bob.me()
	at := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	bundle := map[string]any{
		"version": 1, "createdAt": at,
		"accounts": []map[string]any{{"entry": map[string]any{"uuid": "44444444-4444-4444-8444-444444444444", "email": "mac@example.com",
			"oauth": map[string]any{"accessToken": "a", "refreshToken": "r", "expiresAt": 1}, "capturedAt": at}}},
		"history":  []map[string]any{{"at": at, "account": "44444444-4444-4444-8444-444444444444", "gauges": map[string]float64{"Session": 12}}},
		"reserves": map[string]float64{},
	}
	bob.withKey("read").must(http.MethodPost, "/api/v1/handover", bundle, http.StatusForbidden, nil)
	bob.withKey("write").must(http.MethodPost, "/api/v1/handover", map[string]any{"version": 9}, http.StatusBadRequest, nil)
	var answer struct {
		Accounts []string `json:"accounts"`
		Samples  int      `json:"samples"`
	}
	bob.withKey("write").must(http.MethodPost, "/api/v1/handover", bundle, http.StatusOK, &answer)
	if !slices.Equal(answer.Accounts, []string{"44444444-4444-4444-8444-444444444444"}) || answer.Samples != 1 {
		t.Fatalf("answer: %+v", answer)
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
