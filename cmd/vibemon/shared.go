package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"time"

	"github.com/govengers/auth/seal"

	"github.com/mxcd/vibemon/internal/core"
	"github.com/mxcd/vibemon/internal/replica"
	"github.com/mxcd/vibemon/internal/sharedstate"
)

// Shared mode: VIBEMON_SEAL_KEYS is set, so serve keeps its state sealed in PostgreSQL and may run as
// several replicas, of which one is active (internal/replica).

// retireWait bounds the close of the dashboard's sockets when the replica retires.
const retireWait = 5 * time.Second

// shared reports whether serve runs as a replica.
func (c *configuration) shared() bool { return c.SealKeys != "" }

func (c *configuration) checkShared() error {
	switch {
	case c.DatabaseURL == "":
		return errors.New("VIBEMON_SEAL_KEYS needs DATABASE_URL: the shared state is in PostgreSQL")
	case c.PodIP == "":
		return errors.New("VIBEMON_SEAL_KEYS needs VIBEMON_POD_IP, the address the other replicas reach this one at")
	}
	return nil
}

// sealerOf reads VIBEMON_SEAL_KEYS.
func sealerOf(encoded string) (*seal.Sealer, error) {
	keys, err := seal.ParseKeys(encoded)
	if err == nil {
		var sealer *seal.Sealer
		if sealer, err = seal.New(&seal.Options{Keys: keys}); err == nil {
			return sealer, nil
		}
	}
	return nil, fmt.Errorf("VIBEMON_SEAL_KEYS: %w", err)
}

func openSharedStore(ctx context.Context, c *configuration) (*sharedstate.Store, error) {
	if err := c.checkShared(); err != nil {
		return nil, err
	}
	sealer, err := sealerOf(c.SealKeys)
	if err != nil {
		return nil, err
	}
	return sharedstate.Open(ctx, &sharedstate.Options{URL: c.DatabaseURL, Sealer: sealer, Holder: core.Hostname()})
}

// newReplica binds the peer port and joins the engine, the dashboard and the store into a replica.
func newReplica(c *configuration, store *sharedstate.Store, engine *core.Serve, app *application) (*replica.Replica, error) {
	peer, err := net.Listen("tcp", c.PeerListen)
	if err != nil {
		return nil, fmt.Errorf("VIBEMON_PEER_LISTEN: %w", err)
	}
	_, port, err := net.SplitHostPort(peer.Addr().String())
	if err != nil {
		return nil, err
	}
	one, err := replica.New(&replica.Options{
		Store: store, Engine: engine, Peer: peer, Address: net.JoinHostPort(c.PodIP, port),
		// Sockets that stayed here would show this replica's last state for good: closed, a client
		// connects again and is passed on to the active one.
		Retired: func() {
			ctx, cancel := context.WithTimeout(context.Background(), retireWait)
			defer cancel()
			if err := app.engine.Close(ctx); err != nil {
				log.Printf("vibemon serve: live engine close: %v", err)
			}
		},
	})
	if err != nil {
		return nil, errors.Join(err, peer.Close())
	}
	engine.AddReadiness(one.Ready)
	engine.AddMetrics(one.WriteMetrics)
	return one, nil
}
