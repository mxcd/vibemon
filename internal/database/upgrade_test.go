package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/testdatabase"
)

// A database of version 6 keeps its keys and leases as they were: none becomes pooled or gets a
// pool.
func TestUpgradeFromVersion6(t *testing.T) {
	for dialect, options := range map[string]func(t *testing.T) *database.Options{
		"sqlite": func(t *testing.T) *database.Options {
			return &database.Options{SQLitePath: t.TempDir() + "/vibemon.db"}
		},
		"postgres": func(t *testing.T) *database.Options { return &database.Options{URL: testdatabase.PostgresURL(t)} },
	} {
		t.Run(dialect, func(t *testing.T) {
			ctx := context.Background()
			db, err := database.Open(ctx, options(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if err := db.MigrateTo(ctx, 6); err != nil {
				t.Fatal(err)
			}
			run := func(statement string, arguments ...any) {
				t.Helper()
				if _, err := db.Executor(ctx).ExecContext(ctx, statement, arguments...); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
			now := time.Now().UTC().Truncate(time.Microsecond)
			run(`INSERT INTO users (id, issuer, subject, email, name, role, active, created_at, updated_at)
				VALUES ('00000000-0000-0000-0000-000000000001', 'i', 's', 'ada@example.com', 'Ada', 'user', TRUE, ?, ?)`, now, now)
			run(`INSERT INTO api_keys (id, user_id, name, scopes, secret_hash, created_at)
				VALUES ('0123456789abcdef0123456789abcdef', '00000000-0000-0000-0000-000000000001', 'k', 'lease', 'h', ?)`, now)
			for id, until := range map[string]time.Time{
				"00000000000000000000000000000001": now.Add(time.Hour),
				"00000000000000000000000000000002": now.Add(-time.Hour),
			} {
				run(`INSERT INTO lease_tokens (id, user_id, label, secret_hash, created_at, lease_until)
					VALUES (?, '00000000-0000-0000-0000-000000000001', 'l', 'h', ?, ?)`, id, now, until)
			}

			if err := db.Migrate(ctx); err != nil {
				t.Fatal(err)
			}

			var pooled, leases, withPool int
			err = db.Executor(ctx).QueryRowContext(ctx, `SELECT
				(SELECT count(*) FROM api_keys WHERE pooled),
				(SELECT count(*) FROM lease_tokens),
				(SELECT count(*) FROM lease_tokens WHERE pool_id IS NOT NULL)`).Scan(&pooled, &leases, &withPool)
			if err != nil || pooled != 0 || leases != 2 || withPool != 0 {
				t.Fatalf("pooled keys %d, leases %d, of them with a pool %d, %v", pooled, leases, withPool, err)
			}
		})
	}
}
