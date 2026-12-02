package database

import (
	"io/fs"
	"slices"
	"strings"
	"testing"
)

// Review round 2, K: both dialects number their migrations alike, so the next one is the same number
// in each folder; PostgreSQL's version 4 is a Go migration (the session tables) and SQLite's a no-op.
func TestMigrationsAreNumberedAlike(t *testing.T) {
	versions := func(dialect string) []string {
		entries, err := fs.ReadDir(migrations, "migrations/"+dialect)
		if err != nil {
			t.Fatal(err)
		}
		var numbers []string
		for _, entry := range entries {
			numbers = append(numbers, strings.SplitN(entry.Name(), "_", 2)[0])
		}
		return numbers
	}
	sqlite, postgres := versions("sqlite"), versions("postgres")
	postgres = append(postgres, "00004") // the Go migration in database.go
	slices.Sort(postgres)
	if !slices.Equal(sqlite, postgres) {
		t.Fatalf("sqlite %v, postgres %v", sqlite, postgres)
	}
}
