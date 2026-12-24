package peer

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// row is the leadership row the standby reads.
type row struct {
	mutex  sync.Mutex
	holder Holder
	err    error
}

func (r *row) set(holder Holder) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.holder = holder
}

func (r *row) read(context.Context) (Holder, error) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	return r.holder, r.err
}

// replica is a peer port with a handler behind it.
type replica struct {
	address string
	active  atomic.Bool
	arrived atomic.Int32
}

func startReplica(t *testing.T, secret string, handler http.HandlerFunc) *replica {
	t.Helper()
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	running := &replica{address: inner.Addr().String()}
	running.active.Store(true)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		running.arrived.Add(1)
		handler(w, r)
	})}
	go func() {
		_ = server.Serve(Listen(inner, func() (string, bool) { return secret, running.active.Load() }, func() func() { return func() {} }))
	}()
	t.Cleanup(func() { _ = server.Close() })
	return running
}

// standby is a server that passes everything on. read counts what it has read of request bodies.
func standby(t *testing.T, leadership *row, wait time.Duration) (url string, read *atomic.Int64) {
	t.Helper()
	return draining(t, leadership, wait, 300*time.Millisecond)
}

// draining is a standby that gives the replica of an earlier epoch drain to answer.
func draining(t *testing.T, leadership *row, wait, drain time.Duration) (url string, read *atomic.Int64) {
	t.Helper()
	forwarder, err := NewForwarder(&Options{Active: leadership.read, Wait: wait, Retry: 5 * time.Millisecond, Watch: 10 * time.Millisecond, Drain: drain})
	if err != nil {
		t.Fatal(err)
	}
	read = &atomic.Int64{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = &counted{ReadCloser: r.Body, read: read}
		forwarder.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server.URL, read
}

type counted struct {
	io.ReadCloser
	read *atomic.Int64
}

func (c *counted) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.read.Add(int64(n))
	return n, err
}

type result struct {
	status int
	header http.Header
	body   string
}

func post(t *testing.T, url, body string) <-chan result {
	t.Helper()
	done := make(chan result, 1)
	go func() {
		response, err := http.Post(url, "application/json", strings.NewReader(body))
		if err != nil {
			done <- result{body: err.Error()}
			return
		}
		defer func() { _ = response.Body.Close() }()
		raw, _ := io.ReadAll(response.Body)
		done <- result{response.StatusCode, response.Header, string(raw)}
	}()
	return done
}

func await(t *testing.T, done <-chan result) result {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(10 * time.Second):
		t.Fatal("no answer")
		return result{}
	}
}

func refused(t *testing.T, got result) {
	t.Helper()
	if got.status != http.StatusServiceUnavailable || got.header.Get("Retry-After") != "5" || !strings.Contains(got.body, "api_error") {
		t.Errorf("want a retryable 503, got %d %q %s", got.status, got.header.Get("Retry-After"), got.body)
	}
}

