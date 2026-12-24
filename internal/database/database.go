// Package database opens vibemon serve's database, SQLite by default or PostgreSQL, runs its
// migrations, and gives the repositories one way to reach it: the engine's transaction when the
// context carries one, else the database itself (plan D2 to D4).
package database

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/govengers/auth/session/postgresbackend"
	"github.com/govengers/livewire"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
	_ "modernc.org/sqlite" // the SQLite driver, pure Go: Linux builds stay CGO_ENABLED=0

	"github.com/mxcd/vibemon/internal/model"
)

// Dialect is the SQL the database speaks.
type Dialect string

// The two dialects vibemon serve runs on.
const (
	SQLite   Dialect = "sqlite"
	Postgres Dialect = "postgres"
)

//go:embed migrations
var migrations embed.FS

// Options says which database to open: PostgreSQL at URL when it is set, else SQLite at SQLitePath.
// SideWait is how long Exclusive and Aside wait for a connection of their pools on PostgreSQL, 0 for
// 10 s.
type Options struct {
	URL        string
	SQLitePath string
	SideWait   time.Duration
}

// On PostgreSQL, work that runs while a livewire transaction holds a connection of the main pool and
// needs a connection of its own takes it from a side pool, never from the main one: otherwise as
// many of those transactions at once as the main pool has connections each wait for a second one,
// for ever. Exclusive's pool serves the claims of addAccount (review round 4, finding 1), Aside's the
// history reads of the charts (review round 5, finding 1). Each waits a bounded time for a
// connection and answers model.ErrBusy past it; each statement on them ends after
// sideStatementTimeout, a wait for a row lock after sideLockTimeout, so nothing under vault.lock or
// the charts' lock waits without end.
const (
	sideConnections      = 2
	defaultSideWait      = 10 * time.Second
	sideLockTimeout      = "5s"
	sideStatementTimeout = "30s"
	// pingWait bounds readiness: a pool that hands out no connection reads as not ready at once.
	pingWait = 3 * time.Second
)

// sidePool is a pool beside the main one, PostgreSQL only.
type sidePool struct {
	name string // what it serves, for the busy answer
	db   *sql.DB
	pool *pgxpool.Pool
}

// Database is the open database with the change feed every write reports to.
type Database struct {
	dialect Dialect
	db      *sql.DB
	pool    *pgxpool.Pool // PostgreSQL only, under db
	// PostgreSQL only: Exclusive's and Aside's pools, and how long each waits for a connection.
	exclusive, aside *sidePool
	sideWait         time.Duration
	feed             *ChangeFeed
	epoch            func() int64 // shared mode only (Fence)
}

// Open opens the database the options name; it does not migrate it.
func Open(ctx context.Context, options *Options) (*Database, error) {
	if options == nil || options.URL == "" && options.SQLitePath == "" {
		return nil, errors.New("database: Options needs a URL or a SQLitePath")
	}
	if options.URL != "" {
		wait := options.SideWait
		if wait <= 0 {
			wait = defaultSideWait
		}
		return openPostgres(ctx, options.URL, wait)
	}
	return openSQLite(ctx, options.SQLitePath)
}

func openPostgres(ctx context.Context, url string, sideWait time.Duration) (*Database, error) {
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("database: open PostgreSQL: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("database: open PostgreSQL: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("database: reach PostgreSQL: %w", err)
	}
	exclusive, err := openSidePool(ctx, config, "claim", nil)
	if err != nil {
		pool.Close()
		return nil, err
	}
	// Aside only reads: a statement that would write there fails instead.
	aside, err := openSidePool(ctx, config, "history read", map[string]string{"default_transaction_read_only": "on"})
	if err != nil {
		exclusive.close()
		pool.Close()
		return nil, err
	}
	return &Database{dialect: Postgres, db: stdlib.OpenDBFromPool(pool), pool: pool, exclusive: exclusive, aside: aside,
		sideWait: sideWait, feed: NewChangeFeed()}, nil
}

