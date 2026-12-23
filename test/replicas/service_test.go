package replicas_test

import (
	"fmt"
	"net/http"
	"syscall"
	"testing"
	"time"

	"github.com/mxcd/vibemon/test/provider"
)

// An outage of the database for every replica: nothing answers meanwhile, and afterwards one is active
// again and the stored login works, also the one whose new pair came while the database was away.
func TestOutageOfTheDatabase(t *testing.T) {
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("during a refresh %v", during), func(t *testing.T) {
			scenario(t)
			c := newCluster(t, 3, "", "a")
			c.answers("run", "a")
			var held *provider.Barrier
			victim := make(chan reply, 1)
			if during {
				held = c.provider.Hold(provider.Rotated, "a")
				c.provider.Revoke("a")
				go func() { victim <- c.send("run", "", "") }()
				await(t, held)
			}
			replicas := c.all()
			for _, r := range replicas {
				r.proxy.cut()
			}
			eventually(t, "nobody is active", func() bool { return c.activeOne(nil) == nil })
			if during {
				held.Release()
				<-victim
			}
			if got := c.send("run", "", ""); got.status == http.StatusOK {
				t.Errorf("answered without a database: %+v", got)
			}
			began := time.Now()
			for _, r := range replicas {
				r.proxy.restore()
			}
			// The replica that was active ends: a process is active once at most.
			t.Logf("new requests answered again %s after the database came back", c.gap(began, "run"))
			c.answers("run", "a")
			want := 0
			if during {
				want = 1
			}
			if n := c.provider.Refreshes("a"); n != want {
				t.Errorf("%d calls of the token endpoint, want %d", n, want)
			}
		})
	}
}

// labelUsage is what the API says of a label's usage.
type labelUsage struct {
	Final     bool  `json:"final"`
	Unmetered int64 `json:"unmetered"`
	Entries   []struct {
		Kind   string `json:"kind"`
		Tokens int64  `json:"tokens"`
	} `json:"entries"`
}

func (u labelUsage) tokens(kind string) (n int64) {
	for _, e := range u.Entries {
		if e.Kind == kind {
			n += e.Tokens
		}
	}
	return n
}

func (c *cluster) mint(label string) (id, token string) {
	c.t.Helper()
	var minted struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	// The routes of lease tokens take an API key, not the browser.
	c.withKey(http.MethodPost, "/api/v1/tokens", map[string]any{"label": label}, http.StatusCreated, &minted)
	c.provider.KeepSecret(minted.Token)
	return minted.ID, minted.Token
}

// Every answer is counted once, across handovers, a cut database and a woken process: those that ended
// before the change and the long one that ends after it.
func TestUsageAcrossChanges(t *testing.T) {
	scenario(t)
	c := newCluster(t, 4, `{"drainSeconds":60}`, "a")
	_, token := c.mint("job")
	answers := 0
	ask := func(n int) {
		t.Helper()
		for range n {
			if got := c.send("lease", token, ""); got.status != http.StatusOK {
				t.Fatalf("a request: %+v", got)
			}
			answers++
		}
	}
	for i, change := range []struct {
		name string
		do   func(active *replica) (undo func())
	}{
		{"a handover", func(r *replica) func() { r.signal(syscall.SIGTERM); return func() {} }},
		{"a woken process", func(r *replica) func() { r.signal(syscall.SIGSTOP); return func() { r.signal(syscall.SIGCONT) } }},
		{"a cut database", func(r *replica) func() { r.proxy.cut(); return r.proxy.restore }},
	} {
		ask(3)
		name := fmt.Sprintf("long-%d", i)
		long := c.provider.HoldMessage(name)
		done := make(chan reply, 1)
		go func() { done <- c.send("lease", token, name) }()
		await(t, long)
		active := c.awaitActive(nil)
		undo := change.do(active)
		c.awaitActive(active)
		ask(2)
		undo()
		long.Release()
		if got := <-done; got.status != http.StatusOK {
			t.Fatalf("the long answer over %s: %+v", change.name, got)
		}
		answers++
	}
	var usage labelUsage
	complete := func() bool {
		c.withKey(http.MethodGet, "/api/v1/usage?label=job", nil, http.StatusOK, &usage)
		return usage.tokens("input") >= int64(10*answers)
	}
	if !within(45*time.Second, complete) || usage.tokens("input") != int64(10*answers) || usage.tokens("output") != int64(5*answers) || usage.Unmetered != 0 {
		t.Errorf("usage of %d answers: %+v", answers, usage)
	}
}

// The streams that lie with processes that are no longer active hold no bound of the next one, and the
// active one gives a run no more than its bound.
func TestBoundsAcrossThreeProcesses(t *testing.T) {
	scenario(t)
	c := newCluster(t, 3, `{"drainSeconds":60,"runInflight":2,"userInflight":8}`, "a")
	var streams []*provider.Barrier
	done := make(chan reply, 4)
	stream := func() {
		t.Helper()
		name := fmt.Sprintf("stream-%d", len(streams))
		held := c.provider.HoldMessage(name)
		go func() { done <- c.send("bounded", "", name) }()
		await(t, held)
		streams = append(streams, held)
	}
	for range 2 {
		stream()
		active := c.awaitActive(nil)
		active.signal(syscall.SIGTERM)
		c.awaitActive(active)
	}
	// Two processes are retiring, each with one stream of the run; the third is active.
	c.answers("another run", "a")
	stream()
	stream()
	if got := c.send("bounded", "", ""); got.status != http.StatusTooManyRequests {
		t.Errorf("a third request of the run on the active process: %+v", got)
	}
	for _, held := range streams {
		held.Release()
	}
	for range streams {
		if got := <-done; got.status != http.StatusOK {
			t.Errorf("a stream: %+v", got)
		}
	}
	if !within(30*time.Second, func() bool { return c.send("bounded", "", "").status == http.StatusOK }) {
		t.Error("the run stays refused after its streams ended")
	}
}

// The active process is killed with a run's whole bound in open streams: the run is answered as soon as
// another process is active, not only when the dead one's requests expire.
func TestARunIsAnsweredAfterAKillWithItsBoundFull(t *testing.T) {
	scenario(t)
	c := newCluster(t, 2, `{"drainSeconds":60,"runInflight":2,"userInflight":2}`, "a")
	active := c.awaitActive(nil)
	done := make(chan reply, 2)
	var streams []*provider.Barrier
	for i := range 2 {
		name := fmt.Sprintf("killed-%d", i)
		held := c.provider.HoldMessage(name)
		go func() { done <- c.send("bounded", "", name) }()
		await(t, held)
		streams = append(streams, held)
	}
	if got := c.send("bounded", "", ""); got.status != http.StatusTooManyRequests {
		t.Errorf("a third request of the run: %+v", got)
	}
	active.end()
	c.awaitActive(active)
	if !within(10*time.Second, func() bool { return c.send("bounded", "", "").status == http.StatusOK }) {
		t.Error("10 s after another process is active, the run is still refused")
	}
	for _, held := range streams {
		held.Release()
		<-done
	}
}
