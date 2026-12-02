package main

import (
	"context"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/model"
)

// Review round 1, finding 7 (proof P10): a poll's append while a mutation holds SQLite's write lock
// returns at once, and the writer stores the sample once the lock is free.
func TestHistoryAppendNeverWaitsForAMutation(t *testing.T) {
	app := startTestApplication(t, "")
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	history := startDatabaseHistory(ctx, app.database, app.repositories.history)
	sample := model.UsageSample{Account: "codex:x@example.com", At: time.Now().UTC().Truncate(time.Microsecond), Gauges: map[string]float64{"Session": 1}}
	var waited time.Duration
	err := app.database.InTransaction(context.Background(), func(ctx context.Context) error {
		start := time.Now()
		if err := history.Append([]model.UsageSample{sample}); err != nil {
			return err
		}
		waited = time.Since(start)
		return nil
	})
	if err != nil || waited > time.Second {
		t.Fatalf("the append inside the transaction: %v, waited %s", err, waited)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		stored, err := history.Since(context.Background(), time.Now().Add(-time.Hour))
		if err == nil && len(stored) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sample never reached the database: %v, %v", stored, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	<-history.done
}