// A request and its answer pass as they are: nothing is added, taken or compressed.
func TestPeerPassesARequestUnchanged(t *testing.T) {
	var seen *http.Request
	var sent []byte
	active := startReplica(t, "s", func(w http.ResponseWriter, r *http.Request) {
		seen = r.Clone(context.Background())
		sent, _ = io.ReadAll(r.Body)
		w.Header().Set("X-Answer", "yes")
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, "answer")
	})
	url, _ := standby(t, &row{holder: Holder{Epoch: 1, Address: active.address, Secret: "s"}}, time.Second)
	request, _ := http.NewRequest(http.MethodPut, url+"/a%2Fb?x=1;y=%zz", strings.NewReader("body"))
	request.Host = "public.example"
	request.Header.Set("Authorization", "Bearer key")
	request.Header.Set("X-Forwarded-For", "192.0.2.1")
	request.Header.Set("X-Forwarded-Proto", "https")
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusTeapot || response.Header.Get("X-Answer") != "yes" || string(raw) != "answer" {
		t.Errorf("answer: %d %v %s", response.StatusCode, response.Header, raw)
	}
	if seen.Method != http.MethodPut || seen.RequestURI != "/a%2Fb?x=1;y=%zz" || seen.Host != "public.example" || string(sent) != "body" {
		t.Errorf("request: %s %s %s %q", seen.Method, seen.RequestURI, seen.Host, sent)
	}
	for name, want := range map[string]string{"Authorization": "Bearer key", "X-Forwarded-For": "192.0.2.1", "X-Forwarded-Proto": "https",
		"X-Forwarded-Host": "", "Accept-Encoding": ""} {
		if got := seen.Header.Get(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

// A listener that does not know the secret gets the 32 random bytes of each try and nothing else.
func TestPeerSendsNothingWithoutTheHandshake(t *testing.T) {
	for name, reply := range map[string]func(net.Conn){
		"a wrong answer": func(conn net.Conn) { _, _ = conn.Write(bytes.Repeat([]byte{1}, 32)) },
		"an HTTP server": func(conn net.Conn) {
			_, _ = io.WriteString(conn, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
		},
		"a closed one": func(net.Conn) {},
	} {
		t.Run(name, func(t *testing.T) {
			foreign, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = foreign.Close() })
			var mutex sync.Mutex
			var received []int
			go func() {
				for {
					conn, err := foreign.Accept()
					if err != nil {
						return
					}
					go func() {
						challenge := make([]byte, 32)
						_, _ = io.ReadFull(conn, challenge)
						reply(conn)
						_ = conn.(*net.TCPConn).CloseWrite()
						more, _ := io.ReadAll(conn)
						mutex.Lock()
						received = append(received, len(more))
						mutex.Unlock()
						_ = conn.Close()
					}()
				}
			}()
			url, read := standby(t, &row{holder: Holder{Epoch: 1, Address: foreign.Addr().String(), Secret: "s"}}, 100*time.Millisecond)
			refused(t, await(t, post(t, url+"/v1/messages", "secret prompt")))
			mutex.Lock()
			defer mutex.Unlock()
			if len(received) == 0 {
				t.Fatal("never tried")
			}
			for _, more := range received {
				if more != 0 {
					t.Errorf("%d bytes after the challenge", more)
				}
			}
			if read.Load() != 0 {
				t.Errorf("the body was read: %d bytes", read.Load())
			}
		})
	}
}

// A replica that is not active closes; the request is held, its body unread, until the row names one
// that answers, and arrives there once.
func TestPeerHoldsUntilOneIsActive(t *testing.T) {
	echo := func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(w, r.Body) }
	old, next := startReplica(t, "old", echo), startReplica(t, "new", echo)
	old.active.Store(false)  // handed over
	next.active.Store(false) // loading
	leadership := &row{holder: Holder{Epoch: 1, Address: old.address, Secret: "old"}}
	url, read := standby(t, leadership, 5*time.Second)
	done := post(t, url, "held")
	time.Sleep(50 * time.Millisecond)
	leadership.set(Holder{Epoch: 2, Address: next.address, Secret: "new"})
	time.Sleep(50 * time.Millisecond)
	select {
	case got := <-done:
		t.Fatalf("answered while nobody was active: %d %s", got.status, got.body)
	default:
	}
	if read.Load() != 0 {
		t.Errorf("the body was read while held: %d bytes", read.Load())
	}
	next.active.Store(true)
	if got := await(t, done); got.status != http.StatusOK || got.body != "held" {
		t.Fatalf("%d %s", got.status, got.body)
	}
	if old.arrived.Load() != 0 || next.arrived.Load() != 1 {
		t.Errorf("arrived: old %d, new %d", old.arrived.Load(), next.arrived.Load())
	}
}

func TestPeerGivesUpAfterTheWait(t *testing.T) {
	for name, leadership := range map[string]*row{
		"nobody":          {},
		"no database":     {err: io.ErrUnexpectedEOF},
		"nothing listens": {holder: Holder{Epoch: 1, Address: "127.0.0.1:1", Secret: "s"}},
	} {
		t.Run(name, func(t *testing.T) {
			url, _ := standby(t, leadership, 50*time.Millisecond)
			refused(t, await(t, post(t, url+"/v1/messages", "x")))
		})
	}
	url, _ := standby(t, &row{}, 10*time.Millisecond)
	if got := await(t, post(t, url+"/backend-api/codex/responses", "x")); !strings.Contains(got.body, `"code":"busy"`) {
		t.Errorf("codex: %s", got.body)
	}
}

