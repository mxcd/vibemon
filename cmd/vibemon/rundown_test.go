package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	livewireclient "github.com/govengers/livewire/client"

	"github.com/mxcd/vibemon/internal/controller"
	"github.com/mxcd/vibemon/internal/core"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

// engineCharts draws the rundown with core's engine: Serve.Rundown, its chart cache under one
// process-wide lock and the history read on the store serve uses. It counts the draws that finished
// and keeps the failures.
type engineCharts struct {
	engine   *core.Serve
	mu       sync.Mutex
	answered int
	failures []error
}

func (e *engineCharts) Rundown(ctx context.Context, rangeID string, gauges []string, uses func(key string) bool) (*model.Rundown, error) {
	rundown, err := e.engine.Rundown(ctx, rangeID, gauges, uses)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.failures = append(e.failures, err)
	} else {
		e.answered++
	}
	return rundown, err
}

func (e *engineCharts) outcomes() (answered int, failures []error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.answered, slices.Clone(e.failures)
}

// Review round 5, finding 1: on PostgreSQL rundown reads never wedge the pool. Each read holds its
// transaction's connection while core's charts, under one process-wide lock, read the history; that
// read runs on a connection beside them (Database.Aside). Core's engine draws the charts (opened on a
// state directory of the test's own and never run: no poll, no vault), so a change to its chart
// cache is caught (review round 6, finding 4). Six open Overview pages (a live rundown subscription
// each, ranges of their own) on pool_max_conns=4, one change of the pool as every poll publishes it:
// every subscription runs again without an error; then twelve rundown reads at once: everything
// answers, and afterwards the API and the readiness ping do too.
func TestRundownReadsLeaveThePoolUsable(t *testing.T) {
	url := testdatabase.PostgresURL(t)
	separator := "?"
	if strings.Contains(url, "?") {
		separator = "&"
	}
	app := startTestApplication(t, url+separator+"pool_max_conns=4")
	t.Setenv("VIBEMON_STATE", t.TempDir())
	t.Setenv("VIBEMON_CODEX_HOMES", t.TempDir()) // a server on a Mac wants both, and then keeps off the keychain
	t.Setenv("VIBEMON_CONFIG", "")
	engine, err := core.OpenServe(&core.ServeOptions{Listen: "127.0.0.1:0", Ops: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	historyContext, stopHistory := context.WithCancel(context.Background())
	history := startDatabaseHistory(historyContext, app.database, app.repositories.history)
	t.Cleanup(func() { stopHistory(); history.Wait() })
	if err := engine.UseHistory(history); err != nil {
		t.Fatal(err)
	}
	charts := &engineCharts{engine: engine}
	app.pool.charts = charts
	bob := app.signIn(t, "bob").withKey("read")

	tabs, closeTabs := context.WithCancel(context.Background())
	defer closeTabs()
	var pushes sync.WaitGroup
	pushErrors := make(chan error, 64)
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
			for push := range channel {
				if push.Err != nil && tabs.Err() == nil {
					select {
					case pushErrors <- push.Err:
					default:
					}
				}
			}
		})
	}
	// Review round 7, finding 3: the six reruns have drawn their charts, not merely begun, before
	// anything else asks; a rerun that failed fails the test.
	before, _ := charts.outcomes()
	app.pool.changed() // what a poll publishes: every subscription runs again
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		answered, failures := charts.outcomes()
		if len(failures) > 0 {
			t.Fatalf("a rerun's charts: %v", errors.Join(failures...))
		}
		if answered >= before+6 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the subscriptions' reruns drew %d of 6 charts", answered-before)
		}
	}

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
	close(pushErrors)
	for err := range pushErrors {
		t.Errorf("a subscription answered: %v", err)
	}
}
