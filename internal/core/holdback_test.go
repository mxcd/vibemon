package core

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// heldBack is a replica that admits, over a stub upstream, with one lease run.
func heldBack(t *testing.T) (*Serve, *memStore) {
	t.Helper()
	s, _ := proxyServe(t, claudeLogins("a@x.io"), ordered(nil, "a@x.io"), nil)
	addRun(s, 1, kindClaude)
	m := &memStore{runs: map[string][]byte{}, finished: map[string][]byte{}}
	s.runStore = m
	s.pass = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	serve := &Serve{server: s}
	serve.Admit()
	return serve, m
}

// halfSent is a request whose body has not arrived in full: admitted, and not written down.
func halfSent(t *testing.T, serve *Serve, url string) net.Conn {
	t.Helper()
	conn := slowBody(t, strings.TrimPrefix(url, "http://"), tokenFor(kindClaude, 1), "held")
	waitFor(t, func() bool { return serve.server.arriving.Load() == 1 })
	return conn
}

func holding(serve *Serve) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		serve.HoldBack()
	}()
	return done
}

// postStatus sends a whole request and answers its status.
func postStatus(t *testing.T, url, token string) int {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, url+"/v1/messages", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Api-Key", token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	return response.StatusCode
}

// A planned stop refuses no request that was admitted and not yet written down, on either port.
func TestAHeldRequestIsAnsweredAcrossAPlannedStop(t *testing.T) {
	for name, front := range map[string]func(*Serve) http.Handler{
		"the public port": func(serve *Serve) http.Handler { return serve.server },
		"the peer port":   func(serve *Serve) http.Handler { return serve.Local(http.NotFoundHandler()) },
	} {
		t.Run(name, func(t *testing.T) {
			serve, _ := heldBack(t)
			server := httptest.NewServer(front(serve))
			t.Cleanup(server.Close)
			conn := halfSent(t, serve, server.URL)
			done := holding(serve)
			waitFor(t, func() bool { return !serve.server.admitting.Load() })
			select {
			case <-done:
				t.Fatal("it did not wait for the request")
			case <-time.After(300 * time.Millisecond):
			}
			// a new one meanwhile: passed on from the public port, still taken from the peer port
			want := map[string]int{"the public port": http.StatusTeapot, "the peer port": http.StatusOK}[name]
			if code := postStatus(t, server.URL, tokenFor(kindClaude, 1)); code != want {
				t.Errorf("a request during the wait: %d, want %d", code, want)
			}
			if _, err := io.WriteString(conn, strings.Repeat(" ", 998)+"}"); err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			_ = response.Body.Close()
			if response.StatusCode != http.StatusOK {
				t.Errorf("answered %d", response.StatusCode)
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("still holding")
			}
		})
	}
}

// A body that never ends holds the handover 2 s, and a process whose time is over waits for nothing.
func TestHoldingBackIsBounded(t *testing.T) {
	for name, c := range map[string]struct {
		lost        bool
		least, most time.Duration
	}{
		"a body that never ends": {least: holdAtMost, most: holdAtMost + 2*time.Second},
		"the time is over":       {lost: true, most: time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			serve, m := heldBack(t)
			server := httptest.NewServer(serve.server)
			t.Cleanup(server.Close)
			conn := halfSent(t, serve, server.URL)
			defer func() { _ = conn.Close() }()
			m.stoodDown.Store(c.lost)
			began := time.Now()
			select {
			case <-holding(serve):
			case <-time.After(10 * time.Second):
				t.Fatal("it does not end")
			}
			if took := time.Since(began); took < c.least || took > c.most {
				t.Errorf("held for %s", took)
			}
		})
	}
}

// A request that is written down holds nothing back, however long its answer takes.
func TestAWrittenDownRequestHoldsNothingBack(t *testing.T) {
	answer := make(chan struct{})
	s, stub := proxyServe(t, claudeLogins("a@x.io"), ordered(nil, "a@x.io"), map[string]http.HandlerFunc{
		"tok-a@x.io": func(w http.ResponseWriter, r *http.Request) { <-answer; ok200(w, r) },
	})
	addRun(s, 1, kindClaude)
	serve := &Serve{server: s}
	serve.Admit()
	done := make(chan int, 1)
	go func() { done <- send(s, kindClaude, 1).Code }()
	defer func() {
		close(answer)
		if code := <-done; code != http.StatusOK {
			t.Errorf("answered %d", code)
		}
	}()
	waitFor(t, func() bool { return len(stub.requests()) == 1 })
	began := time.Now()
	select {
	case <-holding(serve):
	case <-time.After(10 * time.Second):
		t.Fatal("it does not end")
	}
	if took := time.Since(began); took > time.Second {
		t.Errorf("held for %s", took)
	}
}

// Written down is not enough: a request that is not past the last check before its send would still be
// refused after the handover.
func TestARequestWrittenDownAndNotSentIsWaitedFor(t *testing.T) {
	s, _ := proxyServe(t, claudeLogins("a@x.io"), ordered(nil, "a@x.io"), nil)
	addRun(s, 1, kindClaude)
	between, release := make(chan struct{}), make(chan struct{})
	upstream := s.upstream
	s.upstream = func(kind string, a *Account) *url.URL {
		close(between)
		<-release
		return upstream(kind, a)
	}
	serve := &Serve{server: s}
	serve.Admit()
	answered := make(chan int, 1)
	go func() { answered <- send(s, kindClaude, 1).Code }()
	<-between
	done := holding(serve)
	select {
	case <-done:
		t.Error("it did not wait for the send")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if code := <-answered; code != http.StatusOK {
		t.Errorf("answered %d", code)
	}
	<-done
}
