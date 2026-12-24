// Command standin is what test/kind puts around vibemon serve on its cluster: the identity provider,
// the model provider, and the client that signs in, adds made-up accounts and sends requests without a pause. Everything it
// holds is made up. Never for production.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/mxcd/vibemon/internal/oidctest"
	"github.com/mxcd/vibemon/test/provider"
)

const usage = "usage: standin oidc|provider|key|load|get|dial [flags]"

const admin = "ada"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "standin:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	listen := flags.String("listen", ":8080", "oidc, provider: the address to listen on")
	issuer := flags.String("issuer", "", "oidc: the URL the issuer calls itself")
	server := flags.String("server", "", "key, load: vibemon's public URL")
	signInAt := flags.String("provider", "", "key: the model provider's URL")
	key := flags.String("key", "", "load: the API key to send with")
	every := flags.Duration("every", 200*time.Millisecond, "load: the time between two requests")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	switch args[0] {
	case "oidc":
		// vibemon takes an issuer only over https: the certificate of the run lies in the image.
		certificate, err := tls.LoadX509KeyPair("/tls.crt", "/tls.key")
		if err != nil {
			return err
		}
		listener, err := tls.Listen("tcp", *listen, &tls.Config{Certificates: []tls.Certificate{certificate}})
		if err != nil {
			return err
		}
		_, err = oidctest.StartAt(listener, *issuer, "vibemon",
			oidctest.User{Subject: admin, Email: admin + "@example.com", EmailVerified: true, Name: "Ada Lovelace"})
		if err != nil {
			return err
		}
		select {}
	case "provider":
		return http.ListenAndServe(*listen, provider.New())
	case "key":
		return setUp(*server, *signInAt)
	case "load":
		load(*server, *key, *every)
		return nil
	case "dial":
		// Whether a connection to the address is taken at all, whatever the port speaks.
		if flags.NArg() != 1 {
			return errors.New("usage: standin dial <host:port>")
		}
		connection, err := net.DialTimeout("tcp", flags.Arg(0), 3*time.Second)
		if err != nil {
			return err
		}
		return connection.Close()
	case "get":
		if flags.NArg() != 1 {
			return errors.New("usage: standin get <url>")
		}
		status, body, err := send(context.Background(), &http.Client{Timeout: 10 * time.Second}, http.MethodGet, flags.Arg(0), nil, nil)
		if err != nil {
			return err
		}
		fmt.Print(string(body))
		if status != http.StatusOK {
			return fmt.Errorf("status %d", status)
		}
		return nil
	}
	return errors.New(usage)
}

func send(ctx context.Context, client *http.Client, method, address string, header http.Header, body []byte) (int, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	for name, values := range header {
		request.Header[name] = values
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(response.Body)
	return response.StatusCode, answer, err
}

// signIn goes through the dashboard's sign-in as a browser does: to the issuer's page, one user chosen,
// back with a code.
func signIn(server string) (*http.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Jar: jar, Timeout: 30 * time.Second}
	response, err := client.Get(server + "/auth/login?return_to=/api/v1/me")
	if err != nil {
		return nil, err
	}
	_ = response.Body.Close()
	authorize := response.Request.URL
	form := url.Values{"subject": {admin}}
	for _, name := range []string{"redirect_uri", "state", "nonce"} {
		form.Set(name, authorize.Query().Get(name))
	}
	authorize.RawQuery = ""
	response, err = client.PostForm(authorize.String(), form)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(body), `"email"`) {
		return nil, errors.Join(err, fmt.Errorf("sign-in: %d %s", response.StatusCode, body))
	}
	return client, nil
}