// A peer that took the request and then stands still, or cuts the connection, is not asked twice.
func TestPeerSendsOnce(t *testing.T) {
	t.Run("stopped after the handshake, the epoch changes", func(t *testing.T) {
		stopped := make(chan struct{})
		active := startReplica(t, "s", func(http.ResponseWriter, *http.Request) { <-stopped })
		leadership := &row{holder: Holder{Epoch: 1, Address: active.address, Secret: "s"}}
		url, _ := standby(t, leadership, 5*time.Second)
		t.Cleanup(func() { close(stopped) }) // runs first: closing the standby waits for its request
		done := post(t, url, "x")
		time.Sleep(50 * time.Millisecond)
		select {
		case got := <-done:
			t.Fatalf("given up in the same epoch: %d %s", got.status, got.body)
		default:
		}
		leadership.set(Holder{Epoch: 2, Address: active.address, Secret: "s"})
		refused(t, await(t, done))
		if got := active.arrived.Load(); got != 1 {
			t.Errorf("arrived %d times", got)
		}
	})
	t.Run("cut after the request arrived", func(t *testing.T) {
		active := startReplica(t, "s", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		})
		url, _ := standby(t, &row{holder: Holder{Epoch: 1, Address: active.address, Secret: "s"}}, time.Second)
		refused(t, await(t, post(t, url, "x")))
		time.Sleep(50 * time.Millisecond)
		if got := active.arrived.Load(); got != 1 {
			t.Errorf("arrived %d times", got)
		}
	})
}

// Once the headers are there a new epoch cuts nothing: the stream goes on.
func TestPeerStreamOutlivesItsEpoch(t *testing.T) {
	more := make(chan struct{})
	active := startReplica(t, "s", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "first\n")
		_ = http.NewResponseController(w).Flush()
		<-more
		_, _ = io.WriteString(w, "second\n")
	})
	leadership := &row{holder: Holder{Epoch: 1, Address: active.address, Secret: "s"}}
	url, _ := standby(t, leadership, time.Second)
	response, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	lines := bufio.NewReader(response.Body)
	if line, err := lines.ReadString('\n'); line != "first\n" {
		t.Fatalf("%q %v", line, err)
	}
	leadership.set(Holder{Epoch: 2})
	time.Sleep(50 * time.Millisecond)
	close(more)
	if line, err := lines.ReadString('\n'); line != "second\n" {
		t.Fatalf("%q %v", line, err)
	}
}

func TestPeerPassesAnUpgrade(t *testing.T) {
	active := startReplica(t, "s", func(w http.ResponseWriter, r *http.Request) {
		conn, buffered, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: echo\r\nConnection: Upgrade\r\n\r\n")
		line, _ := buffered.ReadString('\n')
		_, _ = io.WriteString(conn, line)
	})
	url, _ := standby(t, &row{holder: Holder{Epoch: 1, Address: active.address, Secret: "s"}}, time.Second)
	conn, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil || response.StatusCode != http.StatusSwitchingProtocols {
		t.Fatal(response, err)
	}
	_, _ = io.WriteString(conn, "hello\n")
	if line, err := reader.ReadString('\n'); line != "hello\n" {
		t.Fatalf("%q %v", line, err)
	}
}

// A client of the peer port that says nothing holds up nobody, and one without the secret's answer
// never reaches the handler.
func TestPeerListenerWaitsForNobody(t *testing.T) {
	active := startReplica(t, "s", func(w http.ResponseWriter, _ *http.Request) {})
	silent, err := net.Dial("tcp", active.address)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	url, _ := standby(t, &row{holder: Holder{Epoch: 1, Address: active.address, Secret: "s"}}, time.Second)
	if got := await(t, post(t, url, "x")); got.status != http.StatusOK {
		t.Fatalf("%d %s", got.status, got.body)
	}
}

