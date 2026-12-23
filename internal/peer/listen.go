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
// connection is then closed without an answer.
func Listen(inner net.Listener, secret func() (string, bool)) net.Listener {
	l := &listener{Listener: inner, secret: secret, accepted: make(chan net.Conn), failed: make(chan error), closed: make(chan struct{})}
	go l.run()
	return l
}

type listener struct {
	net.Listener
	secret   func() (string, bool)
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
