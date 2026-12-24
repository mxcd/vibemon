package replicas_test

import (
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A planned stop loses no request: two replicas answer a steady stream, one is told to stop, another
// takes its place, and so on, in turn the active one and the standby. VIBEMON_REPLICAS_STOPS sets how
// many stops each of the clusters makes.
func TestPlannedStopsLoseNoRequest(t *testing.T) {
	stops, err := strconv.Atoi(os.Getenv("VIBEMON_REPLICAS_STOPS"))
	if err != nil || stops < 1 {
		stops = 4
	}
	for n := range 4 {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			scenario(t)
			stopUnderLoad(t, stops)
		})
	}
}

// lost is a request that a stop cost its answer.
type lost struct {
	to            string // what the replica it was sent to was at the last stop
	status        int
	after, lasted time.Duration // after the last SIGTERM, to the answer
	slow          bool          // the provider takes 1 to 5 s to the headers
	seen          bool          // the provider got the request
	body          string
}

func stopUnderLoad(t *testing.T, stops int) {
	c := newCluster(t, 2, `{"drainSeconds":20,"runInflight":1000,"userInflight":1000,"maxInflight":1000,"keyRuns":100000,"runsPerAccount":0}`, "a", "b")

	var mu sync.Mutex
	targets := c.all() // the two the service sends to
	var stopped *replica
	var stoppedAs string
	var stoppedAt time.Time
	var losses []lost
	var answered atomic.Int64
	done := make(chan struct{})
	var sessions sync.WaitGroup
	client := &http.Client{Timeout: 45 * time.Second, Transport: direct}
	for worker := range 24 {
		sessions.Go(func() {
			slow := worker/2%2 == 0 // of both halves that start at either replica
			for n := 0; ; n++ {
				select {
				case <-done:
					return
				default:
				}
				mu.Lock()
				to := targets[(worker+n)%len(targets)]
				mu.Unlock()
				request, _ := http.NewRequest(http.MethodPost, "http://"+to.public+"/v1/messages",
					strings.NewReader(`{"model":"claude-sonnet-5-5","messages":[]}`))
				request.Header.Set("Authorization", "Bearer "+c.key)
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("X-Claude-Code-Session-Id", "stream-"+strconv.Itoa(worker))
				id := "stop-" + strconv.Itoa(worker) + "-" + strconv.Itoa(n)
				request.Header.Set("X-Test-Id", id)
				switch {
				case slow: // spread over 1 to 5 s to the headers
					request.Header.Set("X-Test-Think", (time.Second + time.Duration((worker*131+n*977)%4000)*time.Millisecond).String())
				case worker%4 == 3: // at once, for the moment between admission and send
					request.Header.Set("X-Test-Think", "0s")
				}
				sent := time.Now()
				response, err := client.Do(request)
				if err != nil {
					time.Sleep(20 * time.Millisecond) // it closed its listener, as after its linger
					continue
				}
				body, _ := io.ReadAll(response.Body)
				_ = response.Body.Close()
				answered.Add(1)
				if response.StatusCode == http.StatusOK {
					continue
				}
				mu.Lock()
				role := "the other one"
				if to == stopped {
					role = "the stopped " + stoppedAs
				}
				losses = append(losses, lost{to: role, status: response.StatusCode, slow: slow, seen: c.provider.AnsweredBy(id) != "",
					after: sent.Sub(stoppedAt).Round(time.Millisecond), lasted: time.Since(sent).Round(time.Millisecond),
					body: strings.TrimSpace(string(body))})
				mu.Unlock()
			}
		})
	}

	for stop := range stops {
		// Not an event: a stop comes at any moment of the stream.
		time.Sleep(time.Duration(200+stop*37%300) * time.Millisecond)
		active := c.awaitActive(nil)
		mu.Lock()
		victim, as := active, "active one"
		if stop%2 == 1 {
			as = "standby"
			for _, r := range targets {
				if r != active {
					victim = r
				}
			}
		}
		stopped, stoppedAs, stoppedAt = victim, as, time.Now()
		mu.Unlock()
		victim.signal(syscall.SIGTERM)
		next := c.start()
		if !within(60*time.Second, next.ready) {
			log := next.output.String()
			status, body := get("http://" + next.ops + "/readyz")
			t.Fatalf("stop %d: the new replica is not ready after 60 s: ended %v (%v), /readyz %d %q, its log ends:\n%s",
				stop, next.ended(), next.gone, status, body, log[max(0, len(log)-3000):])
		}
		c.awaitActive(victim)
		mu.Lock()
		for i, r := range targets {
			if r == victim {
				targets[i] = next
			}
		}
		mu.Unlock()
	}
	close(done)
	sessions.Wait()
	t.Logf("%d stops, %d answers, %d of them not 200", stops, answered.Load(), len(losses))
	kinds := map[string]int{}
	for _, l := range losses {
		kind := l.to + ", slow " + strconv.FormatBool(l.slow) + ", the provider got it " + strconv.FormatBool(l.seen) +
			": " + strconv.Itoa(l.status) + " " + l.body
		if kinds[kind]++; kinds[kind] <= 3 {
			t.Errorf("%s (sent %s after SIGTERM, answered after %s)", kind, l.after, l.lasted)
		}
	}
	said := map[string]int{}
	for _, r := range c.all() {
		for line := range strings.SplitSeq(r.output.String(), "\n") {
			if _, reason, found := strings.Cut(line, "(not sent: "); found {
				said["(not sent: "+reason]++
			}
		}
	}
	for reason, n := range said {
		t.Logf("%d log lines %s", n, reason)
	}
	for kind, n := range kinds {
		t.Logf("%d times: %s", n, kind)
	}
}

