package peer

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultWait  = 20 * time.Second
	defaultRetry = 200 * time.Millisecond
	defaultWatch = time.Second
	// retryAfterSeconds is what a client is told when no active replica took its request.
	retryAfterSeconds = 5
)

// forwardedHeaders are what httputil.ReverseProxy takes off a request before it rewrites it.
var forwardedHeaders = []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"}

// Holder is the active replica as the leadership row names it. An empty Address: nobody.
type Holder struct {
	Epoch   int64
	Address string // host and port of its peer port
	Secret  string
	// Released is the last epoch that was handed over by its holder.
	Released int64
}

// Options are a Forwarder's; Active is required.
type Options struct {
	// Active reads who is active. It is asked again for each try and while an answer is awaited.
	Active func(context.Context) (Holder, error)
	// Unavailable writes the refusal when no active replica answered; Retry-After is set already.
	// Nil: a 503 in the shape the harness of the path reads, for Claude Code an api_error.
	Unavailable http.HandlerFunc
	// Held, when set, is told how long a request waited until a peer answered the handshake.
	Held func(time.Duration)
	// Passing, when set, is called once a peer answered the handshake, before the request is sent:
	// from here on its body is read, so here its deadline is set.
	Passing func(http.ResponseWriter, *http.Request)

	Wait  time.Duration // how long a request is held for a peer in all; 0: 20 s
	Retry time.Duration // pause between two tries; 0: 200 ms
	Watch time.Duration // how often the epoch is read while an answer is awaited; 0: 1 s
	// Drain is how long a replica may take to finish what it took once its claim is over: an answer's
	// headers are awaited that long; 0: not at all.
	Drain time.Duration
}

// Forwarder passes requests on to the active replica. It holds a request, its body unread, until a
// peer has proved itself, then sends it once. When another replica takes over without a release before
// the answer's headers have come it gives up, also in the middle of a body; after a release, and while
// nobody follows, the headers are awaited for Drain (a replica that is killed then, or whose node is
// lost, ends the connection before). After the headers there is no limit, as for any stream.
// WebSockets pass.
type Forwarder struct{ options Options }

// NewForwarder builds a Forwarder.
func NewForwarder(options *Options) (*Forwarder, error) {
	if options == nil || options.Active == nil {
		return nil, errors.New("peer: Options needs Active")
	}
	f := &Forwarder{options: *options}
	if f.options.Unavailable == nil {
		f.options.Unavailable = Refuse
	}
	if f.options.Wait == 0 {
		f.options.Wait = defaultWait
	}
	if f.options.Retry == 0 {
		f.options.Retry = defaultRetry
	}
	if f.options.Watch == 0 {
		f.options.Watch = defaultWatch
	}
	return f, nil
}

// The states of a passed request's answer: awaited, its headers there, or given up.
const (
	awaited int32 = iota
	answered
	abandoned
)

