package core

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A login without a refresh token is used until it has run out, then a person has to sign in: nothing
// is sent to a token endpoint.
func TestLoginWithoutARefreshToken(t *testing.T) {
	sandbox(t)
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	old := tokenURL
	tokenURL = server.URL
	defer func() { tokenURL = old }()
	park := func(expires time.Time) (Vault, *Account) {
		t.Helper()
		a := &Account{UUID: "u-1", Email: "one@example.com", OAuth: OAuth{AccessToken: "access", ExpiresAt: expires.UnixMilli()}}
		v := Vault{a.UUID: a}
		if err := saveVault(v); err != nil {
			t.Fatal(err)
		}
		return v, a
	}
	v, a := park(time.Now().Add(time.Minute))
	if err := refreshParked(v, a); err != nil || a.NeedsReauth {
		t.Fatalf("before it ran out: %v, %v", err, a.NeedsReauth)
	}
	v, a = park(time.Now().Add(-time.Minute))
	if err := refreshParked(v, a); !errors.Is(err, errNeedsReauth) || !a.NeedsReauth {
		t.Fatalf("after it ran out: %v, %v", err, a.NeedsReauth)
	}
	if calls != 0 {
		t.Fatalf("%d calls of the token endpoint", calls)
	}

	now := time.Now()
	token := func(expires time.Time) string {
		claims := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, expires.Unix())))
		return "header." + claims + ".signature"
	}
	var auth codexAuth
	auth.Tokens.AccessToken = token(now.Add(time.Minute))
	if auth.due(now) {
		t.Fatal("a ChatGPT login without a refresh token is due before it ran out")
	}
	if auth.Tokens.RefreshToken = "refresh"; !auth.due(now) {
		t.Fatal("one with a refresh token is due shortly before")
	}
	auth.Tokens.RefreshToken, auth.Tokens.AccessToken = "", token(now.Add(-time.Second))
	if !auth.due(now) {
		t.Fatal("not due after it ran out")
	}
}
