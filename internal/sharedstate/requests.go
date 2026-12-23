package sharedstate

import (
	"context"
	"errors"
	"fmt"

	"github.com/govengers/auth/seal"
	"github.com/jackc/pgx/v5"

	"github.com/mxcd/vibemon/internal/sharedstate/internal/sqlc"
	"github.com/mxcd/vibemon/internal/state"
)

// documentMeter holds the spend and the lease batches; SaveRuns writes it with the runs.
const documentMeter = "meter"

// Runs returns every run, the meter's document and the requests of earlier active processes. Only
// the active one asks.
func (s *Store) Runs() (map[string][]byte, []byte, []state.Request, error) {
	ctx, cancel := call()
	defer cancel()
	epoch, active := s.activeEpoch()
	if !active {
		return nil, nil, nil, state.ErrNotActive
	}
	s.runs.Lock()
	defer s.runs.Unlock()
	queries := sqlc.New(s.pool)
	rows, err := queries.ListRuns(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("sharedstate: runs: %w", err)
	}
	runs := make(map[string][]byte, len(rows))
	for _, row := range rows {
		runs[row.ID] = []byte(row.Body)
	}
	meter, err := s.meter(ctx, queries)
	if err != nil {
		return nil, nil, nil, err
	}
	sent, err := queries.ListEarlierRequests(ctx, epoch)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("sharedstate: requests: %w", err)
	}
	earlier := make([]state.Request, 0, len(sent))
	for _, row := range sent {
		request := state.Request{ID: row.ID, RunID: row.RunID, UserID: row.UserID, AccountKey: row.AccountKey, StartedAt: row.StartedAt.Time.UTC()}
		if row.Result.Valid {
			request.Result = []byte(row.Result.String)
		}
		earlier = append(earlier, request)
	}
	return runs, meter, earlier, nil
}

func (s *Store) meter(ctx context.Context, queries *sqlc.Queries) ([]byte, error) {
	sealed, err := queries.GetDocument(ctx, documentMeter)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("sharedstate: meter: %w", err)
	}
	body, err := s.sealer.Open(meterData(), sealed)
	if err != nil {
		return nil, fmt.Errorf("sharedstate: meter: %w", err)
	}
	return body, nil
}

func meterData() seal.AssociatedData { return documentData(documentMeter) }

// SaveRuns stores the changes of the runs, the meter and the taken-in requests in one step. A nil
// meter leaves the stored one.
func (s *Store) SaveRuns(changed map[string][]byte, gone []string, meter []byte, ended []string) error {
	ctx, cancel := call()
	defer cancel()
	s.runs.Lock()
	defer s.runs.Unlock()
	return s.write(ctx, func(q *sqlc.Queries) error {
		for id, body := range changed {
			if err := q.PutRun(ctx, sqlc.PutRunParams{ID: id, Body: string(body)}); err != nil {
				return fmt.Errorf("sharedstate: runs: %w", err)
			}
		}
		if len(gone) > 0 {
			if err := q.DeleteRuns(ctx, gone); err != nil {
				return fmt.Errorf("sharedstate: runs: %w", err)
			}
		}
		if meter != nil {
			if err := s.putDocument(ctx, q, documentMeter, meter); err != nil {
				return err
			}
		}
		if len(ended) > 0 {
			if err := q.DeleteRequests(ctx, ended); err != nil {
				return fmt.Errorf("sharedstate: requests: %w", err)
			}
		}
		return nil
	})
}

// Dispatch writes the request and its run down, in one statement that does nothing unless this
// process is the active one. Unless it answers nil the request is not to be sent.
func (s *Store) Dispatch(request state.Request, run []byte) error {
	ctx, cancel := call()
	defer cancel()
	epoch, active := s.activeEpoch()
	if !active {
		return state.ErrNotActive
	}
	s.runs.Lock()
	defer s.runs.Unlock()
	written, err := sqlc.New(s.pool).Dispatch(ctx, sqlc.DispatchParams{
		Epoch: epoch, ID: request.ID, RunID: request.RunID, UserID: request.UserID, AccountKey: request.AccountKey, Run: string(run),
	})
	if err != nil {
		return fmt.Errorf("sharedstate: dispatch: %w", err)
	}
	if written == 0 {
		s.StepDown()
		return state.ErrNotActive
	}
	return nil
}

// Finish records what a request used, for the next active process to take in. It is kept and tried
// again while the database is away (see Unsettled), so it answers no error.
func (s *Store) Finish(requestID string, result []byte) error {
	text := string(result)
	s.settle(&ending{run: func(ctx context.Context) error {
		_, err := sqlc.New(s.pool).FinishRequest(ctx, sqlc.FinishRequestParams{ID: requestID, Result: text})
		return err
	}})
	return nil
}
