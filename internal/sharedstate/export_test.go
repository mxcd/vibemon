package sharedstate

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// SetClock replaces this computer's clock.
func (s *Store) SetClock(clock func() time.Time) {
	s.leading.mutex.Lock()
	defer s.leading.mutex.Unlock()
	s.leading.clock = clock
}

// SetCommit replaces what commits a write's transaction.
func (s *Store) SetCommit(commit func(context.Context, pgx.Tx) error) { s.commit = commit }

// SetReach replaces what stands between an ending and the database.
func (s *Store) SetReach(reach func(context.Context) error) { s.reach = reach }

// StopSettling leaves every retry to the test's calls of Settle.
func (s *Store) StopSettling() {
	s.stop()
	<-s.settled
}

// SetImportStep replaces what an import tells of each change.
func (s *Store) SetImportStep(step func(string) error) { s.step = step }
