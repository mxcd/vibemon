package main

import (
	"net/http"
	"os"
	"sync"
	"testing"
	"time"
)

// TestDashboardE2EServer serves the dashboard around the fake pool with the in-test IdP on a random
// loopback port for web/e2e/dashboard.ts (`just dashboard-e2e`), until the script posts /e2e/stop.
// The address goes to the file VIBEMON_DASHBOARD_E2E_ADDR_FILE names. /e2e/bump stands in for a
// poll: it moves the first account's weekly window and tells the live reads.
func TestDashboardE2EServer(t *testing.T) {
	addressFile := os.Getenv("VIBEMON_DASHBOARD_E2E_ADDR_FILE")
	if addressFile == "" {
		t.Skip("set VIBEMON_DASHBOARD_E2E_ADDR_FILE to serve the dashboard for the browser test")
	}
	stop := make(chan struct{})
	var once sync.Once
	app := startWrappedApplication(t, "", func(app *testApplication, router http.Handler) http.Handler {
		mux := http.NewServeMux()
		mux.Handle("/", router)
		mux.HandleFunc("POST /e2e/bump", func(writer http.ResponseWriter, _ *http.Request) {
			app.pool.mutex.Lock()
			usage := *app.pool.accounts[0].Usage
			usage.Weekly.Percent += 7
			app.pool.accounts[0].Usage = &usage
			app.pool.mutex.Unlock()
			app.pool.changed()
			writer.WriteHeader(http.StatusNoContent)
		})
		mux.HandleFunc("POST /e2e/stop", func(writer http.ResponseWriter, _ *http.Request) {
			once.Do(func() { close(stop) })
			writer.WriteHeader(http.StatusNoContent)
		})
		return mux
	})
	// bob and carol have signed in once, so the admin finds them to share with.
	app.signIn(t, "bob")
	app.signIn(t, "carol")
	if err := os.WriteFile(addressFile, []byte(app.server.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stop:
	case <-time.After(5 * time.Minute):
		t.Fatal("the browser test did not finish within 5 minutes")
	}
}
