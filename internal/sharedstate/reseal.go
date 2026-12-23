package sharedstate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mxcd/vibemon/internal/sharedstate/internal/sqlc"
)

// Stored is everything that is sealed, opened.
type Stored struct {
	Documents map[string][]byte // the meter included
	Logins    map[string][]byte // by account key
	Runs      map[string][]byte // by id; they are not sealed
}

// Inspect reads and opens the whole stored state, for a replica to prove that it could take over: a
// missing key or a row that does not open is an error.
func (s *Store) Inspect(ctx context.Context) (Stored, error) {
	queries := sqlc.New(s.pool)
	documents, err := queries.ListDocuments(ctx)
	if err != nil {
		return Stored{}, fmt.Errorf("sharedstate: %w", err)
	}
	logins, err := queries.ListLogins(ctx)
	if err != nil {
		return Stored{}, fmt.Errorf("sharedstate: %w", err)
	}
	runs, err := queries.ListRuns(ctx)
	if err != nil {
		return Stored{}, fmt.Errorf("sharedstate: %w", err)
	}
	stored := Stored{Documents: map[string][]byte{}, Logins: map[string][]byte{}, Runs: map[string][]byte{}}
	for _, row := range runs {
		stored.Runs[row.ID] = []byte(row.Body)
	}
	for _, row := range documents {
		if stored.Documents[row.Name], err = s.sealer.Open(documentData(row.Name), row.Body); err != nil {
			return Stored{}, fmt.Errorf("sharedstate: document %s: %w", row.Name, err)
		}
	}
	for _, row := range logins {
		if stored.Logins[row.AccountKey], err = s.sealer.Open(loginData(row.AccountKey), row.Login); err != nil {
			return Stored{}, fmt.Errorf("sharedstate: login of %s: %w", row.AccountKey, err)
		}
	}
	return stored, nil
}

// OldestAttempt is how long the oldest open refresh attempt has been open, 0 with none. One that stays
// open holds its login back from every refresh.
func (s *Store) OldestAttempt(ctx context.Context) (time.Duration, error) {
	seconds, err := sqlc.New(s.pool).OldestOpenAttempt(ctx)
	if err != nil {
		return 0, fmt.Errorf("sharedstate: %w", err)
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

// Reseal seals again what is not under the first key, and answers whether the other keys can go:
// nothing is left under them and no refresh is open, whose holder could still store under an old key.
func (s *Store) Reseal(ctx context.Context) (retirable bool, err error) {
	// Before the rows are read: an attempt that is closed by now has stored what it will store.
	open, err := sqlc.New(s.pool).CountOpenAttempts(ctx)
	if err != nil {
		return false, fmt.Errorf("sharedstate: %w", err)
	}
	s.writes.Lock()
	defer s.writes.Unlock()
	s.runs.Lock() // the meter is a document too
	defer s.runs.Unlock()
	s.mutex.Lock()
	defer s.mutex.Unlock()
	moved := true
	var failures []error
	err = s.write(ctx, func(q *sqlc.Queries) error {
		documents, err := q.ListDocuments(ctx)
		if err != nil {
			return fmt.Errorf("sharedstate: %w", err)
		}
		for _, row := range documents {
			sealed, changed, err := s.sealer.Reseal(documentData(row.Name), row.Body)
			if err != nil {
				failures = append(failures, fmt.Errorf("sharedstate: document %s: %w", row.Name, err))
			} else if changed {
				if err := q.PutDocument(ctx, sqlc.PutDocumentParams{Name: row.Name, Body: sealed}); err != nil {
					return fmt.Errorf("sharedstate: document %s: %w", row.Name, err)
				}
			}
		}
		logins, err := q.ListLogins(ctx)
		if err != nil {
			return fmt.Errorf("sharedstate: %w", err)
		}
		for _, row := range logins {
			sealed, changed, err := s.sealer.Reseal(loginData(row.AccountKey), row.Login)
			if err != nil {
				failures = append(failures, fmt.Errorf("sharedstate: login of %s: %w", row.AccountKey, err))
			} else if changed {
				// An old holder may store its pair meanwhile: then this changes nothing.
				rows, err := q.ResealLogin(ctx, sqlc.ResealLoginParams{AccountKey: row.AccountKey, Login: sealed, Previous: row.Login})
				if err != nil {
					return fmt.Errorf("sharedstate: login of %s: %w", row.AccountKey, err)
				}
				moved = moved && rows == 1
			}
		}
		return nil
	})
	if err := errors.Join(err, errors.Join(failures...)); err != nil {
		return false, err
	}
	return moved && open == 0, nil
}
