package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/govengers/livewire"

	"github.com/mxcd/vibemon/internal/model"
)

// Transaction is one unit of work's transaction: livewire's engine begins it through Begin, the
// repositories run on it through Executor, and the tables they touched reach the change feed when
// it commits, never when it rolls back (the triggers' rule on PostgreSQL, plan D4).
type Transaction struct {
	database *Database
	tx       *sql.Tx
	executor Executor
	writes   bool // on PostgreSQL a transaction that is not read only: fenced at its commit

	mutex        sync.Mutex
	touched      map[string]struct{}
	beforeCommit []func() error
	onRollback   []func()
}

// Begin begins the engine's transaction (livewire.Transactor): a read is READ ONLY and, on
// PostgreSQL, REPEATABLE READ, as livewire's own adapter does (D45 there).
func (d *Database) Begin(ctx context.Context, details livewire.TransactionDetails) (livewire.Transaction, error) {
	return d.begin(ctx, details.ReadOnly)
}

func (d *Database) begin(ctx context.Context, readOnly bool) (*Transaction, error) {
	if readOnly && d.dialect == SQLite {
		// No BEGIN: every SQLite transaction is IMMEDIATE (the write lock), and a read must not wait
		// behind a write. Its statements run on their own, each a consistent snapshot under WAL.
		return &Transaction{database: d, executor: d.db, touched: map[string]struct{}{}}, nil
	}
	var options *sql.TxOptions
	if readOnly {
		options = &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	}
	var tx *sql.Tx
	var err error
	if connection, ok := ctx.Value(connectionKey{}).(*sql.Conn); ok {
		tx, err = connection.BeginTx(ctx, options) // on the reserved connection: no wait for the pool
	} else {
		tx, err = d.db.BeginTx(ctx, options)
	}
	if err != nil {
		return nil, err
	}
	return &Transaction{database: d, tx: tx, executor: d.wrap(tx), writes: !readOnly && d.dialect == Postgres,
		touched: map[string]struct{}{}}, nil
}

// fenceStatement holds the leadership row of the own epoch until the commit, so no other process
// becomes active in between. The timeout, for this transaction alone, ends the hold of a process that
// is stopped before it commits.
const fenceStatement = `SELECT set_config('idle_in_transaction_session_timeout', '3s', true) FROM leadership
	WHERE epoch = $1 AND until > clock_timestamp() FOR SHARE`

// fence refuses the commit of a writing transaction of a process whose time as the active one is over,
// with model.ErrBusy: one stopped for long enough wakes up after another has taken over, and its
// writes would undo that one's. It is the last statement and not the first: a transaction can last as
// long as a provider's answer, and the hold would keep the active one from renewing.
func (t *Transaction) fence(ctx context.Context) error {
	if !t.writes || t.database.epoch == nil {
		return nil
	}
	epoch := t.database.epoch()
	if epoch == 0 {
		return nil // not active yet: the migrations and the start
	}
	var timeout string
	err := t.tx.QueryRowContext(ctx, fenceStatement, epoch).Scan(&timeout)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: this process is not the active one any more", model.ErrBusy)
	}
	if err != nil {
		return fmt.Errorf("database: leadership: %w", err)
	}
	return nil
}

// Commit runs the work registered for before it, commits, and then publishes the touched tables.
// Work or a commit that fails runs the rollback work, one that succeeds drops it, so a Rollback
// after it (a deferred one) undoes nothing that committed.
func (t *Transaction) Commit(ctx context.Context) error {
	if err := t.prepare(); err != nil {
		return errors.Join(err, t.Rollback(context.WithoutCancel(ctx)))
	}
	if t.tx != nil {
		if err := t.fence(ctx); err != nil {
			return errors.Join(err, t.Rollback(context.WithoutCancel(ctx)))
		}
		if err := t.tx.Commit(); err != nil {
			t.undo()
			return err
		}
	}
	t.mutex.Lock()
	tables := slices.Sorted(maps.Keys(t.touched))
	t.onRollback = nil
	t.mutex.Unlock()
	t.database.feed.Publish(tables...)
	return nil
}

// prepare runs the work registered for before the commit, in its order and once; the first error ends it.
func (t *Transaction) prepare() error {
	t.mutex.Lock()
	work := t.beforeCommit
	t.beforeCommit = nil
	t.mutex.Unlock()
	for _, run := range work {
		if err := run(); err != nil {
			return err
		}
	}
	return nil
}

// Rollback runs the rollback work and then rolls back, so on SQLite the work runs while the
// transaction still holds the write lock and no other writer comes in between; a transaction that
// already ended is no error.
func (t *Transaction) Rollback(context.Context) error {
	t.undo()
	if t.tx == nil {
		return nil
	}
	if err := t.tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return err
	}
	return nil
}

// undo runs the rollback work once, the last registered first: two adds of one key in a batch are
// put back in the order that restores what the first one found (review round 6, finding 2).
func (t *Transaction) undo() {
	t.mutex.Lock()
	work := t.onRollback
	t.onRollback = nil
	t.mutex.Unlock()
	for i := len(work) - 1; i >= 0; i-- {
		work[i]()
	}
}

// Handle is what the engine puts into the unit of work's context: the transaction itself, whose
// exported surface has no way to end it but the engine's.
func (t *Transaction) Handle() any { return t }

func (t *Transaction) touch(tables ...string) {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	for _, table := range tables {
		t.touched[table] = struct{}{}
	}
}

// transactionFrom is the engine's transaction in ctx, or one InTransaction began.
func transactionFrom(ctx context.Context) *Transaction {
	transaction, _ := livewire.TransactionFrom(ctx).(*Transaction)
	return transaction
}

func withTransaction(ctx context.Context, transaction *Transaction) context.Context {
	return livewire.WithTransaction(ctx, transaction)
}