// openSidePool opens a pool of sideConnections on the main pool's configuration, with the side
// timeouts and params on every connection, and reaches the server through it once: a server that
// refuses those params (a pooler) or has no connection slot left stops the start instead of every
// add or chart later (review round 5, finding 5).
func openSidePool(ctx context.Context, config *pgxpool.Config, name string, params map[string]string) (*sidePool, error) {
	side := config.Copy()
	side.MaxConns, side.MinConns = sideConnections, 0
	side.ConnConfig.RuntimeParams["lock_timeout"] = sideLockTimeout
	side.ConnConfig.RuntimeParams["statement_timeout"] = sideStatementTimeout
	for key, value := range params {
		side.ConnConfig.RuntimeParams[key] = value
	}
	pool, err := pgxpool.NewWithConfig(ctx, side)
	if err != nil {
		return nil, fmt.Errorf("database: open PostgreSQL's %s pool: %w", name, err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("database: reach PostgreSQL through the %s pool: %w", name, err)
	}
	db := stdlib.OpenDBFromPool(pool)
	db.SetMaxOpenConns(sideConnections)
	return &sidePool{name: name, db: db, pool: pool}, nil
}

func (p *sidePool) close() error {
	err := p.db.Close()
	p.pool.Close()
	return err
}

// openSQLite opens the file in WAL mode with every transaction BEGIN IMMEDIATE: a transaction takes
// the write lock when it starts, so two never deadlock upgrading a read to a write, and a statement
// that reached past the engine's transaction to write fails after the busy timeout (30 s: an
// account added through the dashboard holds its transaction across the provider's answer) instead of
// waiting for ever. Reads take no lock (Begin).
func openSQLite(ctx context.Context, path string) (*Database, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(30000)&_time_format=sqlite&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("database: open SQLite: %w", err)
	}
	db.SetMaxOpenConns(4)
	if err := db.PingContext(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("database: open SQLite %s: %w", path, err), db.Close())
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, errors.Join(fmt.Errorf("database: %w", err), db.Close())
	}
	return &Database{dialect: SQLite, db: db, feed: NewChangeFeed()}, nil
}

// Fence makes every writing transaction of a PostgreSQL database check, right before it commits, that
// the leadership row still names epoch's answer; 0 fences nothing. Call it before the database is used
// by more than one goroutine.
func (d *Database) Fence(epoch func() int64) { d.epoch = epoch }

// Dialect is the SQL the database speaks.
func (d *Database) Dialect() Dialect { return d.dialect }

// Feed is the change feed every write reports to, for the livewire engine.
func (d *Database) Feed() *ChangeFeed { return d.feed }

// PostgresPool is the pgx pool under a PostgreSQL database, for the session backend; nil on SQLite.
func (d *Database) PostgresPool() *pgxpool.Pool { return d.pool }

// Ping checks the database answers, for readiness: through the pool every request uses, within
// pingWait, so a pool that hands out no connection reads as not ready.
func (d *Database) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, pingWait)
	defer cancel()
	return d.db.PingContext(ctx)
}

// Close closes the database.
func (d *Database) Close() error {
	err := d.db.Close()
	for _, side := range []*sidePool{d.exclusive, d.aside} {
		if side != nil {
			err = errors.Join(err, side.close())
		}
	}
	if d.pool != nil {
		d.pool.Close()
	}
	return err
}

// Migrate runs every migration of the dialect that has not run yet. On PostgreSQL a session lock
// keeps two servers starting together from migrating at once (DAT-005).
func (d *Database) Migrate(ctx context.Context) error {
	provider, err := d.migrations()
	if err != nil {
		return err
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("database: migrate: %w", err)
	}
	return nil
}

// migrations are the dialect's, ready to run.
func (d *Database) migrations() (*goose.Provider, error) {
	directory, err := fs.Sub(migrations, "migrations/"+string(d.dialect))
	if err != nil {
		return nil, err
	}
	dialect := goose.DialectSQLite3
	options := []goose.ProviderOption{}
	if d.dialect == Postgres {
		dialect = goose.DialectPostgres
		locker, err := lock.NewPostgresSessionLocker()
		if err != nil {
			return nil, err
		}
		options = append(options, goose.WithSessionLocker(locker), goose.WithGoMigrations(
			// The dashboard's sessions (govengers/auth's PostgreSQL backend), after the SQL files 1 to 3.
			goose.NewGoMigration(4, &goose.GoFunc{RunTx: func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, postgresbackend.MigrationV1)
				return err
			}}, nil),
		))
	}
	provider, err := goose.NewProvider(dialect, d.db, directory, options...)
	if err != nil {
		return nil, fmt.Errorf("database: migrations: %w", err)
	}
	return provider, nil
}

// Executor runs statements: the sqlc DBTX method set.
type Executor interface {
	ExecContext(ctx context.Context, query string, arguments ...any) (sql.Result, error)
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
	QueryContext(ctx context.Context, query string, arguments ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, arguments ...any) *sql.Row
}

// Executor is the engine's transaction when ctx carries one, else the connection Exclusive or Aside
// reserved, else the database, each speaking the dialect's placeholders.
func (d *Database) Executor(ctx context.Context) Executor {
	if transaction := transactionFrom(ctx); transaction != nil {
		return transaction.executor
	}
	if connection, ok := ctx.Value(connectionKey{}).(*sql.Conn); ok {
		return d.wrap(connection)
	}
	return d.wrap(d.db)
}

type connectionKey struct{}

