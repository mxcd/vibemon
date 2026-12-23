package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mxcd/vibemon/internal/controller"
	"github.com/mxcd/vibemon/internal/oidctest"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

func TestMain(m *testing.M) {
	if os.Getenv(replicaProcess) != "" {
		os.Exit(serveAsReplica())
	}
	os.Exit(testdatabase.Main(m).Run())
}

// The people of the tests: ada is an admin by her verified email, bob and carol are users.
var testUsers = []oidctest.User{
	{Subject: "ada", Email: "ada@example.com", EmailVerified: true, Name: "Ada Lovelace"},
	{Subject: "bob", Email: "bob@example.com", EmailVerified: true, Name: "Bob Builder"},
	{Subject: "carol", Email: "carol@example.com", EmailVerified: true, Name: "Carol Shaw"},
}

// testApplication is the dashboard and its API on a loopback port, around a fake pool, signed in
// through an in-test IdP.
type testApplication struct {
	*application
	server     *httptest.Server
	issuer     *oidctest.Issuer
	pool       *fakePool
	meter      *fakeMeter
	sqlitePath string // where the application's SQLite is, when it has no database URL
}

func startTestApplication(t testing.TB, databaseURL string) *testApplication {
	t.Helper()
	return startWrappedApplication(t, databaseURL, nil)
}

// startWrappedApplication is startTestApplication with wrap around the router (the browser test's
// stand-in routes); nil serves the router as it is.
func startWrappedApplication(t testing.TB, databaseURL string, wrap func(app *testApplication, router http.Handler) http.Handler) *testApplication {
	t.Helper()
	issuer, err := oidctest.Start("vibemon", testUsers...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(issuer.Close)
	var handler atomic.Pointer[http.Handler]
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		(*handler.Load()).ServeHTTP(writer, request)
	}))
	origin := "http://" + server.Listener.Addr().String()
	pool, meter := newFakePool(time.Now()), newFakeMeter()
	sqlitePath := filepath.Join(t.TempDir(), "vibemon.db")
	ctx, cancel := context.WithCancel(context.Background())
	app, err := newApplication(ctx, &applicationOptions{
		Configuration: &configuration{DatabaseURL: databaseURL, PublicURL: origin, OIDCIssuer: issuer.URL(), OIDCClientID: "vibemon",
			OIDCClientSecret: "secret", SessionKey: "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=", AdminEmails: []string{"ada@example.com"},
			InsecureCookie: true},
		Pool: pool, Leases: meter, SQLitePath: sqlitePath,
		Events: io.Discard,
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	pool.onChange = func() { app.database.Feed().Publish(controller.TablePool) }
	running := &testApplication{sqlitePath: sqlitePath, application: app, server: server, issuer: issuer, pool: pool, meter: meter}
	router := app.router
	if wrap != nil {
		router = wrap(running, router)
	}
	handler.Store(&router)
	server.Start()
	t.Cleanup(func() {
		server.Close()
		cancel()
		app.close()
	})
	return running
}

// caller is one way into the API: a signed-in browser, an API key or nobody.
type caller struct {
	t      testing.TB
	app    *testApplication
	client *http.Client
	key    string
}

func (a *testApplication) anonymous(t testing.TB) *caller {
	return &caller{t: t, app: a, client: &http.Client{}}
}

// signIn signs subject in through the IdP and answers its browser.
func (a *testApplication) signIn(t testing.TB, subject string) *caller {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	a.issuer.SignInNext(subject)
	response, err := client.Get(a.server.URL + "/auth/login?return_to=/api/v1/me")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), `"email"`) {
		t.Fatalf("sign-in of %s: %d %s", subject, response.StatusCode, body)
	}
	return &caller{t: t, app: a, client: client}
}

// withKey issues a key of the caller's user with the scopes and answers a caller using it.
func (c *caller) withKey(scopes ...string) *caller {
	c.t.Helper()
	var created struct {
		Key string `json:"secret"`
	}
	c.must(http.MethodPost, "/api/v1/keys", map[string]any{"name": "test " + strings.Join(scopes, "+"), "scopes": scopes},
		http.StatusCreated, &created)
	return &caller{t: c.t, app: c.app, client: &http.Client{}, key: created.Key}
}

func (c *caller) do(method, path string, body any) (int, []byte) {
	c.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	request, _ := http.NewRequest(method, c.app.server.URL+path, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet {
		request.Header.Set("Idempotency-Key", uuid.NewString())
		request.Header.Set("Origin", c.app.server.URL) // as a browser on the dashboard sends it
	}
	if c.key != "" {
		request.Header.Set("Authorization", "Bearer "+c.key)
	}
	response, err := c.client.Do(request)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, _ := io.ReadAll(response.Body)
	return response.StatusCode, raw
}

func (c *caller) must(method, path string, body any, status int, into any) {
	c.t.Helper()
	got, raw := c.do(method, path, body)
	if got != status {
		c.t.Fatalf("%s %s: %d, want %d: %s", method, path, got, status, raw)
	}
	if into != nil {
		if err := json.Unmarshal(raw, into); err != nil {
			c.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
}

func (c *caller) me() (id string) {
	c.t.Helper()
	var me struct {
		ID string `json:"id"`
	}
	c.must(http.MethodGet, "/api/v1/me", nil, http.StatusOK, &me)
	return me.ID
}
