package replicas_test

import (
	"strconv"
	"syscall"
	"testing"
	"time"
)

// Every fault at every place of a refresh. The active replica is held there, the fault happens, and
// afterwards: the provider never saw one login twice, no client got a 401, a run whose account was not
// being refreshed stays on it, and the login works - only after SIGKILL does a person sign in again.

var places = []struct {
	name string
	hold func(c *cluster, holder *replica) *barrier
}{
	{"before the send", func(_ *cluster, holder *replica) *barrier { return holder.proxy.holdBeforeSend() }},
	{"after the provider accepted", func(c *cluster, _ *replica) *barrier { return c.provider.hold(accepted, "a") }},
	{"after the rotation", func(c *cluster, _ *replica) *barrier { return c.provider.hold(rotated, "a") }},
	{"before the store", func(_ *cluster, holder *replica) *barrier { return holder.proxy.holdBeforeStore() }},
}

var faults = []struct {
	name string
	// apply does the fault to holder while it is held, and releases it.
	apply func(c *cluster, holder *replica, held *barrier)
	lost  bool // the login is gone with the process
}{
	{name: "SIGKILL", lost: true, apply: func(c *cluster, holder *replica, held *barrier) {
		holder.signal(syscall.SIGKILL)
		<-holder.exited
		holder.proxy.cut() // what the proxy still holds of the process dies with it
		held.release()
		c.awaitActive(holder)
	}},
	{name: "SIGSTOP and SIGCONT", apply: func(c *cluster, holder *replica, held *barrier) {
		holder.signal(syscall.SIGSTOP)
		c.awaitActive(holder)
		holder.signal(syscall.SIGCONT)
		held.release()
	}},
	{name: "a cut database", apply: func(c *cluster, holder *replica, held *barrier) {
		holder.proxy.cut()
		c.awaitActive(holder)
		held.release()
		holder.proxy.restore()
	}},
	{name: "SIGTERM", apply: func(c *cluster, holder *replica, held *barrier) {
		holder.signal(syscall.SIGTERM)
		// A handover may wait for the call; it is let go either way.
		if !within(3*time.Second, func() bool { return c.activeOne(holder) != nil }) {
			c.t.Log("the handover waits for the refresh")
		}
		held.release()
		c.awaitActive(holder)
	}},
}

func TestFaultDuringARefresh(t *testing.T) {
	for _, place := range places {
		for _, fault := range faults {
			t.Run(fault.name+" "+place.name, func(t *testing.T) {
				scenario(t)
				c := newCluster(t, 2, "", "a", "b")
				holder := c.awaitActive(nil)
				c.order("b")
				c.answers("steady", "b")
				c.order("a", "b")
				c.answers("victim", "a")

				held := place.hold(c, holder)
				c.provider.revoke("a")
				victim := make(chan reply, 1)
				go func() { victim <- c.send("victim", "", "") }()
				held.await(t)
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
				if n := c.provider.refreshes("a"); n != 1 {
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
	c := newCluster(t, 2, "", "a", "b")
	holder := c.awaitActive(nil)
	c.order("a", "b")
	c.answers("victim", "a")
	held := c.provider.hold(rotated, "a")
	c.provider.revoke("a")
	victim := make(chan reply, 1)
	go func() { victim <- c.send("victim", "", "") }()
	held.await(t)
	holder.signal(syscall.SIGTERM)
	c.awaitActive(holder)
	c.gap(time.Now(), "probe")
	c.answers("meanwhile", "b") // the pair is not stored yet
	held.release()
	<-victim
	eventually(t, "the pair is stored", func() bool { return c.count(`SELECT count(*) FROM logins WHERE attempt IS NOT NULL`) == 0 })
	if !within(15*time.Second, func() bool {
		return c.send("later-"+strconv.FormatInt(time.Now().UnixNano(), 10), "", "").account == "a"
	}) {
		t.Error("15 s after its new login is stored, the account is still left alone")
	}
}
