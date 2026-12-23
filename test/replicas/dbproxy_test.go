package replicas_test

import (
	"bytes"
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

// dbProxy stands between one replica and PostgreSQL. It can cut the replica off, and hold it at two
// places of a refresh, which it knows by the statements' names.
type dbProxy struct {
	listener         net.Listener
	network, address string // of PostgreSQL
	url              string // what the replica connects to

	mu          sync.Mutex
	cutOff      bool
	connections []net.Conn
	beforeSend  *provider.Barrier // the attempt is committed, the replica does not know it yet
	beforeStore *provider.Barrier // the new pair has not reached the database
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
		for _, b := range []*provider.Barrier{p.beforeSend, p.beforeStore} {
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
	go func() {
		defer func() { _ = client.Close() }()
		buffer := make([]byte, 64<<10)
		for {
			n, err := server.Read(buffer)
			if n > 0 {
				mu.Lock()
				b := holdAnswer
				holdAnswer = nil
				mu.Unlock()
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
			if p.beforeStore != nil && bytes.Contains(chunk, []byte("name: StoreLogin")) {
				held, p.beforeStore = p.beforeStore, nil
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

func (p *dbProxy) holdBeforeStore() *provider.Barrier {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.beforeStore = provider.NewBarrier()
	return p.beforeStore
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
