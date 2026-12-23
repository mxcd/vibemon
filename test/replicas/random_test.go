package replicas_test

import (
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// randomFor bounds the random part.
const randomFor = 45 * time.Second

// Sessions ask without end while replicas are killed, stopped, cut off and ended and access tokens run
// out. The seed is printed; VIBEMON_REPLICAS_SEED repeats it.
//
// What a client may get: 200 at any time. While a fault lasts, from its start until a new request is
// answered again: a cut connection, a 503 (no replica is active, or a standby cannot pass the request
// on) and a 502 that the service in front writes itself (it has no ready replica, or the connection to
// one broke before the headers). Never a 429, since the bounds are out of the way here, never a 502
// that a replica wrote, and none of the others outside a fault.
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
	refusals := map[string]int{} // by status and what the answer says
	var inFaults time.Duration
	// faults is odd while a fault lasts and grows with each, so that a request knows whether one touched it.
	var faults atomic.Int64
	for i := range 16 {
		sessions.Add(1)
		go func() {
			defer sessions.Done()
			spread := rand.New(rand.NewPCG(seed, uint64(i)+1)) // of the times to the first byte
			for n := 0; ; n++ {
				before := faults.Load()
				think := time.Duration(spread.IntN(3000)) * time.Millisecond
				got := c.sendWith("load-"+strconv.Itoa(i)+"-"+strconv.Itoa(n/64), "", "", think.String())
				inFault := before%2 == 1 || faults.Load() != before
				mu.Lock()
				statuses[got.status]++
				if got.status != http.StatusOK {
					refusals[strconv.Itoa(got.status)+" "+strings.TrimSpace(got.body)]++
				}
				switch {
				case got.status == http.StatusOK:
				case got.replica502:
					t.Errorf("a replica answered 502: %s", got.body)
				case got.status == http.StatusTooManyRequests:
					t.Errorf("429 with the bounds out of the way: %s", got.body)
				case !inFault:
					t.Errorf("outside a fault: %d %s", got.status, got.body)
				case got.status != 0 && got.status != http.StatusBadGateway && got.status != http.StatusServiceUnavailable:
					t.Errorf("in a fault: %d %s", got.status, got.body)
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
	refused := func() (n int) {
		mu.Lock()
		defer mu.Unlock()
		for _, count := range refusals {
			n += count
		}
		return n
	}
	for n, end := 0, time.Now().Add(randomFor); time.Now().Before(end) && !t.Failed(); n++ {
		active := c.awaitActive(nil)
		if chance.IntN(2) == 0 {
			c.provider.Revoke(names[chance.IntN(len(names))])
		}
		time.Sleep(time.Duration(chance.IntN(1500)) * time.Millisecond) // not an event: the moment of the fault
		faults.Add(1)
		before := refused()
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
		t.Logf("%s: new requests answered again after %s, %d refused meanwhile", fault, gap, refused()-before)
		faults.Add(1)
		inFaults += time.Since(began)
		fill()
	}
	close(done)
	sessions.Wait()
	t.Logf("%s of them in a fault; the faults ran for %s and more", inFaults.Round(time.Second), randomFor)
	for said, n := range refusals {
		t.Logf("%d times: %.200s", n, said)
	}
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
		// An account whose refresh another process had open may be left alone for a few seconds.
		asked := 0
		if !within(15*time.Second, func() bool {
			asked++
			return c.send("end-"+name+"-"+strconv.Itoa(asked), "", "").account == name
		}) {
			t.Errorf("account %s does not answer within 15 s", name)
		}
	}
}
