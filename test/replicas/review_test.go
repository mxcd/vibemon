package replicas_test

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/oidctest"
	"github.com/mxcd/vibemon/test/provider"
)

// A process that is stopped in the middle of adding an API key, and wakes after another one added a key
// of the same name for another person, changes nothing: owner and key are that person's.
func TestAWokenProcessTakesNoOneElsesKey(t *testing.T) {
	scenario(t)
	c := newCluster(t, 2, "")
	c.issuer.AddUser(oidctest.User{Subject: "bob", Email: "bob@example.com", EmailVerified: true, Name: "Bob"})
	bob := c.signInBrowser("bob")
	first := c.awaitActive(nil)
	held := first.proxy.holdBefore("DeleteSharesOfAccount")
	add := func(browser *http.Client, owner string) int {
		request, _ := http.NewRequest(http.MethodPost, c.front.URL+"/api/v1/accounts",
			strings.NewReader(`{"kind":"claude","method":"key","name":"x","credential":"sk-ant-api03-made-up-`+owner+`"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", "7b0c2f0e-0000-4000-8000-00000000000"+map[string]string{"ada": "1", "bob": "2"}[owner])
		request.Header.Set("Origin", c.front.URL)
		response, err := browser.Do(request)
		if err != nil {
			return 0
		}
		_ = response.Body.Close()
		return response.StatusCode
	}
	c.provider.KeepSecret("sk-ant-api03-made-up-ada")
	c.provider.KeepSecret("sk-ant-api03-made-up-bob")
	adas := make(chan int, 1)
	go func() { adas <- add(c.browser, "ada") }()
	await(t, held)
	first.signal(syscall.SIGSTOP)
	c.awaitActive(first)
	if status := add(bob, "bob"); status != http.StatusCreated {
		t.Fatalf("the second person adds the key: %d", status)
	}
	held.Release()
	first.signal(syscall.SIGCONT)
	if status := <-adas; status == http.StatusCreated {
		t.Errorf("the woken process answers the first person's add with %d", status)
	}
	eventually(t, "the woken process has ended", first.ended)
	if n := c.count(`SELECT count(*) FROM account_owners o JOIN users u ON u.id = o.user_id WHERE o.account_key = 'key:x' AND u.email = 'bob@example.com'`); n != 1 {
		t.Error("the key is not the second person's any more")
	}
	var created struct {
		Secret string `json:"secret"`
	}
	c.call(bob, "", http.MethodPost, "/api/v1/keys", map[string]any{"name": "bob", "scopes": []string{"inference"}}, http.StatusCreated, &created)
	c.provider.KeepSecret(created.Secret)
	if got := c.send("bob", created.Secret, ""); got.status != http.StatusOK || got.account != "key:bob" {
		t.Errorf("a request of the second person: %d by %q (%s), want their own key", got.status, got.account, got.body)
	}
}

// A token endpoint that answers 307 gets the grant once; the address it names gets nothing.
func TestARefreshFollowsNoRedirect(t *testing.T) {
	scenario(t)
	c := newCluster(t, 2, "", "a", "b")
	c.order("a", "b")
	c.answers("run", "a")
	var elsewhere atomic.Int32
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { elsewhere.Add(1) }))
	defer second.Close()
	c.provider.Redirect("a", second.URL)
	c.provider.Revoke("a")
	c.send("run", "", "")
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("the second address received %d requests", n)
	}
	if n := c.provider.Refreshes("a"); n != 1 {
		t.Errorf("the grant arrived %d times, want once", n)
	}
}

// A refresh that is answered 429 while the database is cut off leaves an attempt to close. The process
// that stepped down does not end before it is closed, and the login can be refreshed afterwards.
func TestAThrottledRefreshWithoutADatabaseIsClosedBeforeTheProcessEnds(t *testing.T) {
	scenario(t)
	drain := 10 * time.Second // the process would end this long after it stepped down
	c := newCluster(t, 2, `{"drainSeconds":10,"keyRuns":100000}`, "a")
	holder := c.awaitActive(nil)
	c.answers("run", "a")
	held := c.provider.Hold(provider.Accepted, "a")
	c.provider.Throttle("a")
	c.provider.Revoke("a")
	victim := make(chan reply, 1)
	go func() { victim <- c.send("run", "", "") }()
	await(t, held)
	holder.proxy.cut()
	held.Release()
	<-victim
	c.awaitActive(holder)
	// Longer than the drain and than the 60 s an exit may wait for usage that is not written, which the
	// cut database keeps open too.
	if within(drain+80*time.Second, holder.ended) {
		t.Error("the process ended while its attempt is open")
	}
	holder.proxy.restore()
	if !within(30*time.Second, func() bool { return c.count(`SELECT count(*) FROM logins WHERE attempt IS NOT NULL`) == 0 }) {
		t.Fatal("the attempt stays open: the login can never be refreshed again")
	}
	// The wait after the throttle may still run.
	if !within(150*time.Second, func() bool { return c.send(fmt.Sprintf("later-%d", time.Now().UnixNano()), "", "").account == "a" }) {
		t.Error("no other process refreshes the login")
	}
}

// polls is how many usage polls the provider received from the replica.
func polls(r *replica) (n int) {
	for _, path := range r.calls() {
		if path == "/claude/usage" {
			n++
		}
	}
	return n
}

// A process stopped in the middle of a poll, and woken after another one is active, calls the provider
// no more. It does not prove the check before a send by itself (the unit test does): it shows that the
// whole holds together.
func TestAWokenProcessPollsNoMore(t *testing.T) {
	scenario(t)
	c := newCluster(t, 3, "", "a", "b")
	first := c.awaitActive(nil)
	held := c.provider.Hold(provider.Usage, "")
	first.signal(syscall.SIGTERM) // the next one polls every account as it starts
	second := c.awaitActive(first)
	await(t, held)
	second.signal(syscall.SIGSTOP)
	c.awaitActive(second)
	before := len(second.calls())
	if n := polls(second); n != 1 {
		t.Fatalf("stopped after %d polls, want in the first of two", n)
	}
	held.Release()
	second.signal(syscall.SIGCONT)
	eventually(t, "the woken process has ended", second.ended)
	if after := second.calls(); len(after) != before {
		t.Errorf("after it woke, the provider received %v from it", after[before:])
	}
}

// The same between the model list and the test prompt that starts a ChatGPT login's weekly window.
func TestAWokenProcessSendsNoTestPrompt(t *testing.T) {
	scenario(t)
	c := newCluster(t, 2, "")
	first := c.awaitActive(nil)
	held := c.provider.Hold(provider.Models, "")
	c.api(http.MethodPost, "/api/v1/accounts", map[string]any{"kind": "codex", "method": "login",
		"credential": c.provider.SignInCodex("c"), "email": "c@example.com"}, http.StatusCreated, nil)
	// The spread looks once a minute.
	select {
	case <-held.Reached():
	case <-time.After(90 * time.Second):
		t.Fatal("no model list is asked for")
	}
	first.signal(syscall.SIGSTOP)
	c.awaitActive(first)
	held.Release()
	first.signal(syscall.SIGCONT)
	eventually(t, "the woken process has ended", first.ended)
	if slices.Contains(first.calls(), "/backend-api/codex/responses") {
		t.Error("the woken process sent the test prompt")
	}
}

// Uploads that stop halfway, sent through a standby, give their slots back after bodySeconds.
func TestStalledUploadsLeaveAStandbyItsSlots(t *testing.T) {
	scenario(t)
	c := newCluster(t, 2, `{"drainSeconds":20,"maxInflight":2,"bodySeconds":3}`, "a")
	active := c.awaitActive(nil)
	standby := c.all()[1]
	if standby == active {
		standby = c.all()[0]
	}
	through := func() (int, error) {
		request, _ := http.NewRequest(http.MethodPost, "http://"+standby.public+"/v1/messages",
			strings.NewReader(`{"model":"claude-sonnet-5-5","messages":[]}`))
		request.Header.Set("Authorization", "Bearer "+c.key)
		request.Header.Set("Content-Type", "application/json")
		response, err := (&http.Client{Timeout: 10 * time.Second, Transport: direct}).Do(request)
		if err != nil {
			return 0, err
		}
		_ = response.Body.Close()
		return response.StatusCode, nil
	}
	if status, err := through(); status != http.StatusOK {
		t.Fatalf("a request through the standby: %d %v", status, err)
	}
	var stalled []net.Conn
	for range 4 { // twice as many as there are slots
		conn, err := net.Dial("tcp", standby.public)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_, _ = fmt.Fprintf(conn, "POST /v1/messages HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{\"model\":", c.key)
		stalled = append(stalled, conn)
	}
	// The admitted ones are answered once their body is late. One that was refused for want of a slot
	// gets its answer only when its client goes on or goes: the server reads an unread body first.
	var answered atomic.Int32
	var reading sync.WaitGroup
	for _, conn := range stalled {
		reading.Go(func() {
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			if _, err := bufio.NewReader(conn).ReadString('\n'); err == nil {
				answered.Add(1)
			}
		})
	}
	reading.Wait()
	if n := answered.Load(); n < 2 {
		t.Errorf("%d stalled uploads were answered 10 s after they stopped, want those of both slots", n)
	}
	// With those four still open.
	if status, err := through(); status != http.StatusOK {
		t.Errorf("a request after the stalled uploads: %d %v", status, err)
	}
}

// A replica that cannot open the stored state is never ready and never active, also when the active one
// dies and it is the only other one: a healthy one that comes later takes over. It does not prove the
// check before an election by itself (the unit test does): it shows that the whole holds together.
func TestAReplicaWithoutTheKeyNeverTakesOver(t *testing.T) {
	scenario(t)
	c := newCluster(t, 1, "")
	first := c.awaitActive(nil)
	// A new first key: whoever is active seals everything with it, and the old replica cannot open it.
	keys := "VIBEMON_SEAL_KEYS=two:" + c.sealKeyOf("two") + ",one:" + c.sealKey
	second := c.start(keys)
	eventually(t, "the new standby is ready", second.ready)
	first.signal(syscall.SIGTERM)
	c.awaitActive(first)
	c.addAccount("a")
	without := c.start() // it has the old key only
	if within(5*time.Second, without.ready) {
		t.Error("a replica that cannot open the state is ready")
	}
	second.end()
	// Longer than the leadership of the dead one lasts.
	if within(15*time.Second, func() bool { return without.active() || without.ready() }) {
		t.Error("the replica without the key took over")
	}
	c.start(keys)
	c.gap(time.Now(), "run")
}

// A run that a replica cannot parse keeps it from being ready and from being active.
func TestAReplicaThatCannotParseARunIsNeverReady(t *testing.T) {
	scenario(t)
	c := newCluster(t, 1, "", "a")
	first := c.awaitActive(nil)
	c.answers("run", "a")
	if _, err := c.rows.Exec(context.Background(), `INSERT INTO runs (id, body) VALUES ('made-up', 'not a run')`); err != nil {
		t.Fatal(err)
	}
	late := c.start()
	if within(5*time.Second, late.ready) {
		t.Error("a replica that cannot parse a run is ready")
	}
	c.answers("run", "a")
	first.end()
	if within(15*time.Second, func() bool { return late.active() || late.ready() }) {
		t.Error("a replica that cannot parse a run took over")
	}
}

// The answer that would have told a standby that it is active is lost, and the connection stays open.
// Somebody is active again soon.
func TestALostWinDoesNotLeaveEveryoneStandingBy(t *testing.T) {
	scenario(t)
	c := newCluster(t, 2, "", "a")
	active := c.awaitActive(nil)
	standby := c.all()[1]
	if standby == active {
		standby = c.all()[0]
	}
	standby.proxy.loseTheWin()
	began := time.Now()
	active.end()
	eventually(t, "the database answered the win", standby.proxy.wasLost)
	// The lost win runs out after 10 s, then the next try is one.
	if !within(40*time.Second, func() bool { return c.send("run", "", "").status == http.StatusOK }) {
		t.Fatal("40 s after the active process died, nobody answers")
	}
	t.Logf("new requests answered again after %s", time.Since(began).Round(100*time.Millisecond))
}

// Two requests of one run, the second right after the first, then the process loses the database: the
// usage of both is counted once.
func TestUsageOfRequestsInARowIsCountedOnce(t *testing.T) {
	scenario(t)
	c := newCluster(t, 3, `{"drainSeconds":60}`, "a")
	_, token := c.mint("row")
	answers := 0
	for i := range 3 {
		if got := c.send("lease", token, ""); got.status != http.StatusOK {
			t.Fatalf("the first request: %+v", got)
		}
		name := fmt.Sprintf("second-%d", i)
		second := c.provider.HoldMessage(name)
		done := make(chan reply, 1)
		go func() { done <- c.send("lease", token, name) }()
		await(t, second)
		active := c.awaitActive(nil)
		active.proxy.cut()
		c.awaitActive(active)
		active.proxy.restore()
		second.Release()
		if got := <-done; got.status != http.StatusOK {
			t.Fatalf("the second request: %+v", got)
		}
		answers += 2
		eventually(t, "the old process has ended", active.ended)
		next := c.start()
		eventually(t, "the new standby is ready", next.ready)
	}
	var usage labelUsage
	complete := func() bool {
		c.withKey(http.MethodGet, "/api/v1/usage?label=row", nil, http.StatusOK, &usage)
		return usage.tokens("input") >= int64(10*answers)
	}
	if !within(45*time.Second, complete) || usage.tokens("input") != int64(10*answers) || usage.Unmetered != 0 {
		t.Errorf("usage of %d answers: %+v", answers, usage)
	}
}
