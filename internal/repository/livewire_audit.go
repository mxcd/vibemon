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
	summary := auditnote.Take(ctx)
	if entry.Status >= 400 {
		summary = "tried to " + attempted(entry.Mutation) // nothing changed: the sentence of the change would be untrue
	}
	record := &model.AuditEntry{ID: uuid.Must(uuid.NewV7()).String(), At: database.Now(), Action: entry.Mutation,
		Parameters: string(parameters), Status: entry.Status, RequestID: entry.RequestID, Duration: entry.Duration,
		Summary: summary}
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

// attempted is what a refused mutation tried to do, for its audit sentence (review round 2, M).
func attempted(mutation string) string {
	if phrase, ok := map[string]string{
		"addAccount": "add an account", "removeAccount": "remove an account", "setReserve": "set a reserve",
		"shareAccount": "share an account", "unshareAccount": "take an account back", "setOrder": "set an order",
		"refreshUsage": "poll the accounts", "createApiKey": "issue an API key", "revokeApiKey": "revoke an API key",
		"setUserRole": "change a role", "setUserActive": "change who may sign in", "mintToken": "mint a lease token",
		"extendToken": "extend a lease token", "revokeToken": "revoke a lease token", "createLocalUser": "create a local user",
		"resetPassword": "reset a password", "changePassword": "change their password",
	}[mutation]; ok {
		return phrase
	}
	return mutation
}
