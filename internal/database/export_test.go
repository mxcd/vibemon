package database

import "context"

// MigrateTo runs the migrations up to and including version, for a test of what a later one does to
// rows that are there.
func (d *Database) MigrateTo(ctx context.Context, version int64) error {
	provider, err := d.migrations()
	if err != nil {
		return err
	}
	_, err = provider.UpTo(ctx, version)
	return err
}

// FenceNow runs a commit's fence and leaves the transaction open: a process stopped before its commit.
func (t *Transaction) FenceNow(ctx context.Context) error { return t.fence(ctx) }
