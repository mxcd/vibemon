// Package sharedstate keeps the state of vibemon serve's replicas in PostgreSQL: who is active, and,
// sealed, what only the active one writes. Every write is checked in the database against the one row
// that says who is active, so a process that wrongly believes it is changes nothing.
package sharedstate

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/govengers/auth/seal"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mxcd/vibemon/internal/sharedstate/internal/sqlc"
	"github.com/mxcd/vibemon/internal/state"
)

const (
	connections = 4
	// sessionTimeout bounds a statement, a wait for a lock and a transaction nobody goes on with, so
	// that a process that is stopped inside one cannot hold the row of the active one.
	sessionTimeout = "3s"
	// callTimeout bounds a call on the store, the wait for a connection included.
	callTimeout = 10 * time.Second
)

// Options configures Open.
type Options struct {
	URL    string       // PostgreSQL, migrated
	Sealer *seal.Sealer // seals the documents and logins
	Holder string       // this replica's name, for people who read the row
}

var _ state.Store = (*Store)(nil)

// Store is the state in PostgreSQL. It is safe for concurrent use.
type Store struct {
	pool    *pgxpool.Pool
	renewal *pgxpool.Pool // a connection of its own, which nothing else can take from the renewals
	sealer  *seal.Sealer
	holder  string

	leading leading

	// writes orders the writes of documents with what fills or seals them again.
	writes sync.Mutex
	// documents is what is stored, as read or written by this process.
	documents map[string]document

	// mutex guards what is held of the logins, and orders their writes.
	mutex  sync.Mutex
	logins map[string]login
	// attempts are the open ones that are this process's own.
	attempts map[string]bool

	// runs orders the writes of the runs, so that a save cannot put an older account back.
	runs sync.Mutex

	running  atomic.Int64 // calls of Refresh
	pending  sync.Mutex   // guards endings
	endings  []*ending
	settling sync.Mutex
	stop     context.CancelFunc
	settled  chan struct{}

	// reach is replaced by tests that take the database away from the endings.
	reach func(context.Context) error

	// commit is replaced by tests that lose a commit's answer.
	commit func(context.Context, pgx.Tx) error

	// step is told after each change of an import; tests break it off there.
	step func(string) error
}

// Open connects; it does not migrate and does not become active.
func Open(ctx context.Context, options *Options) (*Store, error) {
	if options == nil || options.URL == "" || options.Sealer == nil || options.Holder == "" {
		return nil, errors.New("sharedstate: Options needs URL, Sealer and Holder")
	}
	pool, err := openPool(ctx, options.URL, connections)
	if err != nil {
		return nil, err
	}
	renewal, err := openPool(ctx, options.URL, 1)
	if err != nil {
		pool.Close()
		return nil, err
	}
	settling, stop := context.WithCancel(context.Background())
	store := &Store{
		logins: map[string]login{}, attempts: map[string]bool{}, stop: stop, settled: make(chan struct{}),
		reach: func(context.Context) error { return nil },
		step:  func(string) error { return nil },
		pool:  pool, renewal: renewal, sealer: options.Sealer, holder: options.Holder + "/" + rand.Text(),
		leading: leading{clock: time.Now}, documents: map[string]document{},
		commit: func(ctx context.Context, tx pgx.Tx) error { return tx.Commit(ctx) },
	}
	go store.keepSettling(settling)
	return store, nil
}

func openPool(ctx context.Context, url string, size int32) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("sharedstate: %w", err)
	}
	config.MaxConns, config.MinConns = size, 0
	for _, name := range []string{"statement_timeout", "lock_timeout", "idle_in_transaction_session_timeout"} {
		config.ConnConfig.RuntimeParams[name] = sessionTimeout
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("sharedstate: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("sharedstate: reach PostgreSQL: %w", err)
	}
	return pool, nil
}

// Close stops and closes the connections. What is Unsettled then is lost.
func (s *Store) Close() {
	s.stop()
	<-s.settled
	s.pool.Close()
	s.renewal.Close()
}

func call() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), callTimeout)
}

// write runs work in a transaction that holds the row of the active one and commits only for the
// active one; else state.ErrNotActive. An error of the commit leaves open whether it happened.
func (s *Store) write(ctx context.Context, work func(q *sqlc.Queries) error) error {
	epoch, active := s.activeEpoch()
	if !active {
		return state.ErrNotActive
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("sharedstate: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	queries := sqlc.New(tx)
	if _, err := queries.StillActive(ctx, epoch); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.StepDown()
			return state.ErrNotActive
		}
		return fmt.Errorf("sharedstate: %w", err)
	}
	if err := work(queries); err != nil {
		return err
	}
	if err := s.commit(ctx, tx); err != nil {
		return fmt.Errorf("sharedstate: commit: %w", err)
	}
	return nil
}
