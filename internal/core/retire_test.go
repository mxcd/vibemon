package core

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Requests that keep coming do not keep the listener open past the linger, none that was taken is
// cut, and what came on the peer port is waited for.
func TestADrainClosesTheListenerUnderLoad(t *testing.T) {
	m := sharedStore(t)
	beforeSecrets := secrets
	t.Cleanup(func() { secrets = beforeSecrets })
	t.Setenv("VIBEMON_STATE", "")
	serve, err := OpenServe(&ServeOptions{Listen: "127.0.0.1:0", Ops: "127.0.0.1:0", Shared: m})
	if err != nil {
		t.Fatal(err)
	}
	var taken, answered atomic.Int64
	serve.Listen(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		taken.Add(1)
		<-time.After(20 * time.Millisecond) // long enough that one is always under way
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(serve.Exit)
	// one of the peer port, which is counted like one of the public listener
	serve.server.inflight.Add(1)

	stop := make(chan struct{})
	var clients sync.WaitGroup
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 30 * time.Second}
	for range 8 {
		clients.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				response, err := client.Get("http://" + serve.PublicAddress + "/v1/x")
				if err != nil {
					<-time.After(10 * time.Millisecond) // refused once the listener is closed
					continue
				}
				_ = response.Body.Close()
				answered.Add(1)
			}
		})
	}
	stopClients := sync.OnceFunc(func() { close(stop); clients.Wait() })
	defer stopClients()
	waitFor(t, func() bool { return answered.Load() > 20 })

	cut, cutNow := context.WithCancel(context.Background())
	defer cutNow()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		serve.Drain(cut, 200*time.Millisecond)
	}()
	waitFor(t, func() bool {
		conn, err := net.Dial("tcp", serve.PublicAddress)
		if err == nil {
			_ = conn.Close()
		}
		return err != nil
	})
	select {
	case <-drained:
		t.Fatal("drained with a request of the peer port under way")
	case <-time.After(200 * time.Millisecond):
	}
	serve.server.inflight.Add(-1)
	select {
	case <-drained:
	case <-time.After(10 * time.Second):
		t.Fatal("the drain does not end")
	}
	stopClients()
	if taken.Load() != answered.Load() {
		t.Errorf("%d taken, %d answered", taken.Load(), answered.Load())
	}
}

// Once retired a replica shows nothing of the accounts and their runs, which are the next one's.
func TestARetiredReplicaForgetsTheAccountGauges(t *testing.T) {
	m := sharedStore(t)
	beforeSecrets := secrets
	t.Cleanup(func() { secrets = beforeSecrets })
	t.Setenv("VIBEMON_STATE", "")
	serve, err := OpenServe(&ServeOptions{Listen: "127.0.0.1:0", Ops: "127.0.0.1:0", Shared: m})
	if err != nil {
		t.Fatal(err)
	}
	serve.Listen(http.NotFoundHandler())
	t.Cleanup(func() { serve.Drain(context.Background(), 0); serve.Exit() })
	serve.Admit()
	for _, name := range accountGauges {
		serve.server.metrics.set(name, 1, "account", "made-up@example.com")
	}
	serve.Retire()
	scraped := httptest.NewRecorder()
	serve.server.opsHandler().ServeHTTP(scraped, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if body := scraped.Body.String(); strings.Contains(body, "made-up@example.com") {
		t.Errorf("still shown:\n%s", body)
	}
}

// stuckWriter is a scraper that does not read.
type stuckWriter struct {
	*httptest.ResponseRecorder
	writing, release chan struct{}
	first            sync.Once
}

func (s *stuckWriter) Write(p []byte) (int, error) {
	s.first.Do(func() { close(s.writing) })
	<-s.release
	return len(p), nil
}

// A scrape whose client does not read holds neither the retiring nor a request's counting.
func TestAStuckScrapeHoldsNothing(t *testing.T) {
	m := sharedStore(t)
	beforeSecrets := secrets
	t.Cleanup(func() { secrets = beforeSecrets })
	t.Setenv("VIBEMON_STATE", "")
	serve, err := OpenServe(&ServeOptions{Listen: "127.0.0.1:0", Ops: "127.0.0.1:0", Shared: m})
	if err != nil {
		t.Fatal(err)
	}
	serve.Listen(http.NotFoundHandler())
	t.Cleanup(func() { serve.Drain(context.Background(), 0); serve.Exit() })
	serve.Admit()
	scraper := &stuckWriter{ResponseRecorder: httptest.NewRecorder(), writing: make(chan struct{}), release: make(chan struct{})}
	scraped := make(chan struct{})
	go func() {
		defer close(scraped)
		serve.server.opsHandler().ServeHTTP(scraper, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	}()
	defer func() { close(scraper.release); <-scraped }()
	<-scraper.writing
	for name, step := range map[string]func(){
		"Retire":     serve.Retire,
		"a counting": func() { serve.server.metrics.inc("vibemon_proxy_requests_total", "harness", kindClaude, "code", "200") },
	} {
		done := make(chan struct{})
		go func() { defer close(done); step() }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s waits for the scraper", name)
		}
	}
}
