package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
)

// HandoverServiceOptions configures the HandoverService; every field but Clock is required.
type HandoverServiceOptions struct {
	Pool              Pool
	AccountRepository *repository.AccountRepository
	HistoryRepository *repository.HistoryRepository
	AuditRepository   *repository.AuditRepository
	Clock             Clock
}

// HandoverService takes accounts a Mac hands over (plan, scope 3): into the vault through core, owned
// by the user who sent them, with their history in the database.
type HandoverService struct {
	pool     Pool
	accounts *repository.AccountRepository
	history  *repository.HistoryRepository
	audit    *repository.AuditRepository
	now      Clock
}

// NewHandoverService builds the service.
func NewHandoverService(options *HandoverServiceOptions) (*HandoverService, error) {
	if options == nil || options.Pool == nil || options.AccountRepository == nil || options.HistoryRepository == nil || options.AuditRepository == nil {
		return nil, errors.New("service: HandoverServiceOptions needs the Pool and the account, history and audit repositories")
	}
	return &HandoverService{pool: options.Pool, accounts: options.AccountRepository, history: options.HistoryRepository,
		audit: options.AuditRepository, now: clockOr(options.Clock)}, nil
}

// HandoverResult is what a handover filed.
type HandoverResult struct {
	Accounts []string
	Samples  int
}

// Import files the bundle. The accounts go into the vault first: once that answered, the Mac may
// forget them, so the ownership, the history and the audit entry that follow fail loudly but never
// undo the accounts.
func (s *HandoverService) Import(ctx context.Context, raw []byte) (*HandoverResult, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, err
	}
	handover, err := s.pool.ParseHandover(raw)
	if err != nil {
		return nil, errors.Join(model.ErrInvalid, err)
	}
	keys, err := s.pool.ImportHandover(handover)
	if err != nil {
		return nil, errors.Join(model.ErrInvalid, err)
	}
	now := s.now()
	for _, key := range keys {
		if _, err := s.accounts.Claim(ctx, key, who.UserID, now); err != nil {
			return nil, err
		}
	}
	added, err := s.history.Append(ctx, handover.History)
	if err != nil {
		return nil, fmt.Errorf("the accounts are filed, their history is not: %w", err)
	}
	parameters, _ := json.Marshal(map[string]any{"accounts": keys, "samples": added})
	actor := "apikey:" + who.KeyID
	if who.KeyID == "" {
		actor = "user:" + who.UserID
	}
	if err := s.audit.Write(ctx, &model.AuditEntry{ID: uuid.Must(uuid.NewV7()).String(), At: now, UserID: who.UserID, Actor: actor,
		RealActor: actor, Action: "handover", Parameters: string(parameters), Status: 200}); err != nil {
		return nil, err
	}
	return &HandoverResult{Accounts: keys, Samples: added}, nil
}
