package authentication

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/govengers/auth"

	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/oidctest"
	"github.com/mxcd/vibemon/internal/repository"
	"github.com/mxcd/vibemon/internal/service"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

func TestMain(m *testing.M) { os.Exit(testdatabase.Main(m).Run()) }

// A browser signs in through the IdP and reaches the API with its session; an API key reaches it
// without one; nothing else does.
func TestLoginSessionAndKeys(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	issuer, server, mux, authentication, keyService := h.issuer, h.server, h.mux, h.authentication, h.keys
	var issued string
	mux.Handle("GET /api/me", authentication.Middleware(auth.IdentityHandler()))
	mux.Handle("POST /api/keys", authentication.Middleware(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		created, err := keyService.Create(request.Context(), service.CreateAPIKeyInput{Name: "cli", Scopes: []model.Scope{model.ScopeRead}})
		if err != nil {
			http.Error(writer, err.Error(), http.StatusForbidden)
			return
		}
		issued = created.Text
	})))

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	if response, _ := browser.Get(server.URL + "/api/me"); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("before the login: %d", response.StatusCode)
	}
	issuer.SignInNext("ada")
	response, err := browser.Get(authentication.LoginURL() + "?return_to=/api/me")
	if err != nil {
		t.Fatal(err)
	}
	var me struct {
		Provider string   `json:"provider"`
		UserID   string   `json:"userId"`
		Roles    []string `json:"roles"`
	}
	if err := json.NewDecoder(response.Body).Decode(&me); err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("after the login: %d, %v", response.StatusCode, err)
	}
	if me.Provider != ProviderName || len(me.Roles) != 1 || me.Roles[0] != auth.RoleAdmin {
		t.Fatalf("me: %+v", me)
	}

	if response, _ := browser.Post(server.URL+"/api/keys", "application/json", nil); response.StatusCode != http.StatusOK {
		t.Fatalf("issue a key: %d", response.StatusCode)
	}
	request, _ := http.NewRequest(http.MethodGet, server.URL+"/api/me", nil)
	request.Header.Set("Authorization", "Bearer "+issued)
	response, err = http.DefaultClient.Do(request)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("with the key: %v, %v", response, err)
	}
	var keyMe struct {
		Provider string `json:"provider"`
		UserID   string `json:"userId"`
	}
	if err := json.NewDecoder(response.Body).Decode(&keyMe); err != nil {
		t.Fatal(err)
	}
	if keyMe.Provider != "apikey" || keyMe.UserID != me.UserID {
		t.Fatalf("the key's identity: %+v, the user's %s", keyMe, me.UserID)
	}

	// A key cannot issue a key, and a wrong key is refused, never passed on to the session.
	request, _ = http.NewRequest(http.MethodPost, server.URL+"/api/keys", nil)
	request.Header.Set("X-API-Key", issued)
	if response, _ := http.DefaultClient.Do(request); response.StatusCode != http.StatusForbidden {
		t.Fatalf("a key issued a key: %d", response.StatusCode)
	}
	wrong, _ := http.NewRequest(http.MethodGet, server.URL+"/api/me", nil)
	wrong.Header.Set("Authorization", "Bearer "+strings.Replace(issued, "vmk_", "vmk_0", 1)[:len(issued)])
	for _, cookie := range jar.Cookies(wrong.URL) {
		wrong.AddCookie(cookie)
	}
	if response, _ := http.DefaultClient.Do(wrong); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a wrong key with a valid session: %d", response.StatusCode)
	}

	// The socket's identity source answers the same.
	upgrade, _ := http.NewRequest(http.MethodGet, server.URL+"/api/v1/socket", nil)
	for _, cookie := range jar.Cookies(upgrade.URL) {
		upgrade.AddCookie(cookie)
	}
	if identity, err := authentication.Identify(ctx, upgrade); err != nil || identity.UserID.String() != me.UserID {
		t.Fatalf("Identify by session: %+v, %v", identity, err)
	}
}

// harness is an Authentication on SQLite against an in-test IdP that knows ada (an admin email), its
// routes on mux behind server.
type harness struct {
	issuer         *oidctest.Issuer
	server         *httptest.Server
	mux            *http.ServeMux
	authentication *Authentication
	users          *service.UserService
	keys           *service.APIKeyService
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	issuer, err := oidctest.Start("vibemon", oidctest.User{Subject: "ada", Email: "ada@example.com", EmailVerified: true, Name: "Ada"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(issuer.Close)
	db := testdatabase.SQLite(t)
	options := &repository.Options{Database: db}
	users, _ := repository.NewUserRepository(options)
	localLogins, _ := repository.NewLocalLoginRepository(options)
	keys, _ := repository.NewAPIKeyRepository(options)
	audit, _ := repository.NewAuditRepository(options)
	namedPools, _ := repository.NewNamedPoolRepository(options)
	userService, _ := service.NewUserService(&service.UserServiceOptions{UserRepository: users, LocalLoginRepository: localLogins, AuditRepository: audit,
		UnitOfWork: db, AdminEmails: []string{"ada@example.com"}})
	keyService, _ := service.NewAPIKeyService(&service.APIKeyServiceOptions{APIKeyRepository: keys, UserRepository: users,
		NamedPoolRepository: namedPools})

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	authentication, err := New(context.Background(), &Options{Issuer: issuer.URL(), ClientID: "vibemon", ClientSecret: "secret",
		ExternalURL: server.URL, EncryptionKey: []byte("0123456789abcdef0123456789abcdef"), InsecureCookie: true,
		UserService: userService, APIKeyService: keyService, LocalLogins: localLogins})
	if err != nil {
		t.Fatal(err)
	}
	auth.RegisterRoutes(mux, authentication.Routes())
	return &harness{issuer: issuer, server: server, mux: mux, authentication: authentication, users: userService, keys: keyService}
}
