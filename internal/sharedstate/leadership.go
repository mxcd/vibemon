package sharedstate

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mxcd/vibemon/internal/sharedstate/internal/sqlc"
	"github.com/mxcd/vibemon/internal/state"
)

const (
	// RenewEvery is how often the active one renews its time, which the database sets to 10 s.
	RenewEvery = 2 * time.Second
	// stepDownAfter: an active process whose last renewal that succeeded began longer ago steps down
	// without asking, before another can take over.
	stepDownAfter = 7 * time.Second
	// slowRenewal: the database's time of a renewal longer under way than this is not taken over.
	slowRenewal = time.Second
	// tryFor bounds one try to become active: a connection that does not answer is dropped then. A win
	// whose answer was lost runs out by itself.
	tryFor = 5 * time.Second
)

// leading is what a process knows of its own time as the active one.
type leading struct {
	mutex   sync.Mutex
	clock   func() time.Time // this computer's; replaced by tests
	epoch   int64            // 0 until the process became active
	over    bool             // stepped down or handed over: a process is active once at most
	renewed time.Time        // when the last renewal that succeeded began
	// The database's time and the local instant it was measured at.
	databaseTime, measuredAt time.Time
	latest                   time.Time // the latest database's time given out
}

// now is this computer's time.
func (l *leading) now() time.Time {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return l.clock()
}

// Leadership is what the row says of the active one.
type Leadership struct {
	Phase    string // new, importing or in use
	Imported bool
	Epoch    int64
	Holder   string
	Address  string // where the active one takes passed requests
	Secret   string // proves the active one to who passes a request on
	Released int64  // the last epoch that was handed over by its holder
	// Gone is how long ago the active one's time ran out, negative while one is active.
	Gone time.Duration
}

// Leadership reads the row.
func (s *Store) Leadership(ctx context.Context) (Leadership, error) {
	row, err := sqlc.New(s.pool).ReadLeadership(ctx)
	if err != nil {
		return Leadership{}, fmt.Errorf("sharedstate: %w", err)
	}
	return Leadership{
		Phase: row.Phase, Imported: row.ImportedAt.Valid, Epoch: row.Epoch, Holder: row.Holder, Address: row.Address,
		Secret: row.Secret, Released: row.Released, Gone: time.Duration(row.GoneSeconds * float64(time.Second)),
	}, nil
}

// BecomeActive takes over if nobody is active, and says whether it did. A process that was active
// before answers state.ErrNotActive: it has to end. It first asks the database for its time, which
// is the clock of a process that wins: without a quick answer the try ends with an error and claims
// nothing.
func (s *Store) BecomeActive(ctx context.Context, address, secret string) (bool, error) {
	s.leading.mutex.Lock()
	was := s.leading.epoch != 0
	s.leading.mutex.Unlock()
	if was {
		return false, state.ErrNotActive
	}
	ctx, cancel := context.WithTimeout(ctx, tryFor)
	defer cancel()
	if err := s.readClock(ctx); err != nil {
		return false, err
	}
	began := s.leading.now()
	var row sqlc.BecomeActiveRow
	err := s.onRenewal(ctx, func(q *sqlc.Queries) (err error) {
		row, err = q.BecomeActive(ctx, sqlc.BecomeActiveParams{Holder: s.holder, Address: address, Secret: secret})
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("sharedstate: %w", err)
	}
	// Nothing read before is current: the one before may have written since.
	s.writes.Lock()
	clear(s.documents)
	s.writes.Unlock()
	s.mutex.Lock()
	clear(s.logins)
	s.mutex.Unlock()
	s.leading.mutex.Lock()
	defer s.leading.mutex.Unlock()
	s.leading.epoch = row.Epoch
	s.leading.measured(began, row.Now.Time)
	return true, nil
}

// readClock sets the clock from the database's time, or fails when the answer was not quick.
func (s *Store) readClock(ctx context.Context) error {
	began := s.leading.now()
	var now pgtype.Timestamptz
	err := s.onRenewal(ctx, func(q *sqlc.Queries) (err error) {
		now, err = q.ReadClock(ctx)
		return err
	})
	if err != nil {
		return fmt.Errorf("sharedstate: %w", err)
	}
	s.leading.mutex.Lock()
	defer s.leading.mutex.Unlock()
	if !s.leading.setClock(began, now.Time) {
		return fmt.Errorf("sharedstate: the database took more than %v to say its time", slowRenewal)
	}
	return nil
}

// onRenewal runs a statement on the connection of the renewals. One that did not answer is taken out
// of the pool at once: closing it can take as long as it did not answer, and the next try needs its
// place.
func (s *Store) onRenewal(ctx context.Context, statement func(*sqlc.Queries) error) error {
	conn, err := s.renewal.Acquire(ctx)
	if err != nil {
		return err
	}
	err = statement(sqlc.New(conn))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		dropped := conn.Hijack()
		go func() {
			closing, cancel := context.WithTimeout(context.Background(), tryFor)
			defer cancel()
			_ = dropped.Close(closing)
		}()
		return err
	}
	conn.Release()
	return err
}

