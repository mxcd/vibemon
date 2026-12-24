// Package peer is how a replica of vibemon serve that stands by passes a request on to the active
// one. Every passed request gets a connection of its own that starts with a handshake: the standby
// sends 32 random bytes, and the peer answers with their HMAC under the secret of the current epoch,
// only if it is active and has loaded the state. Nothing of a request is sent before that answer, so
// an address that now belongs to another process, a replica that has handed over and one that is
// still loading get nothing of it.
//
// Listen is the active side, Forwarder the standby's. What comes in on the peer listener is never
// passed on: the listener is the mark, no header is.
package peer

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

const (
	challengeSize = 32
	// defaultHandshake bounds one handshake on either side.
	defaultHandshake = 2 * time.Second
	// acceptRetry is the pause after a failed accept that is not the listener's end.
	acceptRetry = 10 * time.Millisecond
)

// answer is what proves that a peer knows the secret.
func answer(secret string, challenge []byte) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(challenge)
	return mac.Sum(nil)
}

// Listen wraps the peer port: a connection is accepted only after its handshake. secret answers the
// current epoch's secret, and false while this process is not active or has not loaded the state: the
// connection is then closed without an answer. arriving counts a connection from before secret is
// asked, so whoever stops answering it and then reads the count misses none; what it returns, which
// takes it twice, is called when the connection ends, or before that by Counted.
func Listen(inner net.Listener, secret func() (string, bool), arriving func() (counted func())) net.Listener {
	l := &listener{Listener: inner, secret: secret, arriving: arriving, accepted: make(chan net.Conn), failed: make(chan error), closed: make(chan struct{})}
	go l.run()
	return l
}

type listener struct {
	net.Listener
	secret   func() (string, bool)
	arriving func() func()
	accepted chan net.Conn
	failed   chan error
	closed   chan struct{}
	once     sync.Once
}

// run shakes hands with each connection on a goroutine of its own, so that a silent one holds up no
// other.
func (l *listener) run() {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			select {
			case l.failed <- err:
			case <-l.closed:
				return
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(acceptRetry)
			continue
		}
		go l.shake(conn)
	}
}

func (l *listener) shake(conn net.Conn) {
	challenge := make([]byte, challengeSize)
	err := conn.SetDeadline(time.Now().Add(defaultHandshake))
	if err == nil {
		_, err = io.ReadFull(conn, challenge)
	}
	if err == nil {
		conn = &proven{Conn: conn, counted: l.arriving()}
		secret, active := l.secret()
		if !active || secret == "" {
			_ = conn.Close()
			return
		}
		_, err = conn.Write(answer(secret, challenge))
	}
	if err == nil {
		err = conn.SetDeadline(time.Time{})
	}
	if err != nil {
		_ = conn.Close()
		return
	}
	select {
	case l.accepted <- conn:
	case <-l.closed:
		_ = conn.Close()
	}
}

// proven is an accepted connection, counted as arriving until counted is called.
type proven struct {
	net.Conn
	counted func()
}

func (c *proven) Close() error {
	c.counted()
	return c.Conn.Close()
}

// CloseWrite is how net/http ends an answer to a request whose body it did not read.
func (c *proven) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}

type countedKey struct{}

// ConnContext is the http.Server's on a listener of Listen: it lets Counted find the connection.
func ConnContext(ctx context.Context, conn net.Conn) context.Context {
	if c, ok := conn.(*proven); ok {
		return context.WithValue(ctx, countedKey{}, c.counted)
	}
	return ctx
}

// Counted ends the arriving of the connection of the request of ctx: the request counts itself now.
func Counted(ctx context.Context) {
	if counted, ok := ctx.Value(countedKey{}).(func()); ok {
		counted()
	}
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.accepted:
		return conn, nil
	case err := <-l.failed:
		return nil, err
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *listener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.Listener.Close()
}
