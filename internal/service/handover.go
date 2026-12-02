package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/mxcd/vibemon/internal/actor"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
)

// HandoverServiceOptions configures the HandoverService; every field but Clock is required.
type HandoverServiceOptions struct {
	Pool              Pool
	AccountRepository *repository.AccountRepository
	UserRepository    *repository.UserRepository
	HistoryRepository *repository.HistoryRepository
	AuditRepository   *repository.AuditRepository
	UnitOfWork        UnitOfWork
	Clock             Clock
}

// HandoverService takes accounts a Mac hands over (plan D14, review round 1): into the vault through
// core, only accounts the user may write, the new ones owned by the user, with their history.
type HandoverService struct {
	pool       Pool
	accounts   *repository.AccountRepository
	users      *repository.UserRepository
	history    *repository.HistoryRepository
	audit      *repository.AuditRepository
	unitOfWork UnitOfWork
	now        Clock
}

// NewHandoverService builds the service.
func NewHandoverService(options *HandoverServiceOptions) (*HandoverService, error) {
	if options == nil || options.Pool == nil || options.AccountRepository == nil || options.UserRepository == nil ||
		options.HistoryRepository == nil || options.AuditRepository == nil || options.UnitOfWork == nil {
		return nil, errors.New("service: HandoverServiceOptions needs the Pool, the UnitOfWork and the account, user, history and audit repositories")
	}
	return &HandoverService{pool: options.Pool, accounts: options.AccountRepository, users: options.UserRepository,
		history: options.HistoryRepository, audit: options.AuditRepository, unitOfWork: options.UnitOfWork, now: clockOr(options.Clock)}, nil
}

// HandoverReceipt is what the server tells the Mac once its vault holds the accounts. The steps after
// the vault (ownership, history, audit) never undo it; their failures are reported, not answered as
// an error, since the Mac must forget the accounts the vault holds either way.
type HandoverReceipt struct {
	Transfer       string
	Accounts       []model.HandoverFiled
	Samples        int
	OwnershipError string
	HistoryError   string
	AuditError     string
}

// Import files the bundle: every key the vault holds already must be the acting user's (or the
// user an admin; an account without an owner is the admins'), else the whole bundle is refused and
// nothing is written. The new keys are claimed for the user, and only the bundle's own accounts get
// its history.
func (s *HandoverService) Import(ctx context.Context, raw []byte) (*HandoverReceipt, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, err
	}
	handover, err := s.pool.ParseHandover(raw)
	if err != nil {
		return nil, model.Invalid(err.Error())
	}
	if !who.Admin {
		handover.Reserves = nil // reserves rank every user's runs: an admin's to set (plan D8)
	}
	// The owners are read on a connection reserved before vault.lock is taken: under the lock nothing
	// waits for the pool, which mutations holding vault.lock's waiters may have emptied (review round 2, J).
	var filing *model.HandoverFiling
	err = s.unitOfWork.WithConnection(ctx, func(ctx context.Context) error {
		var err error
		filing, err = s.pool.ImportHandover(handover, s.mayReplace(ctx, who))
		return err
	})
	if err != nil {
		return nil, err
	}
	// The vault holds the accounts: from here on nothing is undone and the client's cancellation no
	// longer stops anything.
	ctx = context.WithoutCancel(ctx)
	receipt := &HandoverReceipt{Transfer: filing.Transfer, Accounts: filing.Accounts}
	now := s.now()
	for _, key := range filing.New {
		if err := claimFresh(ctx, s.accounts, key, who.UserID, now); err != nil {
			receipt.OwnershipError = "the accounts are held, owning them failed: an admin owns them now"
		}
	}
	inBundle := map[string]bool{}
	for _, filed := range filing.Accounts {
		inBundle[filed.Key] = true
	}
	var samples []model.UsageSample
	for _, sample := range handover.History {
		if inBundle[sample.Account] {
			samples = append(samples, sample)
		}
	}
	if receipt.Samples, err = s.history.Append(ctx, samples); err != nil {
		receipt.HistoryError = "the accounts are held, their history is not"
	}
	keys := make([]string, 0, len(filing.Accounts))
	for _, filed := range filing.Accounts {
		keys = append(keys, filed.Key)
	}
	parameters, _ := json.Marshal(map[string]any{"accounts": keys, "samples": receipt.Samples})
	actor := "apikey:" + who.KeyID
	if who.KeyID == "" {
		actor = "user:" + who.UserID
	}
	if err := s.audit.Write(ctx, &model.AuditEntry{ID: uuid.Must(uuid.NewV7()).String(), At: now, UserID: who.UserID, Actor: actor,
		RealActor: actor, Action: "handover", Parameters: string(parameters), Summary: handoverSummary(len(keys)), Status: 200}); err != nil {
		receipt.AuditError = "the accounts are held, the audit entry is missing"
	}
	return receipt, nil
}

// HeldBy answers which of the keys the vault holds from the handover transfer, what a Mac asks after
// a handover whose answer it never got: an entry an earlier handover filed never reads as held by
// this one (review round 2, C). The transfer id, known to the sending Mac alone, is the proof.
func (s *HandoverService) HeldBy(ctx context.Context, transfer string, keys []string) ([]string, error) {
	if _, err := acting(ctx); err != nil {
		return nil, err
	}
	if len(keys) > 1000 {
		return nil, model.Invalid("at most 1000 keys at once")
	}
	if len(transfer) < 16 {
		return nil, model.Invalid("the handover's transfer id is needed")
	}
	held, err := s.pool.HeldBy(transfer, keys)
	if err != nil {
		return nil, err
	}
	var answer []string
	for _, key := range keys {
		if held[key] {
			answer = append(answer, key)
		}
	}
	return answer, nil
}

// mayReplace is the admission of a handover: a key the vault holds is written only as writableBy
// allows; a new key is claimed once the vault holds it.
func (s *HandoverService) mayReplace(ctx context.Context, who actor.Actor) Admit {
	return func(key string, exists bool) error {
		if !exists {
			return nil
		}
		return writableBy(ctx, s.accounts, s.users, who, key)
	}
}

func handoverSummary(accounts int) string {
	if accounts == 1 {
		return "handed one account over from a Mac"
	}
	return fmt.Sprintf("handed %d accounts over from a Mac", accounts)
}