// Exclusive runs operation so that every owner row it writes is seen by any other writer before that
// writer decides anything (review round 3, finding 1): on SQLite in one transaction, the mutation's
// own when ctx carries one (BEGIN IMMEDIATE: every other writer waits for its end); on PostgreSQL on a
// connection of Exclusive's own pool, outside any transaction in ctx, whose statements commit one by
// one, so a claim is visible before the caller releases vault.lock and not only when a mutation's
// transaction commits after it. Either way operation waits for no pool connection, and the database
// is reached before any lock operation takes. On PostgreSQL the wait for that connection is bounded:
// past it Exclusive answers model.ErrBusy and operation does not run (review round 4, finding 1).
func (d *Database) Exclusive(ctx context.Context, operation func(ctx context.Context) error) error {
	if d.dialect == SQLite {
		return d.InTransaction(ctx, operation)
	}
	return d.onSide(ctx, d.exclusive, operation)
}

// Aside runs a read beside the transaction in ctx, never in it and never on the main pool's
// connections: on PostgreSQL on a connection of Aside's own pool, waited for a bounded time (past it
// model.ErrBusy), so a read that holds its transaction's connection never needs a second one of the
// same pool (review round 5, finding 1). On SQLite on the database, where a read takes no lock and
// holds no connection of its transaction.
func (d *Database) Aside(ctx context.Context, operation func(ctx context.Context) error) error {
	detached := livewire.WithTransaction(ctx, nil)
	if d.dialect == SQLite {
		return operation(detached)
	}
	return d.onSide(ctx, d.aside, operation)
}

// onSide runs operation on a connection of the side pool, outside any transaction in ctx.
func (d *Database) onSide(ctx context.Context, side *sidePool, operation func(ctx context.Context) error) error {
	wait, cancel := context.WithTimeout(ctx, d.sideWait)
	connection, err := side.db.Conn(wait)
	cancel()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("%w: no connection for a %s within %s", model.ErrBusy, side.name, d.sideWait)
		}
		return err
	}
	defer func() { _ = connection.Close() }()
	detached := livewire.WithTransaction(ctx, nil) // the caller's transaction stays outside
	return operation(context.WithValue(detached, connectionKey{}, connection))
}

func (d *Database) wrap(executor Executor) Executor {
	if d.dialect == Postgres {
		return rebinding{executor}
	}
	return executor
}

// InTransaction runs operation in one transaction of its own, or inside the engine's when ctx carries
// one; operation's error rolls its own transaction back. The changes it touched are published when
// the outermost transaction commits.
func (d *Database) InTransaction(ctx context.Context, operation func(ctx context.Context) error) error {
	if transactionFrom(ctx) != nil {
		return operation(ctx)
	}
	transaction, err := d.begin(ctx, false)
	if err != nil {
		return err
	}
	if err := operation(withTransaction(ctx, transaction)); err != nil {
		return errors.Join(err, transaction.Rollback(context.WithoutCancel(ctx)))
	}
	return transaction.Commit(ctx)
}

// BeforeCommit runs work as the first step of the commit of the transaction in ctx: after every call of
// the unit of work, and before the fence, which work may not be made to wait behind. An error rolls the
// transaction back and is the commit's answer. A transaction that is rolled back drops the work unrun.
// Without a transaction it runs at once and its error is returned. For what no rollback could undo and
// still must not be answered as done when it fails: forgetting a credential in the vault.
func (d *Database) BeforeCommit(ctx context.Context, work func() error) error {
	if transaction := transactionFrom(ctx); transaction != nil {
		transaction.mutex.Lock()
		transaction.beforeCommit = append(transaction.beforeCommit, work)
		transaction.mutex.Unlock()
		return nil
	}
	return work()
}

// OnRollback runs work when the transaction in ctx does not commit, before it ends, the work
// registered last first; without a transaction never, since nothing is undone then. For what the transaction's rollback cannot undo
// itself: a credential filed in the vault under a claim the rollback takes back (review round 4,
// finding 2).
func (d *Database) OnRollback(ctx context.Context, work func()) {
	if transaction := transactionFrom(ctx); transaction != nil {
		transaction.mutex.Lock()
		transaction.onRollback = append(transaction.onRollback, work)
		transaction.mutex.Unlock()
	}
}

// Touch reports that a write changed tables: on the transaction in ctx, published when it commits,
// or at once without one.
func (d *Database) Touch(ctx context.Context, tables ...string) {
	if transaction := transactionFrom(ctx); transaction != nil {
		transaction.touch(tables...)
		return
	}
	d.feed.Publish(tables...)
}

// Now is the time a row records: UTC, at the microsecond PostgreSQL keeps, so a value reads back as
// it was written on both dialects.
func Now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

// SharedImported reports whether an installation's state was imported into this database for shared
// mode. A serve on files must not start on it: its files are not the state any more.
func (d *Database) SharedImported(ctx context.Context) (bool, error) {
	if d.pool == nil {
		return false, nil // shared mode is PostgreSQL's alone
	}
	var imported bool
	if err := d.pool.QueryRow(ctx, "SELECT imported_at IS NOT NULL FROM leadership").Scan(&imported); err != nil {
		return false, fmt.Errorf("database: shared state: %w", err)
	}
	return imported, nil
}
