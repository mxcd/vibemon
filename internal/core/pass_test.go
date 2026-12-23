package core

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/peer"
)

// A standby passes a request on under the deadline it would give its body itself.
func TestPassedBodyHasADeadline(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	active := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { _, _ = io.ReadAll(r.Body) })}
	go func() { _ = active.Serve(peer.Listen(listener, func() (string, bool) { return "s", true })) }()
	s := &server{cfg: &serverConfig{MaxInflight: 1}, bodyWait: 200 * time.Millisecond}
	serve := &Serve{server: s}
	forwarder, err := peer.NewForwarder(&peer.Options{Passing: serve.BodyDeadline, Active: func(context.Context) (peer.Holder, error) {
		return peer.Holder{Epoch: 1, Address: listener.Addr().String(), Secret: "s"}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	s.pass = forwarder
	front := httptest.NewServer(http.HandlerFunc(s.passOn))
	t.Cleanup(front.Close)
	t.Cleanup(func() { _ = active.Close() }) // first: the front server's Close waits for its handler
	conn := slowBody(t, strings.TrimPrefix(front.URL, "http://"), "made-up", "stalled")
	waitFor(t, func() bool { return s.inflight.Load() == 1 })
	waitFor(t, func() bool { return s.inflight.Load() == 0 })
	_ = conn.Close()
}

// A standby that refuses a request itself does so under the deadline too: net/http reads the unread
// body before it sends the answer, which would otherwise wait for as long as the client likes.
func TestAStandbysRefusalDoesNotWaitForTheBody(t *testing.T) {
	forwarder, err := peer.NewForwarder(&peer.Options{Wait: 50 * time.Millisecond, Retry: 5 * time.Millisecond,
		Active: func(context.Context) (peer.Holder, error) { return peer.Holder{}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	for name, inflight := range map[string]int64{"busy": 1, "nobody is active": 0} {
		t.Run(name, func(t *testing.T) {
			s, _ := testServe(t)
			s.cfg.MaxInflight, s.bodyWait, s.pass = 1, 200*time.Millisecond, forwarder
			s.inflight.Store(inflight) // the slots taken already
			front := httptest.NewServer(http.HandlerFunc(s.passOn))
			t.Cleanup(front.Close)
			conn := slowBody(t, strings.TrimPrefix(front.URL, "http://"), "made-up", "stalled")
			if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				_ = conn.Close() // so that the server can end
				t.Fatalf("no answer: %v", err)
			}
			_ = response.Body.Close()
			if response.StatusCode != http.StatusServiceUnavailable {
				t.Errorf("answered %d", response.StatusCode)
			}
		})
	}
}
