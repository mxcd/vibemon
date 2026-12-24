package main

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/oidctest"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

// replicaProcess marks a test binary started to be one replica: each is a process, as in a cluster.
// A test binary never reaches the keychain.
const replicaProcess = "VIBEMON_TEST_REPLICA"

func serveAsReplica() int {
	if err := runServe(nil); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	return 0
}

type output struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

type replicaUnderTest struct {
	public, ops string
	command     *exec.Cmd
	output      *output
	exited      chan error
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

// startReplica starts a replica with an environment made from nothing, and env on top, and a home of
// its own, which nothing has to write.
func startReplica(t *testing.T, databaseURL, issuer string, env ...string) *replicaUnderTest {
	t.Helper()
	r := &replicaUnderTest{public: freeAddress(t), ops: freeAddress(t), output: &output{}, exited: make(chan error, 1)}
	r.command = exec.Command(os.Args[0])
	r.command.Env = []string{
		replicaProcess + "=1", "HOME=" + t.TempDir(), "PATH=/usr/bin:/bin",
		"DATABASE_URL=" + databaseURL,
		"VIBEMON_SEAL_KEYS=one:" + base64.StdEncoding.EncodeToString([]byte("a made-up key of thirty-two byte")),
		"VIBEMON_POD_IP=127.0.0.1", "VIBEMON_PEER_LISTEN=127.0.0.1:0",
		"VIBEMON_LISTEN=" + r.public, "VIBEMON_OPS_LISTEN=" + r.ops,
		"VIBEMON_PUBLIC_URL=http://" + r.public, "VIBEMON_INSECURE_COOKIE=true",
		"VIBEMON_OIDC_ISSUER=" + issuer, "VIBEMON_OIDC_CLIENT_ID=vibemon", "VIBEMON_OIDC_CLIENT_SECRET=made-up",
		"VIBEMON_SESSION_KEY=" + base64.StdEncoding.EncodeToString([]byte("a made-up key of thirty-two byte")),
	}
	r.command.Env = append(r.command.Env, env...)
	r.command.Stdout, r.command.Stderr = r.output, r.output
	if err := r.command.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { r.exited <- r.command.Wait() }()
	t.Cleanup(func() {
		_ = r.command.Process.Kill()
		if t.Failed() {
			t.Logf("replica %s:\n%s", r.public, r.output)
		}
	})
	return r
}

// get answers the status and the body, 0 when nothing answers.
func get(url string) (int, string) {
	response, err := (&http.Client{Timeout: 30 * time.Second}).Get(url)
	if err != nil {
		return 0, ""
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(body)
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(60 * time.Second); !done(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never: %s", what)
		}
	}
}

func (r *replicaUnderTest) ready() bool {
	status, _ := get("http://" + r.ops + "/readyz")
	return status == http.StatusOK
}

func (r *replicaUnderTest) has(metric string) bool {
	_, text := get("http://" + r.ops + "/metrics")
	return strings.Contains(text, "\n"+metric+"\n")
}

func TestTwoReplicasServeAndHandOver(t *testing.T) {
	t.Parallel()
	issuer, err := oidctest.Start("vibemon", testUsers...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(issuer.Close)
	databaseURL := testdatabase.PostgresURL(t)
	first := startReplica(t, databaseURL, issuer.URL())
	eventually(t, "the first is active", func() bool { return first.has("vibemon_active 1") && first.ready() })
	second := startReplica(t, databaseURL, issuer.URL())
	eventually(t, "the second stands by, ready", func() bool { return second.ready() && second.has("vibemon_active 0") })

	// A request without a credential is refused by the proxy: the standby has it from the active one.
	ask := func(r *replicaUnderTest) int {
		status, _ := get("http://" + r.public + "/v1/messages")
		return status
	}
	if status := ask(second); status != http.StatusUnauthorized || !second.has("vibemon_forward_wait_seconds_count 1") {
		t.Fatalf("a request at the standby: %d", status)
	}

	if err := first.command.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the second is active", func() bool { return second.has("vibemon_active 1") })
	select {
	case err := <-first.exited:
		if err != nil {
			t.Errorf("the first ended with %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the first does not end")
	}
	if status := ask(second); status != http.StatusUnauthorized {
		t.Errorf("a request at the new active one: %d", status)
	}
}

// An upload to the dashboard's API that stops halfway holds its standby's slot for bodySeconds, not for
// as long as its sender likes: the slot is taken before anybody is asked who they are.
func TestAStalledUploadToTheAPIFreesTheStandbysSlot(t *testing.T) {
	t.Parallel()
	issuer, err := oidctest.Start("vibemon", testUsers...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(issuer.Close)
	databaseURL := testdatabase.PostgresURL(t)
	first := startReplica(t, databaseURL, issuer.URL())
	eventually(t, "the first is active", func() bool { return first.has("vibemon_active 1") && first.ready() })
	small := filepath.Join(t.TempDir(), "server.json")
	if err := os.WriteFile(small, []byte(`{"maxInflight":1,"bodySeconds":5}`), 0o600); err != nil {
		t.Fatal(err)
	}
	standby := startReplica(t, databaseURL, issuer.URL(), "VIBEMON_CONFIG="+small)
	eventually(t, "the second stands by, ready", func() bool { return standby.ready() && standby.has("vibemon_active 0") })

	stalled, err := net.Dial("tcp", standby.public)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stalled.Close() })
	if _, err := fmt.Fprintf(stalled, "POST /api/v1/keys HTTP/1.1\r\nHost: %s\r\nContent-Type: application/json\r\n"+
		"Content-Length: 1000\r\n\r\n{", standby.public); err != nil {
		t.Fatal(err)
	}
	status := func() int {
		status, _ := get("http://" + standby.public + "/v1/messages")
		return status
	}
	// Not asked before the upload is passed on: a request of its own would race it for the only slot.
	eventually(t, "the upload is passed on", func() bool { return standby.has("vibemon_forward_wait_seconds_count 1") })
	if got := status(); got != http.StatusServiceUnavailable {
		t.Fatalf("the upload holds no slot: %d", got)
	}
	began := time.Now()
	eventually(t, "the next request is passed on", func() bool { return status() == http.StatusUnauthorized })
	if took := time.Since(began); took > 20*time.Second {
		t.Errorf("the slot was free after %s", took)
	}
}
