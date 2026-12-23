package sharedstate

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/govengers/auth/seal"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mxcd/vibemon/internal/sharedstate/internal/sqlc"
	"github.com/mxcd/vibemon/internal/state"
)

// openRereadAfter is how long a login with a refresh of another process stays as read: its holder may
// still store a pair.
const openRereadAfter = 5 * time.Second

const uniqueViolation = "23505"

// login is a login as this process holds it.
type login struct {
	state.Login
	readAt time.Time
}

// loginData binds a sealed login to its account's row.
func loginData(key string) seal.AssociatedData {
	return seal.AssociatedData{Purpose: "state login", Table: "logins", Row: key}
}

// digest is what a refresh token is known by once it was stored or used; the token is random and long.
func digest(refreshToken string) string {
	sum := sha256.Sum256([]byte(refreshToken))
	return hex.EncodeToString(sum[:])
}

// digestColumn is a login's digest as stored: none without a refresh token, which is no credential, so
// that any number of logins may lack one.
func digestColumn(refreshToken string) pgtype.Text {
	if refreshToken == "" {
		return pgtype.Text{}
	}
	return pgtype.Text{String: digest(refreshToken), Valid: true}
}

// Login returns the login of the account, or fs.ErrNotExist.
func (s *Store) Login(key string) (state.Login, error) {
	ctx, cancel := call()
	defer cancel()
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.login(ctx, key)
}

// login answers from what is held, and reads when nothing is or another process's refresh may have
// changed it. The caller holds s.mutex.
func (s *Store) login(ctx context.Context, key string) (state.Login, error) {
	if held, ok := s.logins[key]; ok && (!held.Open || s.leading.now().Sub(held.readAt) < openRereadAfter) {
		held.Body = bytes.Clone(held.Body)
		return held.Login, nil
	}
	delete(s.logins, key)
	row, err := sqlc.New(s.pool).GetLogin(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return state.Login{}, fmt.Errorf("sharedstate: login of %s: %w", key, fs.ErrNotExist)
	}
	if err != nil {
		return state.Login{}, fmt.Errorf("sharedstate: login of %s: %w", key, err)
	}
	body, err := s.sealer.Open(loginData(key), row.Login)
	if err != nil {
		return state.Login{}, fmt.Errorf("sharedstate: login of %s: %w", key, err)
	}
	found := state.Login{
		Body: body, Generation: row.Generation,
		Rejected: row.RejectedGeneration.Valid && row.RejectedGeneration.Int64 == row.Generation,
		Open:     row.Attempt.Valid && !s.attempts[row.Attempt.String],
	}
	s.logins[key] = login{Login: found, readAt: s.leading.now()}
	found.Body = bytes.Clone(body)
	return found, nil
}

// FileLogin stores a login a person has signed in to.
func (s *Store) FileLogin(key string, body []byte, refreshToken string) error {
	ctx, cancel := call()
	defer cancel()
	sealed, err := s.sealer.Seal(loginData(key), body)
	if err != nil {
		return fmt.Errorf("sharedstate: login of %s: %w", key, err)
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	delete(s.logins, key)
	filed := digestColumn(refreshToken)
	return s.write(ctx, func(q *sqlc.Queries) error {
		row, err := q.LockLogin(ctx, key)
		held := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("sharedstate: login of %s: %w", key, err)
		}
		// the one already held: nothing changes. Without a refresh token the body tells.
		same := held && row.Digest == filed
		if same && !filed.Valid {
			current, err := s.sealer.Open(loginData(key), row.Login)
			if err != nil {
				return fmt.Errorf("sharedstate: login of %s: %w", key, err)
			}
			same = bytes.Equal(current, body)
		}
		if same {
			switch {
			case row.RejectedGeneration.Valid && row.RejectedGeneration.Int64 == row.Generation:
				return state.ErrRejected
			case row.Attempt.Valid:
				return state.ErrAttemptOpen
			}
			return nil
		}
		if filed.Valid {
			if err := refuseUsed(ctx, q, key, filed); err != nil {
				return err
			}
		}
		if held && row.Digest.Valid {
			if err := q.SpendLogin(ctx, row.Digest.String); err != nil {
				return fmt.Errorf("sharedstate: login of %s: %w", key, err)
			}
		}
		if err := q.PutLogin(ctx, sqlc.PutLoginParams{AccountKey: key, Login: sealed, Digest: filed}); err != nil {
			return fmt.Errorf("sharedstate: login of %s: %w", key, err)
		}
		return nil
	})
}

