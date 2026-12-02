package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	livewireclient "github.com/govengers/livewire/client"

	"github.com/mxcd/vibemon/internal/controller"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

// Review round 5, finding 1: on PostgreSQL rundown reads never wedge the pool. Each read holds its
// transaction's connection while the charts, under one process-wide lock, read the history; that
// read runs on a connection beside them (Database.Aside). Six open Overview pages (a live rundown
// subscription each, ranges of their own) on pool_max_conns=4, one change of the pool as every poll
// publishes it, and twelve rundown reads at once: everything answers, and afterwards the API and the
// readiness ping do too.
func TestRundownReadsLeaveThePoolUsable(t *testing.T) {
	url := testdatabase.PostgresURL(t)
	separator := "?"
	if strings.Contains(url, "?") {
		separator = "&"
	}
	app := startTestApplication(t, url+separator+"pool_max_conns=4")
	historyContext, stopHistory := context.WithCancel(context.Background())
	history := startDatabaseHistory(historyContext, app.database, app.repositories.history)
	t.Cleanup(func() { stopHistory(); history.Wait() })
	app.pool.history = history
	bob := app.signIn(t, "bob").withKey("read")

	tabs, closeTabs := context.WithCancel(context.Background())
	defer closeTabs()
	var pushes sync.WaitGroup
	for i := range 6 {
		tab, err := livewireclient.New(&livewireclient.Options{BaseURL: app.server.URL + controller.BasePath, APIKey: bob.key})
		if err != nil {
			t.Fatal(err)
		}
		channel, err := livewireclient.Subscribe[json.RawMessage](tabs, tab, "rundown",
			livewireclient.Parameters{"range": model.ChartRanges[i%len(model.ChartRanges)]})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case first := <-channel:
			if first.Err != nil {
				t.Fatalf("tab %d: %v", i, first.Err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("tab %d got no snapshot", i)
		}
		pushes.Go(func() {
			for range channel {
			}
		})
	}
	app.pool.changed() // what a poll publishes: every subscription runs again

	client := &http.Client{Timeout: 30 * time.Second}
	get := func(path string) (int, string) {
		request, _ := http.NewRequest(http.MethodGet, app.server.URL+path, nil)
		request.Header.Set("X-API-Key", bob.key)
		response, err := client.Do(request)
		if err != nil {
			return 0, err.Error()
		}
		defer func() { _ = response.Body.Close() }()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(body)
	}
	var reads sync.WaitGroup
	failures := make(chan string, 12)
	for i := range 12 {
		reads.Go(func() {
			status, body := get("/api/v1/rundown?range=" + model.ChartRanges[i%len(model.ChartRanges)])
			if status != http.StatusOK && !(status == http.StatusBadRequest && strings.Contains(body, "busy")) {
				failures <- fmt.Sprintf("%d %.120s", status, body)
			}
		})
	}
	reads.Wait()
	close(failures)
	for failure := range failures {
		t.Errorf("a rundown read: %s", failure)
	}
	if status, body := get("/api/v1/me"); status != http.StatusOK {
		t.Fatalf("GET /api/v1/me with the pages open: %d %s", status, body)
	}
	if err := app.database.Ping(context.Background()); err != nil {
		t.Fatalf("the readiness ping with the pages open: %v", err)
	}
	closeTabs()
	pushes.Wait()
}