// setUp adds the made-up accounts as an admin and prints a new API key with the inference scope.
func setUp(server, provider string) error {
	client, err := signIn(server)
	if err != nil {
		return err
	}
	post := func(path string, body, answer any) error {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		header := http.Header{"Content-Type": {"application/json"}, "Origin": {server},
			"Idempotency-Key": {uuid.NewString()}}
		status, got, err := send(context.Background(), client, http.MethodPost, server+path, header, raw)
		if err != nil {
			return err
		}
		if status != http.StatusCreated {
			return fmt.Errorf("POST %s: %d %s", path, status, got)
		}
		if answer == nil {
			return nil
		}
		return json.Unmarshal(got, answer)
	}
	// The provider's own word on who signs in: a login it can tell apart and renew.
	status, login, err := send(context.Background(), client, http.MethodPost, provider+"/test/signin?name=login", nil, nil)
	if err != nil || status != http.StatusOK {
		return errors.Join(err, fmt.Errorf("sign-in at the provider: %d %s", status, login))
	}
	for _, account := range []map[string]any{
		{"kind": "claude", "method": "key", "name": "made-up-key", "credential": "sk-ant-api03-made-up-kind"},
		{"kind": "claude", "method": "login", "credential": string(login)},
	} {
		if err := post("/api/v1/accounts", account, nil); err != nil {
			return err
		}
	}
	var created struct {
		Secret string `json:"secret"`
	}
	if err := post("/api/v1/keys", map[string]any{"name": "kind", "scopes": []string{"inference"}}, &created); err != nil {
		return err
	}
	fmt.Println(created.Secret)
	return nil
}

type portKey struct{}

// dialNotingPort dials and writes the connection's source port to the *atomic.Int32 in ctx, also when
// nothing answers: the error of a failed dial does not name it. The kernel still chooses the port.
func dialNotingPort(ctx context.Context, network, address string) (net.Conn, error) {
	socket := -1
	dialer := net.Dialer{Timeout: 3 * time.Second, Control: func(_, _ string, raw syscall.RawConn) error {
		// A second handle on the socket: the dialer closes its own when the dial fails.
		return raw.Control(func(fd uintptr) { socket, _ = syscall.Dup(int(fd)) })
	}}
	conn, err := dialer.DialContext(ctx, network, address)
	if socket >= 0 {
		defer func() { _ = syscall.Close(socket) }()
		local, nameErr := syscall.Getsockname(socket)
		if port, ok := ctx.Value(portKey{}).(*atomic.Int32); ok && nameErr == nil {
			switch local := local.(type) {
			case *syscall.SockaddrInet4:
				port.Store(int32(local.Port))
			case *syscall.SockaddrInet6:
				port.Store(int32(local.Port))
			}
		}
	}
	return conn, err
}

// load starts a request each every, whether the earlier ones are answered or not, every third one to a
// provider that takes 2 s until its first byte, as a model may before it answers. It writes a line for
// each as it ends: when it began (ms), how long it took (ms), the status (0: no answer), its source port,
// and, unless the status is 200, why: the error or the first 200 characters of the answer. Each request
// has an X-Test-Id of its own, also against those of a load before it, so that the provider can tell a
// request it got twice.
func load(server, key string, every time.Duration) {
	// A connection to a pod whose node is gone is never answered: give it up as a client behind an ingress
	// would, or such requests fill the bound below and nothing new is sent.
	client := &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true, DialContext: dialNotingPort,
	}}
	header := http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer " + key},
		"Anthropic-Version": {"2023-06-01"}}
	body := []byte(`{"model":"claude-sonnet-4-5","max_tokens":16,"messages":[{"role":"user","content":"hello"}]}`)
	slow := header.Clone()
	slow.Set("X-Test-Think", "2s")
	var open atomic.Int64
	started := time.Now().UnixNano()
	sent := 0
	for range time.Tick(every) {
		if open.Load() >= 14 {
			continue // below the bound per user (userInflight 16): held requests must not turn into 429s
		}
		open.Add(1)
		sent++
		own := header.Clone()
		if sent%3 == 0 {
			own = slow.Clone()
		}
		own.Set("X-Test-Id", fmt.Sprintf("load-%d-%d", started, sent))
		go func() {
			defer open.Add(-1)
			began := time.Now()
			var port atomic.Int32
			status, answer, err := send(context.WithValue(context.Background(), portKey{}, &port),
				client, http.MethodPost, server+"/v1/messages", own, body)
			why := ""
			switch {
			case err != nil:
				status, why = 0, " "+err.Error()
			case status != http.StatusOK:
				why = fmt.Sprintf(" %.200s", strings.Join(strings.Fields(string(answer)), " "))
			}
			fmt.Printf("request %d %d %d port=%d%s\n",
				began.UnixMilli(), time.Since(began).Milliseconds(), status, port.Load(), why)
		}()
	}
}
