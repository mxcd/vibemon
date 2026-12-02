package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"testing"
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
	reserves := map[string]float64{}
	for _, account := range overview.Accounts {
		reserves[account.ID] = account.Reserve
	}
	if reserves["codex:moved@example.com"] != 20 || reserves[added.ID] != 10 || !slices.Equal(overview.Order, []string{added.ID, "auto"}) {
		t.Fatalf("overview: %+v", overview)
	}
}