// refuseUsed refuses a refresh token that was used before or that another account holds.
func refuseUsed(ctx context.Context, q *sqlc.Queries, key string, filed pgtype.Text) error {
	spent, err := q.IsSpent(ctx, filed.String)
	if err != nil {
		return fmt.Errorf("sharedstate: login of %s: %w", key, err)
	}
	if spent {
		return state.ErrSpent
	}
	holder, err := q.GetLoginHolder(ctx, filed)
	if err == nil {
		return &state.HeldError{AccountKey: holder}
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("sharedstate: login of %s: %w", key, err)
	}
	return nil
}

// RemoveLogin removes the account's login, if there is one.
func (s *Store) RemoveLogin(key string) error {
	ctx, cancel := call()
	defer cancel()
	s.mutex.Lock()
	defer s.mutex.Unlock()
	delete(s.logins, key)
	return s.write(ctx, func(q *sqlc.Queries) error {
		if _, err := q.RemoveLogin(ctx, key); err != nil {
			return fmt.Errorf("sharedstate: login of %s: %w", key, err)
		}
		return nil
	})
}

// Refresh writes the attempt down, then sends the login, then ends the attempt: by storing the new
// pair, marking the login refused or leaving it alone for a while. Only this process ends it, also
// when it stops being active or the database is away; then Unsettled says so until it is done.
func (s *Store) Refresh(key string, send func(body []byte) (next []byte, refreshToken string, err error)) error {
	s.running.Add(1)
	defer s.running.Add(-1)
	begun, err := s.begin(key)
	if err != nil {
		return err
	}
	// Written down, but the time as the active one may have run out while it was: nothing is sent.
	if !s.Active() {
		s.settle(s.closing(begun, 0))
		return state.ErrNotActive
	}
	next, refreshToken, sendError := send(begun.body)
	if sendError != nil {
		rejected, wait := state.Judge(sendError)
		if rejected {
			s.settle(s.rejecting(begun))
		} else {
			s.settle(s.closing(begun, wait))
		}
		return sendError
	}
	if len(next) == 0 {
		s.settle(s.closing(begun, state.UnknownWait))
		return fmt.Errorf("sharedstate: refresh of %s: the call brought no login", key)
	}
	return s.keep(begun, next, refreshToken)
}

// attempt is one refresh this process has written down.
type attempt struct {
	key        string
	id         string
	generation int64
	digest     string // of the refresh token that is sent
	body       []byte
}

// begin writes the attempt down, for the generation this process holds.
func (s *Store) begin(key string) (attempt, error) {
	ctx, cancel := call()
	defer cancel()
	s.mutex.Lock()
	defer s.mutex.Unlock()
	held, err := s.login(ctx, key)
	if err != nil {
		return attempt{}, err
	}
	begun := attempt{key: key, id: rand.Text(), generation: held.Generation}
	var sealed string
	err = s.write(ctx, func(q *sqlc.Queries) error {
		row, err := q.BeginAttempt(ctx, sqlc.BeginAttemptParams{AccountKey: key, Generation: held.Generation, Attempt: begun.id, Holder: s.holder})
		if errors.Is(err, pgx.ErrNoRows) {
			return s.whyNot(ctx, q, key, held.Generation)
		}
		if err != nil {
			return fmt.Errorf("sharedstate: refresh of %s: %w", key, err)
		}
		sealed, begun.digest = row.Login, row.Digest.String
		return nil
	})
	if err != nil {
		// What is held is read again, except a pair that only this process has.
		if !s.unstored(key) {
			delete(s.logins, key)
		}
		// The commit may have happened: the attempt is closed by its id, and nothing was sent.
		if sealed != "" {
			s.attempts[begun.id] = true
			s.pend(s.closing(begun, 0))
		}
		return attempt{}, err
	}
	s.attempts[begun.id] = true
	if begun.body, err = s.sealer.Open(loginData(key), sealed); err != nil {
		s.pend(s.closing(begun, 0))
		return attempt{}, fmt.Errorf("sharedstate: login of %s: %w", key, err)
	}
	return begun, nil
}