// measured records a renewal that began at began and the database's time it answered.
func (l *leading) measured(began, databaseTime time.Time) {
	l.renewed = began
	l.setClock(began, databaseTime)
}

// setClock takes over the database's time answered to a statement that began at began, unless the
// answer was so long under way that nobody knows when the database gave it.
func (l *leading) setClock(began, databaseTime time.Time) bool {
	took := l.clock().Sub(began)
	if took > slowRenewal {
		return false
	}
	l.databaseTime, l.measuredAt = databaseTime, began.Add(took/2)
	return true
}

// Renew extends the time of the active one; state.ErrNotActive when it is over. Another error leaves
// the process active until Active says otherwise.
func (s *Store) Renew(ctx context.Context) error {
	epoch, active := s.activeEpoch()
	if !active {
		return state.ErrNotActive
	}
	s.leading.mutex.Lock()
	began := s.leading.clock()
	s.leading.mutex.Unlock()
	ctx, cancel := context.WithTimeout(ctx, stepDownAfter-RenewEvery)
	defer cancel()
	var now pgtype.Timestamptz
	err := s.onRenewal(ctx, func(q *sqlc.Queries) (err error) {
		now, err = q.StayActive(ctx, epoch)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		s.StepDown()
		return state.ErrNotActive
	}
	if err != nil {
		return fmt.Errorf("sharedstate: %w", err)
	}
	s.leading.mutex.Lock()
	defer s.leading.mutex.Unlock()
	s.leading.measured(began, now.Time)
	return nil
}

// Keep renews every RenewEvery until ctx ends, and answers state.ErrNotActive when the process is
// not active any more.
func (s *Store) Keep(ctx context.Context) error {
	ticker := time.NewTicker(RenewEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if errors.Is(s.Renew(ctx), state.ErrNotActive) {
			return state.ErrNotActive
		}
	}
}

// Active reports whether this process may act as the active one, by its own clocks and without the
// database. Once false it stays false.
func (s *Store) Active() bool {
	_, active := s.activeEpoch()
	return active
}

func (s *Store) activeEpoch() (int64, bool) {
	l := &s.leading
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.epoch == 0 || l.over {
		return l.epoch, false
	}
	now := l.clock()
	// The monotonic clock stands still while the computer sleeps, the wall clock can be set back:
	// whichever says more has passed.
	if max(now.Sub(l.renewed), now.Round(0).Sub(l.renewed.Round(0))) > stepDownAfter {
		l.over = true
	}
	return l.epoch, !l.over
}

// Epoch is the number of this process's time as the active one, 0 before it.
func (s *Store) Epoch() int64 {
	epoch, _ := s.activeEpoch()
	return epoch
}

// StepDown ends this process's time as the active one, for itself only.
func (s *Store) StepDown() {
	s.leading.mutex.Lock()
	defer s.leading.mutex.Unlock()
	s.leading.over = true
}

// HandOver ends this process's time as the active one in the database too, so that the next one
// does not wait for it to run out.
func (s *Store) HandOver(ctx context.Context) error {
	epoch := s.Epoch()
	s.StepDown()
	if _, err := sqlc.New(s.renewal).HandOver(ctx, epoch); err != nil {
		return fmt.Errorf("sharedstate: %w", err)
	}
	return nil
}

// Now is the database's time as measured at the last renewal, carried on by this computer's clock,
// so that what has expired for one replica has expired for the next. It never goes back. Before the
// first measurement it is this computer's time.
func (s *Store) Now() time.Time {
	l := &s.leading
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.databaseTime.IsZero() {
		return l.clock()
	}
	if now := l.databaseTime.Add(l.clock().Sub(l.measuredAt)).UTC(); now.After(l.latest) {
		l.latest = now
	}
	return l.latest
}