// A request passed on by a standby is at the provider, without headers yet, when the active process
// changes. A replica that handed over finishes it, and the standby waits for that. One whose time ran
// out answers nobody: the standby gives up as soon as another is active.
func TestAPassedRequestWithoutHeaders(t *testing.T) {
	for _, change := range []struct {
		name   string
		do     func(active *replica)
		handed bool // over, so the answer still comes
		thinks time.Duration
	}{
		{name: "SIGTERM", handed: true, thinks: 6 * time.Second, do: func(r *replica) { r.signal(syscall.SIGTERM) }},
		{name: "SIGKILL", thinks: time.Minute, do: func(r *replica) { r.signal(syscall.SIGKILL) }},
		{name: "SIGSTOP", thinks: time.Minute, do: func(r *replica) { r.signal(syscall.SIGSTOP) }},
		{name: "a cut database", thinks: time.Minute, do: func(r *replica) { r.proxy.cut() }},
	} {
		t.Run(change.name, func(t *testing.T) {
			scenario(t)
			c := newCluster(t, 3, `{"drainSeconds":90}`, "a")
			active := c.awaitActive(nil)
			standby := c.all()[0]
			if standby == active {
				standby = c.all()[1]
			}
			done := make(chan reply, 1)
			go func() { done <- c.sendTo("http://"+standby.public, "passed", "", "", change.thinks.String()) }()
			eventually(t, "the provider has the request", func() bool { return slices.Contains(active.calls(), "/v1/messages") })
			began := time.Now()
			change.do(active)
			// Which of the two becomes active is not the test's to say.
			eventually(t, "another is active", func() bool { return c.activeOne(active) != nil })
			changed := time.Since(began)
			got := <-done
			took := time.Since(began)
			t.Logf("another is active after %s, the answer after %s: %d", changed.Round(100*time.Millisecond), took.Round(100*time.Millisecond), got.status)
			switch {
			case change.handed && got.status != http.StatusOK:
				t.Errorf("a request under way at a handover: %d %s", got.status, got.body)
			case !change.handed && got.status != http.StatusServiceUnavailable:
				t.Errorf("a request of a process whose time ran out: %d %s", got.status, got.body)
			case !change.handed && took > changed+5*time.Second:
				t.Errorf("the standby gave up %s after another was active", (took - changed).Round(100*time.Millisecond))
			}
		})
	}
}