func (f *Forwarder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	conn, holder, err := f.reach(r.Context())
	if err != nil {
		f.refuse(w, r)
		return
	}
	defer func() { _ = conn.Close() }()
	if f.options.Held != nil {
		f.options.Held(time.Since(started))
	}
	if f.options.Passing != nil {
		f.options.Passing(w, r)
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// guards the writer against the watch once this handler returned
	var mutex sync.Mutex
	returned := false
	defer func() {
		mutex.Lock()
		defer mutex.Unlock()
		returned = true
	}()
	var state atomic.Int32
	heard := make(chan struct{})
	go f.watch(ctx, holder.Epoch, heard, func() {
		if !state.CompareAndSwap(awaited, abandoned) {
			return
		}
		cancel()
		// a read of the client's body that waits for more would hold the handler all the same
		mutex.Lock()
		defer mutex.Unlock()
		if !returned {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
		}
	})
	proxy := &httputil.ReverseProxy{
		Transport:     once(conn),
		FlushInterval: -1,
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL.Scheme, request.Out.URL.Host = "http", holder.Address
			request.Out.URL.RawQuery = request.In.URL.RawQuery
			request.Out.Host = request.In.Host
			for _, name := range forwardedHeaders {
				if values, sent := request.In.Header[name]; sent {
					request.Out.Header[name] = values
				}
			}
		},
		ModifyResponse: func(*http.Response) error {
			if !state.CompareAndSwap(awaited, answered) {
				return errors.New("peer: the epoch changed")
			}
			close(heard)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { f.refuse(w, r) },
	}
	proxy.ServeHTTP(w, r.WithContext(ctx))
}

// watch gives a request up once the claim it was sent under is over, which is when another epoch began
// or nobody is active. Another epoch without a release of the request's: at once. Else the answer's
// headers are awaited for Drain from the first look that showed the claim over: a replica that handed
// over, or only lost the database, still delivers what it took. A release of a later epoch counts too:
// when that one was handed over within one look, nobody can tell whether the request's own was. Waiting
// too long costs a held request some time, giving up too early costs an answer that is paid for.
func (f *Forwarder) watch(ctx context.Context, epoch int64, heard <-chan struct{}, giveUp func()) {
	ticker := time.NewTicker(f.options.Watch)
	defer ticker.Stop()
	var waited <-chan time.Time // runs while the claim is over
	for {
		select {
		case <-ctx.Done():
			return
		case <-heard:
			return
		case <-waited:
			giveUp()
			return
		case <-ticker.C:
		}
		reading, cancel := context.WithTimeout(ctx, defaultHandshake)
		holder, err := f.options.Active(reading)
		cancel()
		switch {
		case err != nil: // a failed read says nothing
		case holder.Epoch != epoch && holder.Released < epoch:
			giveUp()
			return
		case holder.Epoch == epoch && holder.Address != "":
			waited = nil
		case waited == nil:
			waited = time.After(f.options.Drain)
		}
	}
}

// reach is a connection to the active replica that has proved itself, tried for Wait at most.
func (f *Forwarder) reach(ctx context.Context) (net.Conn, Holder, error) {
	ctx, cancel := context.WithTimeout(ctx, f.options.Wait)
	defer cancel()
	for {
		reading, done := context.WithTimeout(ctx, defaultHandshake)
		holder, err := f.options.Active(reading)
		done()
		if err == nil && holder.Address != "" && holder.Secret != "" {
			conn, err := connect(ctx, holder)
			if err == nil {
				return conn, holder, nil
			}
		}
		select {
		case <-ctx.Done():
			return nil, Holder{}, ctx.Err()
		case <-time.After(f.options.Retry):
		}
	}
}

// connect dials the holder and checks its answer to a new challenge; nothing else is sent.
func connect(ctx context.Context, holder Holder) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, defaultHandshake)
	defer cancel()
	// A node that is lost sends nothing any more, not even a reset: the probes find that out.
	dialer := &net.Dialer{KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: 5 * time.Second, Count: 3}}
	conn, err := dialer.DialContext(ctx, "tcp", holder.Address)
	if err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	challenge, proof := make([]byte, challengeSize), make([]byte, sha256.Size)
	rand.Read(challenge)
	err = conn.SetDeadline(deadline)
	if err == nil {
		_, err = conn.Write(challenge)
	}
	if err == nil {
		_, err = io.ReadFull(conn, proof)
	}
	if err == nil && !hmac.Equal(proof, answer(holder.Secret, challenge)) {
		err = errors.New("peer: the answer to the handshake is wrong")
	}
	if err == nil {
		err = conn.SetDeadline(time.Time{})
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// once is a transport that has this one connection and never another, so a request is never sent a
// second time. It neither asks for compression nor undoes it: the answer passes as it comes.
func once(conn net.Conn) *http.Transport {
	var taken atomic.Bool
	return &http.Transport{
		DisableKeepAlives:  true,
		DisableCompression: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			if taken.Swap(true) {
				return nil, errors.New("peer: the connection of this request is used")
			}
			return conn, nil
		},
	}
}

// refuse writes the refusal, also when the request's context ended: a read of its body that ran out
// of time ends it too, and the client that is still there must not take silence for an answer.
func (f *Forwarder) refuse(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds))
	f.options.Unavailable(w, r)
}

// Refuse answers a request no active replica takes: a 503 to try again, in the shape the harness of
// the path reads (codex and Claude Code read errors of different shapes).
func Refuse(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds))
	const message = "vibemon: no active replica: try again"
	body := map[string]any{"type": "error", "error": map[string]string{"type": "api_error", "message": message}}
	if strings.HasPrefix(r.URL.EscapedPath(), "/backend-api/codex/") {
		body = map[string]any{"error": map[string]string{"message": message, "code": "busy"}}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(body)
}
