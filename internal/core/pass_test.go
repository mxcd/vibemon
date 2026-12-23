package core

import (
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