// A client that stops in the middle of its body holds the handler until the deadline set once the
// request is passed, and no longer than the epoch.
func TestPeerLetsAStalledBodyGo(t *testing.T) {
	for name, c := range map[string]struct {
		wait   time.Duration // the deadline of the body
		change bool          // another epoch begins, the old one's time having run out
	}{"the deadline": {wait: 100 * time.Millisecond}, "a new epoch": {wait: time.Minute, change: true}} {
		t.Run(name, func(t *testing.T) {
			arrived := make(chan struct{}, 1)
			active := startReplica(t, "s", func(_ http.ResponseWriter, r *http.Request) {
				arrived <- struct{}{}
				_, _ = io.ReadAll(r.Body)
			})
			leadership := &row{holder: Holder{Epoch: 1, Address: active.address, Secret: "s"}}
			forwarder, err := NewForwarder(&Options{Active: leadership.read, Retry: 5 * time.Millisecond, Watch: 10 * time.Millisecond,
				Drain: time.Minute, // of no use without a release
				Passing: func(w http.ResponseWriter, _ *http.Request) {
					_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(c.wait))
				}})
			if err != nil {
				t.Fatal(err)
			}
			ended := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(ended)
				forwarder.ServeHTTP(w, r)
			}))
			conn, err := net.Dial("tcp", strings.TrimPrefix(server.URL, "http://"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(server.Close)
			t.Cleanup(func() { _ = conn.Close() }) // first: Close waits for the handler
			if _, err := io.WriteString(conn, "POST /v1/x HTTP/1.1\r\nHost: x\r\nContent-Length: 100000\r\n\r\n{"); err != nil {
				t.Fatal(err)
			}
			<-arrived
			if c.change {
				leadership.set(Holder{Epoch: 2, Address: active.address, Secret: "s"})
			}
			select {
			case <-ended:
			case <-time.After(10 * time.Second):
				t.Fatal("the handler does not end")
			}
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			_ = response.Body.Close()
			if response.StatusCode != http.StatusServiceUnavailable {
				t.Errorf("answered %d", response.StatusCode)
			}
		})
	}
}

// A replica that handed over finishes what it took: its answer is awaited after the change.
func TestPeerAwaitsTheAnswerOfAReplicaThatHandedOver(t *testing.T) {
	answer := make(chan struct{})
	active := startReplica(t, "s", func(w http.ResponseWriter, _ *http.Request) {
		<-answer
		_, _ = io.WriteString(w, "finished")
	})
	leadership := &row{holder: Holder{Epoch: 1, Address: active.address, Secret: "s"}}
	url, _ := draining(t, leadership, 5*time.Second, time.Minute)
	done := post(t, url, "x")
	for active.arrived.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	leadership.set(Holder{Epoch: 2, Released: 1})
	time.Sleep(100 * time.Millisecond) // the watch reads the new epoch several times
	close(answer)
	if got := await(t, done); got.status != http.StatusOK || got.body != "finished" {
		t.Errorf("got %d %s", got.status, got.body)
	}
}

// One that is killed closes its connections: that is refused at once, not after the drain.
func TestPeerRefusesAtOnceWhenTheOldOneIsGone(t *testing.T) {
	kill := make(chan struct{})
	active := startReplica(t, "s", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-kill
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = conn.Close()
		}
	})
	leadership := &row{holder: Holder{Epoch: 1, Address: active.address, Secret: "s"}}
	url, _ := draining(t, leadership, 5*time.Second, time.Minute)
	done := post(t, url, "x")
	for active.arrived.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	leadership.set(Holder{Epoch: 2, Released: 1})
	time.Sleep(50 * time.Millisecond)
	close(kill)
	refused(t, await(t, done))
}

// One that handed over and says nothing is given up once its drain's time is over.
func TestPeerGivesUpASilentReplicaAfterItsDrain(t *testing.T) {
	stopped := make(chan struct{})
	active := startReplica(t, "s", func(http.ResponseWriter, *http.Request) { <-stopped })
	leadership := &row{holder: Holder{Epoch: 1, Address: active.address, Secret: "s"}}
	url, _ := draining(t, leadership, 5*time.Second, 300*time.Millisecond)
	t.Cleanup(func() { close(stopped) }) // runs first: closing the standby waits for its request
	done := post(t, url, "x")
	for active.arrived.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	changed := time.Now()
	leadership.set(Holder{Epoch: 2, Released: 1})
	refused(t, await(t, done))
	if took := time.Since(changed); took < 300*time.Millisecond {
		t.Errorf("given up %s after the change, before the drain's time", took)
	}
}

