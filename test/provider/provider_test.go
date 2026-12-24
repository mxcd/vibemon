package provider_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

// A request is accepted once: a second call with its id is a fault. A refused call does not count, nor
// does a request without an id.
func TestARequestSentTwiceIsAFault(t *testing.T) {
	stand := provider.New()
	server := httptest.NewServer(stand)
	defer server.Close()
	var login struct {
		OAuth struct{ AccessToken string } `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal([]byte(stand.SignIn("a")), &login); err != nil {
		t.Fatal(err)
	}
	send := func(id, bearer string, status int) {
		t.Helper()
		request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/messages", strings.NewReader("{}"))
		request.Header.Set("Authorization", "Bearer "+bearer)
		if id != "" {
			request.Header.Set("X-Test-Id", id)
		}
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		if response.StatusCode != status {
			t.Fatalf("request %q: %d, want %d", id, response.StatusCode, status)
		}
	}
	send("", login.OAuth.AccessToken, http.StatusOK)
	send("", login.OAuth.AccessToken, http.StatusOK)
	send("one", "another token", http.StatusUnauthorized)
	send("one", login.OAuth.AccessToken, http.StatusOK)
	if faults := stand.Faults(); len(faults) != 0 {
		t.Fatalf("faults before a second accepted call: %v", faults)
	}
	send("one", login.OAuth.AccessToken, http.StatusOK)
	if accepted := stand.AcceptedRequests(); accepted < 1 {
		t.Fatalf("%d requests accepted", accepted)
	}
	if faults := stand.Faults(); len(faults) != 1 || stand.AcceptedCalls("one") != 2 {
		t.Errorf("a request sent twice: %d accepted calls, faults %v", stand.AcceptedCalls("one"), faults)
	}
}

// The delay before the headers: the stand-in's own, and a request's, which wins.
func TestThinksBeforeTheHeaders(t *testing.T) {
	stand := provider.New()
	stand.Think(200 * time.Millisecond)
	server := httptest.NewServer(stand)
	defer server.Close()
	var login struct {
		OAuth struct{ AccessToken string } `json:"claudeAiOauth"`
	}
	if err := json.Unmarshal([]byte(stand.SignIn("a")), &login); err != nil {
		t.Fatal(err)
	}
	headers := func(said string) time.Duration {
		t.Helper()
		request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/messages", strings.NewReader("{}"))
		request.Header.Set("Authorization", "Bearer "+login.OAuth.AccessToken)
		if said != "" {
			request.Header.Set("X-Test-Think", said)
		}
		sent := time.Now()
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return time.Since(sent)
	}
	if took := headers(""); took < 200*time.Millisecond {
		t.Errorf("the stand-in's own delay: the headers came after %s", took)
	}
	if took := headers("0s"); took >= 200*time.Millisecond {
		t.Errorf("a request that says none: the headers came after %s", took)
	}
}
