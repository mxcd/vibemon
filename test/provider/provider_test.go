package provider_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mxcd/vibemon/test/provider"
)

// The routes a test in another process uses: sign an account in, use its login, read the report.
func TestOverItsRoutes(t *testing.T) {
	server := httptest.NewServer(provider.New())
	defer server.Close()
	call := func(method, path, bearer, body string, into any) int {
		t.Helper()
		request, err := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+bearer)
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		if into != nil {
			if err := json.NewDecoder(response.Body).Decode(into); err != nil {
				t.Fatal(err)
			}
		}
		return response.StatusCode
	}
	var login struct {
		OAuth struct{ AccessToken, RefreshToken string } `json:"claudeAiOauth"`
	}
	call(http.MethodPost, "/test/signin?name=a", "", "", &login)
	if status := call(http.MethodPost, "/v1/messages", login.OAuth.AccessToken, "{}", nil); status != http.StatusOK {
		t.Fatalf("a request with the access token: %d", status)
	}
	grant := `{"refresh_token":"` + login.OAuth.RefreshToken + `"}`
	call(http.MethodPost, "/claude/token", "", grant, nil)
	call(http.MethodPost, "/claude/token", "", grant, nil)
	var report struct {
		Faults []string
		Calls  []provider.Call
	}
	call(http.MethodGet, "/test/report", "", "", &report)
	if len(report.Faults) != 1 {
		t.Errorf("a login used twice: faults %v", report.Faults)
	}
	if len(report.Calls) != 3 || report.Calls[1].Digest != report.Calls[2].Digest || report.Calls[2].End.IsZero() {
		t.Errorf("calls: %+v", report.Calls)
	}
}
