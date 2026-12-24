package sharedstate_test

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/sharedstate"
)

// swallowing passes connections on to the database. The first one that sends a statement holding lose
// gets no answer any more, while the database still gets everything; with a delay, it gets that
// statement's answer late instead.
type swallowing struct {
	lose  string
	delay time.Duration
	lost  atomic.Bool
}

// url is the database's URL through the proxy.
func (p *swallowing) url(t *testing.T, database string) string {
	t.Helper()
	target, err := url.Parse(database)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mutex sync.Mutex
	var open []net.Conn
	t.Cleanup(func() {
		_ = listener.Close()
		mutex.Lock()
		defer mutex.Unlock()
		for _, conn := range open {
			_ = conn.Close()
		}
	})
	query := target.Query()
	network, server := "tcp", target.Host
	if directory := query.Get("host"); directory != "" { // the test server listens on a socket
		network, server = "unix", directory+"/.s.PGSQL."+cmp.Or(query.Get("port"), target.Port(), "5432")
		query.Del("host")
		query.Del("port")
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			upstream, err := net.Dial(network, server)
			if err != nil {
				_ = client.Close()
				continue
			}
			mutex.Lock()
			open = append(open, client, upstream)
			mutex.Unlock()
			p.pass(client, upstream)
		}
	}()
	target.Host = listener.Addr().String()
	// one round trip for a statement, so that it runs although its answer is lost
	query.Set("default_query_exec_mode", "exec")
	target.RawQuery = query.Encode()
	return target.String()
}

func (p *swallowing) pass(client, upstream net.Conn) {
	var deaf, late atomic.Bool
	go func() {
		buffer := make([]byte, 32*1024)
		for {
			n, err := client.Read(buffer)
			if bytes.Contains(buffer[:n], []byte(p.lose)) && p.lost.CompareAndSwap(false, true) {
				if p.delay > 0 {
					late.Store(true)
				} else {
					deaf.Store(true)
				}
			}
			if _, failed := upstream.Write(buffer[:n]); err != nil || failed != nil {
				_ = upstream.Close()
				return
			}
		}
	}()
	go func() {
		buffer := make([]byte, 32*1024)
		for {
			n, err := upstream.Read(buffer)
			if deaf.Load() {
				_, _ = io.Copy(io.Discard, upstream)
				return
			}
			if late.CompareAndSwap(true, false) {
				time.Sleep(p.delay)
			}
			if _, failed := client.Write(buffer[:n]); err != nil || failed != nil {
				_ = client.Close()
				return
			}
		}
	}()
}

// The row tells a handover from a time that ran out, also once the next one won.
func TestOnlyAHandoverReleases(t *testing.T) {
	ctx, w := context.Background(), newWorld(t)
	released := func(store *sharedstate.Store) int64 {
		t.Helper()
		row, err := store.Leadership(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return row.Released
	}
	a := w.active("a")
	if err := a.HandOver(ctx); err != nil {
		t.Fatal(err)
	}
	b := w.active("b")
	if got := released(b); got != a.Epoch() || got == 0 {
		t.Fatalf("after a handover: released %d", got)
	}
	// b's time runs out; neither that nor a handover that comes too late releases it
	w.expire()
	if err := b.HandOver(ctx); err != nil {
		t.Fatal(err)
	}
	c := w.active("c")
	if got := released(c); got != 1 {
		t.Errorf("after a time that ran out: released %d", got)
	}
}

// A try to become active whose answer is lost ends, and the next one gets an answer.
func TestBecomeActiveWithoutAnAnswer(t *testing.T) {
	w := newWorld(t)
	proxy := &swallowing{lose: "name: BecomeActive"}
	w.url = proxy.url(t, w.url)
	a := w.open("a")
	a.StopSettling()
	tried := make(chan error, 1)
	go func() {
		became, err := a.BecomeActive(context.Background(), "a:6664", "s")
		if became {
			t.Error("active without an answer")
		}
		tried <- err
	}()
	select {
	case err := <-tried:
		if err == nil || !proxy.lost.Load() {
			t.Fatalf("the try: %v, answer lost: %v", err, proxy.lost.Load())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the try did not end")
	}
	// the database took the win; it runs out by itself, here at once
	row, err := a.Leadership(context.Background())
	if err != nil || row.Address != "a:6664" || row.Gone >= 0 {
		t.Fatalf("the win that was lost: %+v, %v", row, err)
	}
	w.expire()
	if became, err := a.BecomeActive(context.Background(), "a:6664", "s"); err != nil || !became {
		t.Fatalf("the next try: %v, %v", became, err)
	}
}

// The first clock of a process that becomes active is what it judges keys and leases by until its
// first renewal: a database that is slow to say its time ends the try before anything is claimed.
func TestNobodyBecomesActiveWithoutAQuickClock(t *testing.T) {
	w := newWorld(t)
	proxy := &swallowing{lose: "name: ReadClock", delay: 2 * time.Second}
	w.url = proxy.url(t, w.url)
	a := w.open("a")
	a.StopSettling()
	if became, err := a.BecomeActive(context.Background(), "a:6664", "s"); became || err == nil {
		t.Fatalf("after a slow answer: %v, %v", became, err)
	}
	if row, err := a.Leadership(context.Background()); err != nil || row.Epoch != 0 || row.Address != "" || a.Active() {
		t.Fatalf("claimed: %+v, %v, active %v", row, err, a.Active())
	}
	if became, err := a.BecomeActive(context.Background(), "a:6664", "s"); err != nil || !became {
		t.Fatalf("the next, quick try: %v, %v", became, err)
	}
}

// A claim that is slow to answer does not set the clock: it stays with the quick answer before it.
func TestASlowClaimKeepsTheQuickClock(t *testing.T) {
	w := newWorld(t)
	proxy := &swallowing{lose: "name: BecomeActive", delay: 3 * time.Second}
	w.url = proxy.url(t, w.url)
	a := w.open("a")
	a.StopSettling()
	if became, err := a.BecomeActive(context.Background(), "a:6664", "s"); err != nil || !became || !proxy.lost.Load() {
		t.Fatalf("%v, %v", became, err)
	}
	var database time.Time
	if err := w.raw.QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&database); err != nil {
		t.Fatal(err)
	}
	if off := a.Now().Sub(database).Abs(); off > time.Second/2 {
		t.Fatalf("%v away from the database's time", off)
	}
}
