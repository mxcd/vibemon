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
type Options struct {
	URL        string
	SQLitePath string
}

// Database is the open database with the change feed every write reports to.
type Database struct {
	dialect Dialect
	db      *sql.DB
	pool    *pgxpool.Pool // PostgreSQL only, under db
	feed    *ChangeFeed
}

// Open opens the database the options name; it does not migrate it.
func Open(ctx context.Context, options *Options) (*Database, error) {
	if options == nil || options.URL == "" && options.SQLitePath == "" {
		return nil, errors.New("database: Options needs a URL or a SQLitePath")
	}
	if options.URL != "" {
		return openPostgres(ctx, options.URL)
	}
	return openSQLite(ctx, options.SQLitePath)
}

func openPostgres(ctx context.Context, url string) (*Database, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("database: open PostgreSQL: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("database: reach PostgreSQL: %w", err)
	}
	return &Database{dialect: Postgres, db: stdlib.OpenDBFromPool(pool), pool: pool, feed: NewChangeFeed()}, nil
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

// Dialect is the SQL the database speaks.
func (d *Database) Dialect() Dialect { return d.dialect }

// Feed is the change feed every write reports to, for the livewire engine.
func (d *Database) Feed() *ChangeFeed { return d.feed }

// PostgresPool is the pgx pool under a PostgreSQL database, for the session backend; nil on SQLite.
func (d *Database) PostgresPool() *pgxpool.Pool { return d.pool }

// Ping checks the database answers, for readiness.
func (d *Database) Ping(ctx context.Context) error { return d.db.PingContext(ctx) }

// Close closes the database.
func (d *Database) Close() error {
	err := d.db.Close()
	if d.pool != nil {
		d.pool.Close()
	}
	return err
}

// Migrate runs every migration of the dialect that has not run yet. On PostgreSQL a session lock
// keeps two servers starting together from migrating at once (DAT-005).
func (d *Database) Migrate(ctx context.Context) error {
	directory, err := fs.Sub(migrations, "migrations/"+string(d.dialect))
	if err != nil {
		return err
	}
	dialect := goose.DialectSQLite3
	options := []goose.ProviderOption{}
	if d.dialect == Postgres {
		dialect = goose.DialectPostgres
		locker, err := lock.NewPostgresSessionLocker()
		if err != nil {
			return err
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
		return fmt.Errorf("database: migrations: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("database: migrate: %w", err)
	}
	return nil
}

// Executor runs statements: the sqlc DBTX method set.
type Executor interface {
	ExecContext(ctx context.Context, query string, arguments ...any) (sql.Result, error)
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
	QueryContext(ctx context.Context, query string, arguments ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, arguments ...any) *sql.Row
}

// Executor is the engine's transaction when ctx carries one, else the connection WithConnection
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
// connection of its own, outside any transaction in ctx, whose statements commit one by one, so a
// claim is visible before the caller releases vault.lock and not only when a mutation's transaction
// commits after it. Either way operation waits for no pool connection, and the database is reached
// before any lock operation takes.
func (d *Database) Exclusive(ctx context.Context, operation func(ctx context.Context) error) error {
	if d.dialect == SQLite {
		return d.InTransaction(ctx, operation)
	}
	connection, err := d.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = connection.Close() }()
	detached := livewire.WithTransaction(ctx, nil) // the mutation's transaction stays outside
	return operation(context.WithValue(detached, connectionKey{}, connection))
}

// WithConnection runs operation with one connection of the pool reserved for it: what operation reads
// while it holds a lock others wait for under a connection of their own (vault.lock) needs no second
// connection then (review round 2, J). Inside a transaction it is the transaction's.
func (d *Database) WithConnection(ctx context.Context, operation func(ctx context.Context) error) error {
	if transactionFrom(ctx) != nil || ctx.Value(connectionKey{}) != nil {
		return operation(ctx)
	}
	connection, err := d.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = connection.Close() }()
	return operation(context.WithValue(ctx, connectionKey{}, connection))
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

// AfterCommit runs work once the transaction in ctx committed, never when it rolls back; without a
// transaction at once. For what no rollback could undo: forgetting a credential in the vault (review
// round 1, finding 26).
func (d *Database) AfterCommit(ctx context.Context, work func()) {
	if transaction := transactionFrom(ctx); transaction != nil {
		transaction.mutex.Lock()
		transaction.afterCommit = append(transaction.afterCommit, work)
		transaction.mutex.Unlock()
		return
	}
	work()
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
