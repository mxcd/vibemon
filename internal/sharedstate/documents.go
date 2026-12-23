package sharedstate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/govengers/auth/seal"
	"github.com/jackc/pgx/v5"

	"github.com/mxcd/vibemon/internal/sharedstate/internal/sqlc"
)

// document is what is stored under a name; missing: nothing.
type document struct {
	body    []byte
	missing bool
}

// documentData binds a sealed document to its row.
func documentData(name string) seal.AssociatedData {
	return seal.AssociatedData{Purpose: "state document", Table: "documents", Row: name}
}

// Read returns the document, or fs.ErrNotExist.
func (s *Store) Read(name string) ([]byte, error) {
	ctx, cancel := call()
	defer cancel()
	s.writes.Lock()
	defer s.writes.Unlock()
	held, ok := s.documents[name]
	if !ok {
		var err error
		if held, err = s.readDocument(ctx, name); err != nil {
			return nil, err
		}
		s.documents[name] = held
	}
	if held.missing {
		return nil, fmt.Errorf("sharedstate: document %s: %w", name, fs.ErrNotExist)
	}
	return bytes.Clone(held.body), nil
}

func (s *Store) readDocument(ctx context.Context, name string) (document, error) {
	sealed, err := sqlc.New(s.pool).GetDocument(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return document{missing: true}, nil
	}
	if err != nil {
		return document{}, fmt.Errorf("sharedstate: document %s: %w", name, err)
	}
	body, err := s.sealer.Open(documentData(name), sealed)
	if err != nil {
		return document{}, fmt.Errorf("sharedstate: document %s: %w", name, err)
	}
	return document{body: body}, nil
}

// Write replaces the document. After a failure, of which the database may have kept the write, the
// next Read asks again.
func (s *Store) Write(name string, body []byte) error {
	ctx, cancel := call()
	defer cancel()
	s.writes.Lock()
	defer s.writes.Unlock()
	delete(s.documents, name)
	if err := s.write(ctx, func(q *sqlc.Queries) error { return s.putDocument(ctx, q, name, body) }); err != nil {
		return err
	}
	s.documents[name] = document{body: bytes.Clone(body)}
	return nil
}

func (s *Store) putDocument(ctx context.Context, q *sqlc.Queries, name string, body []byte) error {
	sealed, err := s.sealer.Seal(documentData(name), body)
	if err != nil {
		return fmt.Errorf("sharedstate: document %s: %w", name, err)
	}
	if err := q.PutDocument(ctx, sqlc.PutDocumentParams{Name: name, Body: sealed}); err != nil {
		return fmt.Errorf("sharedstate: document %s: %w", name, err)
	}
	return nil
}