// Two handovers between two looks of the watch: released names the later epoch, and nobody can tell
// whether the request's own was handed over too, so its answer is awaited. A release from before the
// request's epoch says it was not.
func TestPeerReadsAReleaseThatMayHideItsOwn(t *testing.T) {
	for name, c := range map[string]struct {
		epoch, released int64
		awaited         bool
	}{"a later epoch was handed over": {epoch: 1, released: 2, awaited: true}, "only an earlier one was": {epoch: 2, released: 1}} {
		t.Run(name, func(t *testing.T) {
			answer := make(chan struct{})
			active := startReplica(t, "s", func(w http.ResponseWriter, _ *http.Request) {
				<-answer
				_, _ = io.WriteString(w, "finished")
			})
			leadership := &row{holder: Holder{Epoch: c.epoch, Address: active.address, Secret: "s"}}
			url, _ := draining(t, leadership, 5*time.Second, time.Minute)
			release := sync.OnceFunc(func() { close(answer) })
			t.Cleanup(release) // runs first: closing the standby waits for its request
			done := post(t, url, "x")
			for active.arrived.Load() == 0 {
				time.Sleep(time.Millisecond)
			}
			leadership.set(Holder{Epoch: 3, Released: c.released})
			if !c.awaited {
				refused(t, await(t, done))
				return
			}
			time.Sleep(100 * time.Millisecond) // the watch reads the new epoch several times
			release()
			if got := await(t, done); got.status != http.StatusOK || got.body != "finished" {
				t.Errorf("got %d %s", got.status, got.body)
			}
		})
	}
}

// A claim that is over with nobody following: a replica that only lost the database still delivers what
// it took, so its answer is awaited for the drain's time, and then the request is given up.
func TestPeerAfterAClaimNobodyFollows(t *testing.T) {
	const drain = 300 * time.Millisecond
	for name, c := range map[string]struct {
		after    Holder // what the row says once the claim is over: the same epoch, nobody active
		answered bool   // the old one answers within the drain
		then     Holder // what comes while the answer is awaited
		atOnce   bool
	}{
		"run out, never answered":    {after: Holder{Epoch: 1}},
		"run out, answered in time":  {after: Holder{Epoch: 1}, answered: true},
		"released, never answered":   {after: Holder{Epoch: 1, Released: 1}},
		"released, answered in time": {after: Holder{Epoch: 1, Released: 1}, answered: true},
		"run out, another one wins":  {after: Holder{Epoch: 1}, then: Holder{Epoch: 2}, atOnce: true},
	} {
		t.Run(name, func(t *testing.T) {
			answer := make(chan struct{})
			release := sync.OnceFunc(func() { close(answer) })
			active := startReplica(t, "s", func(w http.ResponseWriter, _ *http.Request) {
				<-answer
				_, _ = io.WriteString(w, "finished")
			})
			leadership := &row{holder: Holder{Epoch: 1, Address: active.address, Secret: "s"}}
			wait := drain
			if c.atOnce {
				wait = time.Minute
			}
			url, _ := draining(t, leadership, 5*time.Second, wait)
			t.Cleanup(release) // runs first: closing the standby waits for its request
			done := post(t, url, "x")
			for active.arrived.Load() == 0 {
				time.Sleep(time.Millisecond)
			}
			over := time.Now()
			leadership.set(c.after)
			time.Sleep(100 * time.Millisecond) // the watch reads the row several times
			select {
			case got := <-done:
				t.Fatalf("given up at once: %d %s", got.status, got.body)
			default:
			}
			if c.answered {
				release()
				if got := await(t, done); got.status != http.StatusOK || got.body != "finished" {
					t.Errorf("got %d %s", got.status, got.body)
				}
				return
			}
			if c.then.Epoch != 0 {
				leadership.set(c.then)
			}
			refused(t, await(t, done))
			if took := time.Since(over); !c.atOnce && took < drain {
				t.Errorf("given up %s after the claim was over, before the drain's time", took)
			}
		})
	}
}
