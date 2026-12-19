package authentication

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"testing"

	"github.com/govengers/auth"

	"github.com/mxcd/vibemon/internal/service"
)

// A local user signs in with the user name in any case and the generated password, and reaches the API
// with that session; a wrong password, the email and a deactivated user are refused.
func TestLocalUserSignsInWithAPassword(t *testing.T) {
	h := newHarness(t)
	h.mux.Handle("GET /api/me", h.authentication.Middleware(auth.IdentityHandler()))
	admin, err := h.users.Login(context.Background(), &auth.Identity{Provider: ProviderName, Subject: "ada", Email: "ada@example.com",
		Active: true, Claims: map[string]any{"iss": h.issuer.URL(), "email_verified": true}})
	if err != nil {
		t.Fatal(err)
	}
	adminContext := auth.WithIdentity(context.Background(), admin)
	user, secret, err := h.users.CreateLocal(adminContext, service.NewLocalUser{Username: "carol", Email: "carol@example.com"})
	if err != nil {
		t.Fatal(err)
	}

	login := func(client *http.Client, identifier, password string) int {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"identifier": identifier, "password": password})
		response, err := client.Post(h.server.URL+PasswordPrefix+"/login", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		return response.StatusCode
	}
	for name, credentials := range map[string][2]string{
		"wrong password": {"carol", secret + "x"}, "email": {"carol@example.com", secret}, "unknown": {"dave", secret},
	} {
		if status := login(http.DefaultClient, credentials[0], credentials[1]); status != http.StatusUnauthorized {
			t.Errorf("%s: %d", name, status)
		}
	}

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	if status := login(browser, "Carol", secret); status != http.StatusOK {
		t.Fatalf("login: %d", status)
	}
	response, err := browser.Get(h.server.URL + "/api/me")
	if err != nil {
		t.Fatal(err)
	}
	var me struct {
		Provider string `json:"provider"`
		UserID   string `json:"userId"`
	}
	if err := json.NewDecoder(response.Body).Decode(&me); err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("after the login: %d, %v", response.StatusCode, err)
	}
	if me.Provider != auth.ProviderPassword || me.UserID != user.ID {
		t.Fatalf("me: %+v", me)
	}

	if _, err := h.users.SetActive(adminContext, user.ID, false); err != nil {
		t.Fatal(err)
	}
	if response, _ := browser.Get(h.server.URL + "/api/me"); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a deactivated local user's session: %d", response.StatusCode)
	}
	if status := login(http.DefaultClient, "carol", secret); status != http.StatusForbidden {
		t.Fatalf("a deactivated local user's login: %d", status)
	}
}

// With every hashing slot taken a login is answered 503 at once instead of queuing another Argon2id
// hash behind them.
func TestPasswordLoginsBeyondTheSlotsAreTurnedAway(t *testing.T) {
	for range cap(hashSlots) {
		hashSlots <- struct{}{}
	}
	defer func() {
		for range cap(hashSlots) {
			<-hashSlots
		}
	}()
	reached := false
	recorder := httptest.NewRecorder()
	hashing(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })).ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/", nil))
	if reached || recorder.Code != http.StatusServiceUnavailable || recorder.Header().Get("Retry-After") == "" {
		t.Fatalf("a login past the slots: reached %v, %d", reached, recorder.Code)
	}
}