// whyNot says why no attempt could begin for the generation.
func (s *Store) whyNot(ctx context.Context, q *sqlc.Queries, key string, generation int64) error {
	row, err := q.LockLogin(ctx, key)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("sharedstate: login of %s: %w", key, fs.ErrNotExist)
	case err != nil:
		return fmt.Errorf("sharedstate: refresh of %s: %w", key, err)
	case row.Generation != generation:
		return state.ErrChanged
	case !row.Digest.Valid: // nothing to refresh it with: a person has to sign in
		return state.ErrRejected
	case row.RejectedGeneration.Valid && row.RejectedGeneration.Int64 == row.Generation:
		return state.ErrRejected
	case row.Attempt.Valid:
		return state.ErrAttemptOpen
	}
	return state.ErrWaiting
}

// keep stores the new pair, and holds it until that has worked.
func (s *Store) keep(begun attempt, next []byte, refreshToken string) error {
	sealed, err := s.sealer.Seal(loginData(begun.key), next)
	if err != nil {
		s.settle(s.closing(begun, state.UnknownWait))
		return fmt.Errorf("sharedstate: login of %s: %w", begun.key, err)
	}
	stored := begun.digest
	if refreshToken != "" {
		stored = digest(refreshToken)
	}
	// The pair serves this process from now on, stored or not; but not over a login that was filed or
	// removed while the answer was out.
	s.mutex.Lock()
	if held, ok := s.logins[begun.key]; ok && held.Generation == begun.generation {
		s.logins[begun.key] = login{Login: state.Login{Body: bytes.Clone(next), Generation: begun.generation}, readAt: s.leading.now()}
	}
	s.mutex.Unlock()
	s.settle(&ending{attempt: begun.id, key: begun.key, pair: true, run: func(ctx context.Context) error {
		_, err := sqlc.New(s.pool).StoreLogin(ctx, sqlc.StoreLoginParams{
			AccountKey: begun.key, Generation: begun.generation, Attempt: begun.id, Login: sealed, Digest: stored,
		})
		// The new refresh token is another account's: that pair can never be stored, so the attempt
		// ends as one whose outcome is unknown.
		var refused *pgconn.PgError
		if errors.As(err, &refused) && refused.Code == uniqueViolation {
			return s.closing(begun, state.UnknownWait).run(ctx)
		}
		return err
	}})
	return nil
}

func (s *Store) closing(begun attempt, wait time.Duration) *ending {
	return &ending{attempt: begun.id, key: begun.key, run: func(ctx context.Context) error {
		_, err := sqlc.New(s.pool).CloseAttempt(ctx, sqlc.CloseAttemptParams{
			AccountKey: begun.key, Generation: begun.generation, Attempt: begun.id, WaitSeconds: wait.Seconds(),
		})
		return err
	}}
}

func (s *Store) rejecting(begun attempt) *ending {
	return &ending{attempt: begun.id, key: begun.key, run: func(ctx context.Context) error {
		_, err := sqlc.New(s.pool).RejectLogin(ctx, sqlc.RejectLoginParams{AccountKey: begun.key, Generation: begun.generation, Attempt: begun.id})
		return err
	}}
}
