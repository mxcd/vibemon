package database

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"sync"

	"github.com/govengers/livewire"
)

// Transaction is one unit of work's transaction: livewire's engine begins it through Begin, the
// repositories run on it through Executor, and the tables they touched reach the change feed when
// it commits, never when it rolls back (the triggers' rule on PostgreSQL, plan D4).
type Transaction struct {
	database *Database
	tx       *sql.Tx
	executor Executor

	mutex       sync.Mutex
	touched     map[string]struct{}
	afterCommit []func()
	onRollback  []func()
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
	return &Transaction{database: d, tx: tx, executor: d.wrap(tx), touched: map[string]struct{}{}}, nil
}

// Commit commits and then publishes the touched tables. A commit that fails runs the rollback work,
// one that succeeds drops it, so a Rollback after it (a deferred one) undoes nothing that committed.
func (t *Transaction) Commit(context.Context) error {
	if t.tx != nil {
		if err := t.tx.Commit(); err != nil {
			t.undo()
			return err
		}
	}
	t.mutex.Lock()
	tables := slices.Sorted(maps.Keys(t.touched))
	after := t.afterCommit
	t.onRollback = nil
	t.mutex.Unlock()
	t.database.feed.Publish(tables...)
	for _, run := range after {
		run()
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
