package replicas_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/mxcd/vibemon/test/provider"
)

// dbProxy stands between one replica and PostgreSQL. It can cut the replica off, hold it before a
// statement, which it knows by its name, and lose the answer to a win of the leadership.
type dbProxy struct {
	listener         net.Listener
	network, address string // of PostgreSQL
	url              string // what the replica connects to

	mu          sync.Mutex
	cutOff      bool
	connections []net.Conn
	beforeSend  *provider.Barrier // the attempt is committed, the replica does not know it yet
	held        string            // the statement beforeStatement waits for
	before      *provider.Barrier // the statement has not reached the database
	loseWin     bool              // the answer that makes this replica active never arrives
	lost        bool
}

func newDBProxy(t *testing.T, databaseURL string) *dbProxy {
	t.Helper()
	config, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &dbProxy{listener: listener, network: "tcp", address: net.JoinHostPort(config.Host, strconv.Itoa(int(config.Port)))}
	if strings.HasPrefix(config.Host, "/") {
		p.network, p.address = "unix", fmt.Sprintf("%s/.s.PGSQL.%d", config.Host, config.Port)
	}
	user := url.User(config.User)
	if config.Password != "" {
		user = url.UserPassword(config.User, config.Password)
	}
	// Every statement goes by its text, so that the proxy can tell them apart.
	p.url = (&url.URL{Scheme: "postgres", User: user, Host: listener.Addr().String(), Path: "/" + config.Database,
		RawQuery: "sslmode=disable&default_query_exec_mode=exec"}).String()
	t.Cleanup(func() {
		_ = listener.Close()
		p.cut()
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, b := range []*provider.Barrier{p.beforeSend, p.before} {
			if b != nil {
				b.Release()
			}
		}
	})
	go p.accept()
	return p
}

func (p *dbProxy) accept() {
	for {
		client, err := p.listener.Accept()
		if err != nil {
			return
		}
		server, err := net.Dial(p.network, p.address)
		p.mu.Lock()
		if err != nil || p.cutOff {
			p.mu.Unlock()
			_ = client.Close()
			if server != nil {
				_ = server.Close()
			}
			continue
		}
		p.connections = append(p.connections, client, server)
		p.mu.Unlock()
		go p.join(client, server)
	}
}

// join copies both ways, and holds at the armed barrier.
func (p *dbProxy) join(client, server net.Conn) {
	var mu sync.Mutex
	var holdAnswer *provider.Barrier // the next answer of the server waits at it
	asked, deaf := false, false      // for the leadership; nothing of the server arrives any more
	go func() {
		defer func() { _ = client.Close() }()
		buffer := make([]byte, 64<<10)
		for {
			n, err := server.Read(buffer)
			if n > 0 {
				mu.Lock()
				b := holdAnswer
				holdAnswer = nil
				if asked && hasRow(buffer[:n]) {
					deaf = true
					p.mu.Lock()
					p.loseWin, p.lost = false, true
					p.mu.Unlock()
				}
				asked = false
				swallow := deaf
				mu.Unlock()
				if swallow {
					continue
				}
				if b != nil {
					b.Wait()
				}
				if _, werr := client.Write(buffer[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	defer func() { _ = server.Close() }()
	buffer := make([]byte, 64<<10)
	attempting := false
	for {
		n, err := client.Read(buffer)
		if n > 0 {
			chunk := buffer[:n]
			p.mu.Lock()
			if p.loseWin && bytes.Contains(chunk, []byte("name: BecomeActive")) {
				mu.Lock()
				asked = true
				mu.Unlock()
			}
			if p.beforeSend != nil {
				attempting = attempting || bytes.Contains(chunk, []byte("name: BeginAttempt"))
				if attempting && bytes.Contains(chunk, []byte("commit\x00")) {
					mu.Lock()
					holdAnswer, p.beforeSend = p.beforeSend, nil
					mu.Unlock()
					attempting = false
				}
			}
			var held *provider.Barrier
			if p.before != nil && bytes.Contains(chunk, []byte("name: "+p.held)) {
				held, p.before = p.before, nil
			}
			p.mu.Unlock()
			if held != nil {
				held.Wait()
			}
			if _, werr := server.Write(chunk); werr != nil {
				return
			}
		}
		if err != nil {
			if err != io.EOF {
				_ = client.Close()
			}
			return
		}
	}
}

func (p *dbProxy) holdBeforeSend() *provider.Barrier {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.beforeSend = provider.NewBarrier()
	return p.beforeSend
}

func (p *dbProxy) holdBeforeStore() *provider.Barrier { return p.holdBefore("StoreLogin") }

// holdBefore holds the replica's next send of the statement of that name.
func (p *dbProxy) holdBefore(statement string) *provider.Barrier {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held, p.before = statement, provider.NewBarrier()
	return p.before
}

// loseTheWin lets the database answer that this replica is active, and loses that answer; the
// connection stays open.
func (p *dbProxy) loseTheWin() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loseWin = true
}

func (p *dbProxy) wasLost() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lost
}

// hasRow says whether the messages of the server in chunk hold a row of a result.
func hasRow(chunk []byte) bool {
	for len(chunk) >= 5 {
		if chunk[0] == 'D' {
			return true
		}
		length := 1 + int(binary.BigEndian.Uint32(chunk[1:5]))
		if length > len(chunk) {
			break
		}
		chunk = chunk[length:]
	}
	return false
}

// cut closes every connection and takes no new one until restore.
func (p *dbProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cutOff = true
	for _, c := range p.connections {
		_ = c.Close()
	}
	p.connections = nil
}

func (p *dbProxy) restore() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cutOff = false
}
