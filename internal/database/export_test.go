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
