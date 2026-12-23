package replicas_test

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mxcd/vibemon/test/provider"
)

// standIn is the stand-in provider, served from the test's own process.
type standIn struct {
	*provider.Provider
	server *httptest.Server
}

func newProvider(t *testing.T) *standIn {
	p := &standIn{Provider: provider.New()}
	p.server = httptest.NewServer(p.Provider)
	t.Cleanup(func() {
		p.Close()
		p.server.Close()
	})
	return p
}

func await(t *testing.T, b *provider.Barrier) {
	t.Helper()
	select {
	case <-b.Reached():
	case <-time.After(30 * time.Second):
		t.Fatal("the barrier is never reached")
	}
}
