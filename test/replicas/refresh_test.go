package replicas_test

import (
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/mxcd/vibemon/test/provider"
)

// Every fault at every place of a refresh. The active replica is held there, the fault happens, and
// afterwards: the provider never saw one login twice, no client got a 401, a run whose account was not
// being refreshed stays on it, and the login works - only after SIGKILL does a person sign in again.

var places = []struct {
	name string
	hold func(c *cluster, holder *replica) *provider.Barrier
}{
	{"before the send", func(_ *cluster, holder *replica) *provider.Barrier { return holder.proxy.holdBeforeSend() }},
	{"after the provider accepted", func(c *cluster, _ *replica) *provider.Barrier { return c.provider.Hold(provider.Accepted, "a") }},
	{"after the rotation", func(c *cluster, _ *replica) *provider.Barrier { return c.provider.Hold(provider.Rotated, "a") }},
	{"before the store", func(_ *cluster, holder *replica) *provider.Barrier { return holder.proxy.holdBeforeStore() }},
}

var faults = []struct {
	name string
	// apply does the fault to holder while it is held, and releases it.
	apply func(c *cluster, holder *replica, held *provider.Barrier)
	lost  bool // the login is gone with the process
}{
	{name: "SIGKILL", lost: true, apply: func(c *cluster, holder *replica, held *provider.Barrier) {
		holder.signal(syscall.SIGKILL)
		<-holder.exited
		holder.proxy.cut() // what the proxy still holds of the process dies with it
		held.Release()
		c.awaitActive(holder)
	}},
	{name: "SIGSTOP and SIGCONT", apply: func(c *cluster, holder *replica, held *provider.Barrier) {
		holder.signal(syscall.SIGSTOP)
		c.awaitActive(holder)
		holder.signal(syscall.SIGCONT)
		held.Release()
	}},
	{name: "a cut database", apply: func(c *cluster, holder *replica, held *provider.Barrier) {
		holder.proxy.cut()
		c.awaitActive(holder)
		held.Release()
		holder.proxy.restore()
	}},
	{name: "SIGTERM", apply: func(c *cluster, holder *replica, held *provider.Barrier) {
		holder.signal(syscall.SIGTERM)
		// A handover may wait for the call; it is let go either way.
		if !within(3*time.Second, func() bool { return c.activeOne(holder) != nil }) {
			c.t.Log("the handover waits for the refresh")
		}
		held.Release()
		c.awaitActive(holder)
	}},
}

func TestFaultDuringARefresh(t *testing.T) { faultDuringARefresh(t, false) }

func TestFaultDuringACodexRefresh(t *testing.T) { faultDuringARefresh(t, true) }

func faultDuringARefresh(t *testing.T, codex bool) {
	// The spread of the weekly windows would hold ChatGPT's accounts back; its own test has it on.
	config := ""
	if codex {
		config = `{"drainSeconds":20,"spreadWindows":false}`
	}
	for _, place := range places {
		for _, fault := range faults {
			t.Run(fault.name+" "+place.name, func(t *testing.T) {
				scenario(t)
				c := newCluster(t, 2, config)
				c.codex = codex
				c.addAccount("a")
				c.addAccount("b")
				holder := c.awaitActive(nil)
				c.order("b")
				c.answers("steady", "b")
				c.order("a", "b")
				c.answers("victim", "a")

				held := place.hold(c, holder)
				c.provider.Revoke("a")
				victim := make(chan reply, 1)
				go func() { victim <- c.send("victim", "", "") }()
				await(t, held)
				began := time.Now()
				fault.apply(c, holder, held)
				<-victim // cut, refused or answered: never 401, which check sees
				t.Logf("new requests answered again after %s", c.gap(began, "steady"))
				c.answers("steady", "b")

				if fault.lost {
					// Nobody sends the login again; the runs go to another account.
					c.answers("victim", "b")
					c.answers("after", "b")
					c.addAccount("a")
					c.answers("signed in again", "a")
					return
				}
				eventually(t, "the attempt is closed", func() bool { return c.count(`SELECT count(*) FROM logins WHERE attempt IS NOT NULL`) == 0 })
				c.answers("after", "a")
				if n := c.provider.Refreshes("a"); n != 1 {
					t.Errorf("%d calls of the token endpoint, want 1", n)
				}
			})
		}
	}
}

// A request that meets the refresh of a process that is retiring goes to another account. Once that
// process has stored its pair, the account is used again by itself (plan section 3, rule 4).
func TestAccountComesBackWhenAnotherProcessStoresItsPair(t *testing.T) {
	scenario(t)
	// Every look for the account is a session of its own: the key must not run out of them.
	c := newCluster(t, 2, manyRuns, "a", "b")
	holder := c.awaitActive(nil)
	c.order("a", "b")
	c.answers("victim", "a")
	held := c.provider.Hold(provider.Rotated, "a")
	c.provider.Revoke("a")
	victim := make(chan reply, 1)
	go func() { victim <- c.send("victim", "", "") }()
	await(t, held)
	holder.signal(syscall.SIGTERM)
	c.awaitActive(holder)
	c.gap(time.Now(), "probe")
	c.answers("meanwhile", "b") // the pair is not stored yet
	held.Release()
	<-victim
	eventually(t, "the pair is stored", func() bool { return c.count(`SELECT count(*) FROM logins WHERE attempt IS NOT NULL`) == 0 })
	if !within(15*time.Second, func() bool {
		return c.send("later-"+strconv.FormatInt(time.Now().UnixNano(), 10), "", "").account == "a"
	}) {
		t.Error("15 s after its new login is stored, the account is still left alone")
	}
}

// A person signs in anew while a stopped process holds the answer to a refresh of the old login. The
// pair it stores when it wakes is late and must not replace theirs.
func TestALatePairDoesNotReplaceANewSignIn(t *testing.T) {
	for _, codex := range []bool{false, true} {
		t.Run(map[bool]string{false: "claude", true: "codex"}[codex], func(t *testing.T) {
			scenario(t)
			c := newCluster(t, 2, `{"drainSeconds":20,"spreadWindows":false}`)
			c.codex = codex
			c.addAccount("a")
			c.addAccount("b")
			holder := c.awaitActive(nil)
			c.order("a", "b")
			c.answers("victim", "a")
			held := c.provider.Hold(provider.Rotated, "a")
			c.provider.Revoke("a")
			victim := make(chan reply, 1)
			go func() { victim <- c.send("victim", "", "") }()
			await(t, held)
			holder.signal(syscall.SIGSTOP)
			c.awaitActive(holder)
			c.gap(time.Now(), "probe")
			c.addAccount("a") // the person's new login
			c.answers("signed in", "a")
			held.Release()
			holder.signal(syscall.SIGCONT)
			<-victim
			eventually(t, "the woken process has ended", holder.ended)
			// The next refresh brings whatever login is stored: the late pair's would be refused.
			c.provider.Revoke("a")
			c.answers("after", "a")
			if n := c.count(`SELECT count(*) FROM logins WHERE rejected_generation = generation`); n != 0 {
				t.Errorf("%d logins were refused by the provider: the stored one is not the person's", n)
			}
		})
	}
}
