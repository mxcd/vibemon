package repository

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/govengers/livewire"

	"github.com/mxcd/vibemon/internal/auditnote"
	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
)

// LivewireAuditStore is the engine's audit store (livewire.AuditStore) on the audit log: one entry
// per mutation, in the mutation's transaction when it commits (ARC-002 puts such an adapter here).
type LivewireAuditStore struct {
	audit *AuditRepository
}

// NewLivewireAuditStore builds the store on the audit repository.
func NewLivewireAuditStore(audit *AuditRepository) (*LivewireAuditStore, error) {
	if audit == nil {
		return nil, errors.New("repository: NewLivewireAuditStore needs the AuditRepository")
	}
	return &LivewireAuditStore{audit: audit}, nil
}

// Write records the engine's entry: who (the key or session, and the real actor behind an
// impersonation), the mutation, its parameters (never its body), the answer and how long it took.
func (s *LivewireAuditStore) Write(ctx context.Context, entry *livewire.AuditEntry) error {
	parameters, err := json.Marshal(entry.Parameters)
	if err != nil {
		parameters = []byte("{}")
	}
	record := &model.AuditEntry{ID: uuid.Must(uuid.NewV7()).String(), At: database.Now(), Action: entry.Mutation,
		Parameters: string(parameters), Status: entry.Status, RequestID: entry.RequestID, Duration: entry.Duration,
		Summary: auditnote.Take(ctx)}
	if identity := entry.Identity; identity != nil {
		record.Actor, record.RealActor = livewire.OwnerKey(identity), livewire.OwnerKey(identity.Real())
		if identity.UserID != uuid.Nil {
			record.UserID = identity.UserID.String()
		}
	}
	if record.Actor == "" {
		record.Actor, record.RealActor = "anonymous", "anonymous"
	}
	return s.audit.Write(ctx, record)
}

var _ livewire.AuditStore = (*LivewireAuditStore)(nil)
