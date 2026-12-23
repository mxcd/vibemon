package sharedstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mxcd/vibemon/internal/sharedstate/internal/sqlc"
	"github.com/mxcd/vibemon/internal/state"
)

// importWait is how long an imported login is left alone: the old server may have been killed while
// it refreshed.
const importWait = 60 * time.Second

// Source is an installation with files, locked by its caller.
type Source interface {
	// Read returns what the installation holds.
	Read() (state.Snapshot, error)
	// Retire takes the files with a credential out of use; step is told after each change and its
	// error stops.
	Retire(step func(string) error) error
}

// Migrated reports whether the database holds the tables of the shared state. The database of an
// installation with files holds none before its first import.
func (s *Store) Migrated(ctx context.Context) (bool, error) {
	var there bool
	if err := s.pool.QueryRow(ctx, "SELECT to_regclass('leadership') IS NOT NULL").Scan(&there); err != nil {
		return false, fmt.Errorf("sharedstate: %w", err)
	}
	return there, nil
}

// ImportedAt reports when an import was completed; done is false before one.
func (s *Store) ImportedAt(ctx context.Context) (at time.Time, done bool, err error) {
	if migrated, err := s.Migrated(ctx); err != nil || !migrated {
		return at, false, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return at, false, fmt.Errorf("sharedstate: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	row, err := sqlc.New(tx).LockLeadership(ctx)
	if err != nil {
		return at, false, fmt.Errorf("sharedstate: %w", err)
	}
	return row.ImportedAt.Time, row.ImportedAt.Valid, nil
}

// ErrImported: an import was completed, and what is stored may be newer than the files.
var ErrImported = errors.New("an import was completed already")

// Import moves source into the database, once. It is repeated after any failure: until it completes,
// no process can become active, and a completed one is never repeated. With check everything is read
// and sealed and nothing is written, also on a database without the tables yet.
func (s *Store) Import(ctx context.Context, source Source, check bool) error {
	snapshot, err := source.Read()
	if err != nil {
		return err
	}
	sealed, err := s.sealSnapshot(snapshot)
	if err != nil {
		return err
	}
	if check {
		if migrated, err := s.Migrated(ctx); err != nil || !migrated {
			return err // without the tables there is nothing in the database to refuse for
		}
	}
	if err := s.replace(ctx, sealed, check); err != nil || check {
		return err
	}
	if err := s.step("replaced"); err != nil {
		return err
	}
	// From the first file retired on, no server on the files refreshes a login; only after the last
	// one may a replica.
	if err := source.Retire(s.step); err != nil {
		return err
	}
	if err := s.step("all retired"); err != nil {
		return err
	}
	return s.complete(ctx)
}

type sealedSnapshot struct {
	documents []sqlc.PutDocumentParams
	logins    []sqlc.PutLoginParams
	runs      []sqlc.PutRunParams
}

func (s *Store) sealSnapshot(snapshot state.Snapshot) (sealedSnapshot, error) {
	var sealed sealedSnapshot
	documents := map[string][]byte{}
	for name, body := range snapshot.Documents {
		documents[name] = body
	}
	if snapshot.Meter != nil {
		documents[documentMeter] = snapshot.Meter
	}
	for name, body := range documents {
		value, err := s.sealer.Seal(documentData(name), body)
		if err != nil {
			return sealed, fmt.Errorf("sharedstate: document %s: %w", name, err)
		}
		sealed.documents = append(sealed.documents, sqlc.PutDocumentParams{Name: name, Body: value})
	}
	for key, login := range snapshot.Logins {
		value, err := s.sealer.Seal(loginData(key), login.Body)
		if err != nil {
			return sealed, fmt.Errorf("sharedstate: login of %s: %w", key, err)
		}
		sealed.logins = append(sealed.logins, sqlc.PutLoginParams{AccountKey: key, Login: value, Digest: digestColumn(login.RefreshToken),
			WaitSeconds: pgtype.Float8{Float64: importWait.Seconds(), Valid: true}})
	}
	for id, body := range snapshot.Runs {
		sealed.runs = append(sealed.runs, sqlc.PutRunParams{ID: id, Body: string(body)})
	}
	return sealed, nil
}

// replace sets the phase to importing and writes the snapshot over whatever an earlier try left, in
// one transaction; with check it is rolled back after the refusals.
func (s *Store) replace(ctx context.Context, sealed sealedSnapshot, check bool) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("sharedstate: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := sqlc.New(tx)
	row, err := q.LockLeadership(ctx)
	if err != nil {
		return fmt.Errorf("sharedstate: %w", err)
	}
	switch {
	case row.ImportedAt.Valid:
		return ErrImported
	case row.Active:
		return errors.New("sharedstate: a replica is active on this database: stop it first")
	case row.Phase == "in use":
		if err := s.refuseAccounts(ctx, q); err != nil {
			return err
		}
	}
	if check {
		return nil
	}
	if err := errors.Join(q.StartImport(ctx), q.DeleteAllLogins(ctx), q.DeleteAllDocuments(ctx), q.DeleteAllRuns(ctx)); err != nil {
		return fmt.Errorf("sharedstate: import: %w", err)
	}
	for _, document := range sealed.documents {
		if err := q.PutDocument(ctx, document); err != nil {
			return fmt.Errorf("sharedstate: import document %s: %w", document.Name, err)
		}
	}
	for _, login := range sealed.logins {
		if err := q.PutLogin(ctx, login); err != nil {
			return fmt.Errorf("sharedstate: import login of %s: %w", login.AccountKey, err)
		}
	}
	for _, run := range sealed.runs {
		if err := q.PutRun(ctx, run); err != nil {
			return fmt.Errorf("sharedstate: import run %s: %w", run.ID, err)
		}
	}
	if err := s.commit(ctx, tx); err != nil {
		return fmt.Errorf("sharedstate: commit: %w", err)
	}
	return nil
}

// refuseAccounts refuses a database that was used with an account.
func (s *Store) refuseAccounts(ctx context.Context, q *sqlc.Queries) error {
	logins, err := q.ListLogins(ctx)
	if err != nil {
		return fmt.Errorf("sharedstate: %w", err)
	}
	accounts := map[string]json.RawMessage{}
	vault, err := s.readDocument(ctx, state.DocumentVault)
	if err != nil {
		return err
	}
	if !vault.missing {
		if err := json.Unmarshal(vault.body, &accounts); err != nil {
			return fmt.Errorf("sharedstate: the stored vault: %w", err)
		}
	}
	if len(logins) > 0 || len(accounts) > 0 {
		return errors.New("sharedstate: this database is in use and holds accounts: an import would replace them")
	}
	return nil
}

func (s *Store) complete(ctx context.Context) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("sharedstate: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := sqlc.New(tx)
	row, err := q.LockLeadership(ctx)
	if err != nil {
		return fmt.Errorf("sharedstate: %w", err)
	}
	if row.ImportedAt.Valid || row.Phase != "importing" {
		return errors.New("sharedstate: the import was changed by another run")
	}
	if err := q.CompleteImport(ctx); err != nil {
		return fmt.Errorf("sharedstate: %w", err)
	}
	if err := s.commit(ctx, tx); err != nil {
		return fmt.Errorf("sharedstate: commit: %w", err)
	}
	return nil
}
