package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/testdatabase"
)

// The calls the README's "Moving accounts to a server" makes, as curl sends them: an admin's write
// key in X-API-Key, a JSON body, no Origin, no Idempotency-Key. A login's credential is a JSON
// string holding the file's content, which reaches the Pool as it was sent.
func TestMovingAnAccountThroughTheAPI(t *testing.T) {
	app := startTestApplication(t, "")
	key := app.signIn(t, "ada").withKey("write").key
	send := func(method, path string, body any, want int) []byte {
		t.Helper()
		raw, _ := json.Marshal(body)
		request, _ := http.NewRequest(method, app.server.URL+path, bytes.NewReader(raw))
		request.Header.Set("X-API-Key", key)
		request.Header.Set("Content-Type", "application/json")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		answer, _ := io.ReadAll(response.Body)
		if response.StatusCode != want {
			t.Fatalf("%s %s: %d %s", method, path, response.StatusCode, answer)
		}
		return answer
	}
	claude := `{"claudeAiOauth":{"accessToken":"sk-ant-oat01-A","refreshToken":"sk-ant-ort01-R","expiresAt":1796220000000,"scopes":["user:inference","user:profile"],"subscriptionType":"max","rateLimitTier":"default_claude_max_20x"}}`
	codex := `{"OPENAI_API_KEY":null,"tokens":{"id_token":"id","access_token":"at","refresh_token":"rt","account_id":"acct"},"last_refresh":"2026-12-02T10:00:00Z"}`
	var added struct{ ID string }
	_ = json.Unmarshal(send(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "login", "credential": claude},
		http.StatusCreated), &added)
	send(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "codex", "method": "login", "credential": codex,
		"email": "moved@example.com"}, http.StatusCreated)
	if logins := app.pool.filedLogins(); !slices.Equal(logins, []string{claude, codex}) {
		t.Fatalf("the Pool received %q", logins)
	}
	send(http.MethodPut, "/api/v1/accounts/codex:moved@example.com/reserve", map[string]any{"percent": 20}, http.StatusNoContent)
	send(http.MethodPut, "/api/v1/accounts/"+added.ID+"/reserve", map[string]any{"percent": 10}, http.StatusNoContent)
	send(http.MethodPut, "/api/v1/order/claude", map[string]any{"keys": []string{added.ID, "auto"}}, http.StatusNoContent)
	var overview overviewBody
	_ = json.Unmarshal(send(http.MethodGet, "/api/v1/overview", nil, http.StatusOK), &overview)
	reserves, owners := map[string]float64{}, map[string]string{}
	for _, account := range overview.Accounts {
		reserves[account.ID], owners[account.ID] = account.Reserve, account.OwnerID
	}
	if reserves["codex:moved@example.com"] != 20 || reserves[added.ID] != 10 || !slices.Equal(overview.Order, []string{added.ID, "auto"}) {
		t.Fatalf("overview: %+v", overview)
	}
	// How the README tells that the server holds an account whatever the call answered: listed with
	// the key's user as its owner.
	var me struct{ ID string }
	_ = json.Unmarshal(send(http.MethodGet, "/api/v1/me", nil, http.StatusOK), &me)
	if me.ID == "" || owners[added.ID] != me.ID || owners["codex:moved@example.com"] != me.ID {
		t.Fatalf("owners %v, the key's user %q", owners, me.ID)
	}
}

// Review round 4, finding 1: on PostgreSQL a burst of adds three times the pool's size never leaves
// the pool wedged. Every add holds its mutation's connection while its claim takes one of
// Exclusive's own; every request answers, and afterwards the API and the readiness ping do too.
func TestABurstOfAddsLeavesThePoolUsable(t *testing.T) {
	url := testdatabase.PostgresURL(t)
	separator := "?"
	if strings.Contains(url, "?") {
		separator = "&"
	}
	app := startTestApplication(t, url+separator+"pool_max_conns=4")
	bob := app.signIn(t, "bob").withKey("read", "write")
	client := &http.Client{Timeout: 30 * time.Second}
	send := func(method, path string, body any) (int, string) {
		var reader io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			reader = bytes.NewReader(raw)
		}
		request, _ := http.NewRequest(method, app.server.URL+path, reader)
		request.Header.Set("X-API-Key", bob.key)
		request.Header.Set("Content-Type", "application/json")
		response, err := client.Do(request)
		if err != nil {
			return 0, err.Error()
		}
		defer func() { _ = response.Body.Close() }()
		answer, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(answer)
	}
	var wait sync.WaitGroup
	answers := make(chan string, 12)
	for i := range 12 {
		wait.Go(func() {
			status, body := send(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "claude", "method": "token",
				"credential": "sk-ant-oat01-x", "email": fmt.Sprintf("burst%d@example.com", i)})
			if status != http.StatusCreated && !(status == http.StatusBadRequest && strings.Contains(body, "busy")) {
				answers <- fmt.Sprintf("%d %s", status, body)
			}
		})
	}
	wait.Wait()
	close(answers)
	for answer := range answers {
		t.Errorf("an add of the burst: %s", answer)
	}
	if status, body := send(http.MethodGet, "/api/v1/me", nil); status != http.StatusOK {
		t.Fatalf("GET /api/v1/me after the burst: %d %s", status, body)
	}
	if err := app.database.Ping(context.Background()); err != nil {
		t.Fatalf("the readiness ping after the burst: %v", err)
	}
}
