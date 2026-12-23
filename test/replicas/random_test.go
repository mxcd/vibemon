package replicas_test

import (
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"
)

// randomFor bounds the random part.
const randomFor = 45 * time.Second

// Sessions ask without end while replicas are killed, stopped, cut off and ended and access tokens run
// out. The seed is printed; VIBEMON_REPLICAS_SEED repeats it.
func TestAtRandomUnderLoad(t *testing.T) {
	scenario(t)
	seed := uint64(time.Now().UnixNano())
	if given := os.Getenv("VIBEMON_REPLICAS_SEED"); given != "" {
		var err error
		if seed, err = strconv.ParseUint(given, 10, 64); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("seed %d", seed)
	chance := rand.New(rand.NewPCG(seed, seed))
	names := []string{"a", "b", "c"}
	// The bounds of a run and a user have a test of their own: here they are out of the way.
	c := newCluster(t, 3, `{"drainSeconds":20,"runInflight":1000,"userInflight":1000,"maxInflight":1000,"keyRuns":100000,"runsPerAccount":0}`, names...)

	done := make(chan struct{})
	var sessions sync.WaitGroup
	var mu sync.Mutex
	statuses := map[int]int{}
	for i := range 4 {
		sessions.Add(1)
		go func() {
			defer sessions.Done()
			for n := 0; ; n++ {
				got := c.send("load-"+strconv.Itoa(i)+"-"+strconv.Itoa(n/64), "", "")
				mu.Lock()
				statuses[got.status]++
				if got.replica502 {
					t.Errorf("a replica answered 502: %s", got.body)
				}
				mu.Unlock()
				select {
				case <-done:
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		}()
	}

	// lost are the accounts whose refresh was with a process when it was killed.
	lost := map[string]bool{}
	killed := func(r *replica) {
		rows, err := c.rows.Query(t.Context(), `SELECT account_key FROM logins WHERE attempt IS NOT NULL`)
		if err != nil {
			t.Error(err)
		}
		for rows != nil && rows.Next() {
			var account string
			if err := rows.Scan(&account); err == nil {
				lost[account] = true
			}
		}
		r.signal(syscall.SIGKILL)
		<-r.exited
	}
	// fill starts replicas until three are ready: one that was active ends.
	fill := func() {
		ready := func() (n int) {
			for _, r := range c.all() {
				if r.ready() {
					n++
				}
			}
			return n
		}
		for ready() < 3 {
			r := c.start()
			eventually(t, "a replica in place of one that ended is ready", r.ready)
		}
	}
	var longest time.Duration
	for n, end := 0, time.Now().Add(randomFor); time.Now().Before(end) && !t.Failed(); n++ {
		active := c.awaitActive(nil)
		if chance.IntN(2) == 0 {
			c.provider.Revoke(names[chance.IntN(len(names))])
		}
		time.Sleep(time.Duration(chance.IntN(1500)) * time.Millisecond) // not an event: the moment of the fault
		began := time.Now()
		var fault string
		switch chance.IntN(4) {
		case 0:
			fault = "SIGKILL"
			killed(active)
		case 1:
			fault = "SIGTERM"
			active.signal(syscall.SIGTERM)
		case 2:
			fault = "SIGSTOP and SIGCONT"
			active.signal(syscall.SIGSTOP)
			c.awaitActive(active)
			active.signal(syscall.SIGCONT)
		case 3:
			fault = "a cut database"
			active.proxy.cut()
			c.awaitActive(active)
			active.proxy.restore()
		}
		c.awaitActive(active)
		t.Logf("%s, then another is active", fault)
		gap := c.gap(began, "probe-"+strconv.Itoa(n))
		longest = max(longest, gap)
		t.Logf("%s: new requests answered again after %s", fault, gap)
		fill()
	}
	close(done)
	sessions.Wait()
	t.Logf("answers by status (0: cut or none): %v; the longest gap: %s", statuses, longest)
	if statuses[http.StatusOK] == 0 {
		t.Fatal("nothing was answered")
	}

	eventually(t, "no refresh is under way but the lost ones", func() bool {
		return c.count(`SELECT count(*) FROM logins WHERE attempt IS NOT NULL`) <= len(lost)
	})
	if n := c.count(`SELECT count(*) FROM logins WHERE rejected_generation = generation`); n != 0 {
		t.Errorf("%d logins were refused by the provider", n)
	}
	for _, name := range names {
		if lost[name] {
			t.Logf("account %s was lost with a killed process", name)
			continue
		}
		order := []string{name}
		for _, other := range names {
			if other != name {
				order = append(order, other)
			}
		}
		c.order(order...)
		session := "end-" + name
		// A process that found a refresh of another one open leaves the account alone for minutes: only
		// a new one says whether the stored login works.
		active := c.awaitActive(nil)
		active.signal(syscall.SIGTERM)
		c.awaitActive(active)
		c.answers(session, name)
		fill()
	}
}
