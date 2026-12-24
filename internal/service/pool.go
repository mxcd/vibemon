package service

import (
	"context"
	"errors"
	"log"
	"slices"
	"strings"

	"github.com/mxcd/vibemon/internal/actor"
	"github.com/mxcd/vibemon/internal/auditnote"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository"
)

// Pool is vibemon serve's engine as the service uses it: the accounts and runs as the last poll and
// the proxy left them, and the account operations of the CLI. *core.Serve is the one main passes;
// it holds the credentials, the service only decides who may touch which account (plan D8).
type Pool interface {
	Filer
	Accounts() []model.PoolAccount
	Runs() []model.PoolRun
	// Rundown draws the charts and pools of the accounts uses names.
	Rundown(ctx context.Context, rangeID string, gauges []string, uses func(key string) bool) (*model.Rundown, error)
	Refresh()
	AddClaudeLogin(raw []byte, admit Admit) (*model.Filing, error)
	AddClaudeToken(email, token string, admit Admit) (*model.Filing, error)
	AddAPIKey(kind, name, key string, budget float64, admit Admit) (*model.Filing, error)
	AddCodexLogin(raw []byte, email string, admit Admit) (*model.Filing, error)
	Remove(key string) error
	Order(kind string) []string
	SetOrder(kind string, keys []string) error
	SetReserve(key string, percent float64, floor *float64) error
}

// Admit is what the Pool asks, under vault.lock and before it writes a vault key, whether the write
// may go ahead (core.Admit). Its refusal comes back from the Pool's call as it is.
type Admit = func(key string, exists bool) error

// PoolServiceOptions configures the PoolService; every field but Clock is required.
type PoolServiceOptions struct {
	Pool              Pool
	AccountRepository *repository.AccountRepository
	UserRepository    *repository.UserRepository
	UnitOfWork        UnitOfWork
	// NamedPoolRepository keeps which named pools an account is in.
	NamedPoolRepository *repository.NamedPoolRepository
	Clock               Clock
}

// PoolService shows each user the accounts they may use and lets owners and admins change them.
type PoolService struct {
	pool       Pool
	accounts   *repository.AccountRepository
	users      *repository.UserRepository
	unitOfWork UnitOfWork
	named      *repository.NamedPoolRepository
	now        Clock
}

// NewPoolService builds the service.
func NewPoolService(options *PoolServiceOptions) (*PoolService, error) {
	if options == nil || options.Pool == nil || options.AccountRepository == nil || options.UserRepository == nil || options.UnitOfWork == nil || options.NamedPoolRepository == nil {
		return nil, errors.New("service: PoolServiceOptions needs the Pool, the AccountRepository, the UserRepository, the NamedPoolRepository and the UnitOfWork")
	}
	return &PoolService{pool: options.Pool, accounts: options.AccountRepository, users: options.UserRepository,
		unitOfWork: options.UnitOfWork, named: options.NamedPoolRepository, now: clockOr(options.Clock)}, nil
}

// access is who owns and who shares every account, read once per call.
type access struct {
	who    actor.Actor
	owners map[string]string   // account key -> owner's user id
	shares map[string][]string // account key -> user ids
}

func (s *PoolService) access(ctx context.Context) (*access, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, err
	}
	owners, err := s.accounts.Owners(ctx)
	if err != nil {
		return nil, err
	}
	shares, err := s.accounts.Shares(ctx)
	if err != nil {
		return nil, err
	}
	a := &access{who: who, owners: map[string]string{}, shares: map[string][]string{}}
	for _, owner := range owners {
		a.owners[owner.AccountKey] = owner.UserID
	}
	for _, share := range shares {
		a.shares[share.AccountKey] = append(a.shares[share.AccountKey], share.UserID)
	}
	return a, nil
}

// uses: an admin uses every account, a user the ones they own and the ones shared with them.
func (a *access) uses(key string) bool {
	return a.who.Admin || a.owners[key] == a.who.UserID || slices.Contains(a.shares[key], a.who.UserID)
}

// manages: the owner, or an admin; an account without an owner is the admins'.
func (a *access) manages(key string) bool {
	return a.who.Admin || a.owners[key] != "" && a.owners[key] == a.who.UserID
}

// Overview is what the dashboard's main view shows: the accounts the acting user may use, with who
// owns them and, for those they manage, who they are shared with; the runs on those accounts and the
// acting user's own; the order lists as far as they name visible accounts. An account's named pools are
// shown to those who manage it, a run's pool to admins and the run's user, a run's account to those who
// may see the account.
func (s *PoolService) Overview(ctx context.Context) (*model.Overview, error) {
	a, err := s.access(ctx)
	if err != nil {
		return nil, err
	}
	pools, err := s.poolsOfAccounts(ctx)
	if err != nil {
		return nil, err
	}
	overview := &model.Overview{}
	visible := map[string]bool{}
	for _, account := range s.pool.Accounts() {
		if !a.uses(account.Key) {
			continue
		}
		visible[account.Key] = true
		account.OwnerID = a.owners[account.Key]
		if a.manages(account.Key) {
			account.SharedWith = slices.Clone(a.shares[account.Key])
			account.Pools = pools[account.Key]
		}
		overview.Accounts = append(overview.Accounts, account)
	}
	for _, run := range s.pool.Runs() {
		if a.who.Admin || visible[run.Account] || run.UserID == a.who.UserID {
			if !a.who.Admin && !visible[run.Account] {
				run.Account = "" // a pooled key reaches accounts its user does not see
			}
			if !a.who.Admin && run.UserID != a.who.UserID {
				run.Pool = ""
			}
			overview.Runs = append(overview.Runs, run)
		}
	}
	keep := func(keys []string) []string {
		var shown []string
		for _, key := range keys {
			if key == "auto" || visible[key] {
				shown = append(shown, key)
			}
		}
		return shown
	}
	overview.Order, overview.CodexOrder = keep(s.pool.Order(model.KindClaude)), keep(s.pool.Order(model.KindCodex))
	return overview, nil
}

// poolsOfAccounts is the names of each account's named pools, by account key. Without any account in a
// pool the vault is not read.
func (s *PoolService) poolsOfAccounts(ctx context.Context) (map[string][]string, error) {
	members, err := s.named.Members(ctx)
	if err != nil || len(members) == 0 {
		return nil, err
	}
	pools, err := s.named.List(ctx)
	if err != nil {
		return nil, err
	}
	filings, err := s.pool.Filings()
	if err != nil {
		return nil, err
	}
	of := map[string][]string{}
	for _, filing := range filings {
		for _, pool := range pools {
			if slices.ContainsFunc(members, func(m model.PoolMember) bool { return m.PoolID == pool.ID && m.AccountID == filing.ID }) {
				of[filing.Key] = append(of[filing.Key], pool.Name)
			}
		}
	}
	return of, nil
}

// forgetFromPools takes the account under key out of every named pool, and with it every row whose
// filing the vault holds no more (removed on the command line, say).
func (s *PoolService) forgetFromPools(ctx context.Context, key string) error {
	members, err := s.named.Members(ctx)
	if err != nil || len(members) == 0 {
		return err
	}
	filings, err := s.pool.Filings()
	if err != nil {
		return err
	}
	stays := map[string]bool{}
	for _, filing := range filings {
		if filing.Key != key {
			stays[filing.ID] = true
		}
	}
	for _, member := range members {
		if !stays[member.AccountID] {
			if err := s.named.ForgetAccount(ctx, member.AccountID); err != nil {
				return err
			}
		}
	}
	return nil
}

// Rundown is the charts of the accounts the acting user may use, and the pools of those accounts.
func (s *PoolService) Rundown(ctx context.Context, rangeID string, gauges []string) (*model.Rundown, error) {
	a, err := s.access(ctx)
	if err != nil {
		return nil, err
	}
	return s.pool.Rundown(ctx, rangeID, gauges, a.uses)
}

// UsableAccounts is the keys of the accounts the user may send model requests with: what an API
// key's runs are placed on (plan D9). An admin uses every account (nil: no restriction).
func (s *PoolService) UsableAccounts(ctx context.Context, userID string) (map[string]bool, error) {
	user, err := s.users.Get(ctx, userID)
	if err != nil {
		return nil, err
	}
	if !user.Active {
		return map[string]bool{}, nil
	}
	if user.Role == model.RoleAdmin {
		return nil, nil
	}
	a, err := s.access(actor.WithUser(ctx, userID, false))
	if err != nil {
		return nil, err
	}
	usable := map[string]bool{}
	for key, owner := range a.owners {
		if owner == userID {
			usable[key] = true
		}
	}
	for key, users := range a.shares {
		if slices.Contains(users, userID) {
			usable[key] = true
		}
	}
	return usable, nil
}

// The ways an account comes in, each one of the CLI's.
const (
	MethodLogin = "login" // a Claude Code .credentials.json, or codex's auth.json
	MethodToken = "token" // a claude setup-token
	MethodKey   = "key"   // an API key
)

// AddAccountInput is an account to add: its kind, how it comes in, the credential, and the email
// (a setup-token's account, or the ChatGPT login it must be) or name (an API key's) with its
// monthly budget in US dollars (0 none).
type AddAccountInput struct {
	Kind       string
	Method     string
	Credential string
	Email      string
	Name       string
	BudgetUSD  float64
}

// AddAccount files the credential in the vault, through the CLI's own functions. Under vault.lock,
// before anything is written, an existing account may be written only by its owner or an admin (an
// account without an owner is the admins'), and a new one is claimed for the acting user in the same
// step (review round 1, finding 2).
func (s *PoolService) AddAccount(ctx context.Context, input AddAccountInput) (*model.PoolAccount, error) {
	who, err := acting(ctx)
	if err != nil {
		return nil, err
	}
	credential := strings.TrimSpace(input.Credential)
	if credential == "" {
		return nil, model.Invalid("the credential is empty")
	}
	if input.Method == MethodKey && input.BudgetUSD < 0 {
		return nil, model.Invalid("a budget is not negative")
	}
	var written []string // existing keys the write reaches: its account and every entry it merges
	var key string
	// The owners are read and a new key claimed under vault.lock, through Exclusive: on PostgreSQL the
	// claim commits before vault.lock is released, not with this mutation's transaction after it, so an
	// admin's write that waits for the lock finds the key the user's (the window left after review
	// round 3).
	err = s.unitOfWork.Exclusive(ctx, func(claimContext context.Context) error {
		admit := func(key string, exists bool) error {
			if !exists {
				return claimFresh(claimContext, s.unitOfWork, s.accounts, key, who.UserID, s.now())
			}
			if err := writableBy(claimContext, s.accounts, s.users, who, key); err != nil {
				return err
			}
			written = append(written, key)
			return nil
		}
		var filing *model.Filing
		var err error
		switch {
		case input.Kind == model.KindClaude && input.Method == MethodLogin:
			filing, err = s.pool.AddClaudeLogin([]byte(credential), admit)
		case input.Kind == model.KindClaude && input.Method == MethodToken:
			filing, err = s.pool.AddClaudeToken(input.Email, credential, admit)
		case input.Kind == model.KindCodex && input.Method == MethodLogin:
			filing, err = s.pool.AddCodexLogin([]byte(credential), input.Email, admit)
		case input.Method == MethodKey && (input.Kind == model.KindClaude || input.Kind == model.KindCodex):
			filing, err = s.pool.AddAPIKey(input.Kind, input.Name, credential, input.BudgetUSD, admit)
		default:
			err = model.Invalid("unknown kind or method")
		}
		if err != nil {
			return err
		}
		key = filing.Key
		// On SQLite the claim and the drop of leftover rows are the mutation's own transaction's: when
		// that does not commit, the vault gets back what this add replaced, before another writer comes
		// in (review rounds 4 and 5, finding 2). On PostgreSQL the claim committed on its own and
		// claimContext carries no transaction, so nothing is registered.
		if filing.Undo != nil {
			s.unitOfWork.OnRollback(claimContext, func() {
				if err := filing.Undo(); err != nil {
					log.Printf("vibemon serve: put back what the add of %s replaced, after its rollback: %v", key, err)
				}
			})
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, merged := range written {
		if merged != key { // a token-only entry the login absorbed: its rows go with it
			if err := s.accounts.Forget(ctx, merged); err != nil {
				return nil, err
			}
		}
	}
	account := model.PoolAccount{Key: key, Kind: input.Kind, Email: input.Email}
	if input.Method == MethodKey {
		account.Email, account.APIKey = input.Name, true
	}
	named := account.Email
	if named == "" {
		named = s.emailOf(key)
	}
	auditnote.Note(ctx, "added the %s account %s (%s)", kindLabel(input.Kind), named, methodLabel(input.Method))
	if owner, err := s.accounts.Owner(ctx, key); err == nil {
		account.OwnerID = owner.UserID
	}
	return &account, nil
}

// RemoveAccount forgets an account the acting user manages, with its owner, its shares and its place
// in the named pools, and its credential.
//
// The vault forgets it right before the commit (BeforeCommit), after the rows, the audit entry and every
// later call of the same transaction: a transaction that rolls back keeps the credential, and a vault
// that refuses, because this process is not the active one any more or because it did not answer, fails
// the commit and keeps the rows, so a removal that is answered as done left no credential behind. The
// rows go first: who adds the same account meanwhile waits for them and keeps the new ownership. When
// the commit itself fails afterwards the credential is gone, which is what was asked for; rows without
// an account are left, and the next add (claimFresh) and removal (forgetFromPools) drop them.
func (s *PoolService) RemoveAccount(ctx context.Context, key string) error {
	if err := s.mustManage(ctx, key); err != nil {
		return err
	}
	return s.unitOfWork.InTransaction(ctx, func(ctx context.Context) error {
		if err := s.accounts.Forget(ctx, key); err != nil {
			return err
		}
		if err := s.forgetFromPools(ctx, key); err != nil {
			return err
		}
		auditnote.Note(ctx, "removed the account %s", s.emailOf(key))
		return s.unitOfWork.BeforeCommit(ctx, func() error { return s.pool.Remove(key) })
	})
}

// SetReserve keeps a share of an account out of the pool; admins only, since it ranks every user's
// runs (plan D8, review round 1, finding 28).
// floor, when given, is what the reserve runs down to (core's keep).
func (s *PoolService) SetReserve(ctx context.Context, key string, percent float64, floor *float64) error {
	if percent < 0 || percent > 100 {
		return model.Invalid("a reserve is 0 to 100 percent")
	}
	if floor != nil && (*floor < 0 || *floor > 100) {
		return model.Invalid("a reserve's minimum is 0 to 100 percent")
	}
	who, err := acting(ctx)
	if err != nil {
		return err
	}
	if !who.Admin {
		return model.ErrForbidden
	}
	if !s.exists(key) {
		return model.ErrNotFound
	}
	switch {
	case percent == 0:
		auditnote.Note(ctx, "removed the reserve of %s", s.emailOf(key))
	case floor != nil && *floor < percent:
		auditnote.Note(ctx, "kept %g %% of %s in reserve, running down to %g %%", percent, s.emailOf(key), *floor)
	default:
		auditnote.Note(ctx, "kept %g %% of %s in reserve", percent, s.emailOf(key))
	}
	return s.pool.SetReserve(key, percent, floor)
}

// SetOrder stores a kind's order; admins only, since it ranks every user's runs.
func (s *PoolService) SetOrder(ctx context.Context, kind string, keys []string) error {
	who, err := acting(ctx)
	if err != nil {
		return err
	}
	if !who.Admin {
		return model.ErrForbidden
	}
	if err := s.pool.SetOrder(kind, keys); err != nil {
		if errors.Is(err, model.ErrBusy) {
			return err
		}
		return model.Invalid(err.Error())
	}
	names := make([]string, 0, len(keys))
	for _, key := range keys {
		names = append(names, s.emailOf(key))
	}
	auditnote.Note(ctx, "set the %s order: %s", kindLabel(kind), strings.Join(names, ", "))
	return nil
}

// Refresh polls every account now.
func (s *PoolService) Refresh(ctx context.Context) error {
	if _, err := acting(ctx); err != nil {
		return err
	}
	s.pool.Refresh()
	auditnote.Note(ctx, "polled every account")
	return nil
}

// Share lets another user use an account the acting user manages.
func (s *PoolService) Share(ctx context.Context, key, userID string) error {
	if err := s.mustManage(ctx, key); err != nil {
		return err
	}
	a, err := s.access(ctx)
	if err != nil {
		return err
	}
	if a.owners[key] == userID {
		return model.Invalid("the owner uses the account already")
	}
	user, err := s.users.Get(ctx, userID)
	if err != nil {
		return err
	}
	auditnote.Note(ctx, "shared %s with %s", s.emailOf(key), displayOf(user))
	_, err = s.accounts.Share(ctx, &model.AccountShare{AccountKey: key, UserID: userID, CreatedBy: a.who.UserID, CreatedAt: s.now()})
	return err
}

// Unshare takes an account the acting user manages from a user.
func (s *PoolService) Unshare(ctx context.Context, key, userID string) error {
	if err := s.mustManage(ctx, key); err != nil {
		return err
	}
	if user, err := s.users.Get(ctx, userID); err == nil {
		auditnote.Note(ctx, "took %s back from %s", s.emailOf(key), displayOf(user))
	}
	return s.accounts.Unshare(ctx, key, userID)
}

func (s *PoolService) mustManage(ctx context.Context, key string) error {
	a, err := s.access(ctx)
	if err != nil {
		return err
	}
	if !s.exists(key) {
		return model.ErrNotFound
	}
	if !a.manages(key) {
		if a.uses(key) {
			return model.ErrForbidden
		}
		return model.ErrNotFound // an account the user may not see does not exist for them
	}
	return nil
}

func (s *PoolService) exists(key string) bool {
	return slices.ContainsFunc(s.pool.Accounts(), func(account model.PoolAccount) bool { return account.Key == key })
}

// emailOf is the account's email as the pool shows it, the key when the pool does not know it yet.
func (s *PoolService) emailOf(key string) string {
	if key == "auto" {
		return "auto"
	}
	for _, account := range s.pool.Accounts() {
		if account.Key == key {
			return account.Email
		}
	}
	return key
}

func kindLabel(kind string) string {
	if kind == model.KindCodex {
		return "Codex"
	}
	return "Claude"
}

func methodLabel(method string) string {
	switch method {
	case MethodToken:
		return "setup-token"
	case MethodKey:
		return "API key"
	}
	return "login"
}

// displayOf names a user in an audit sentence.
func displayOf(user *model.User) string {
	if user.Name != "" {
		return user.Name
	}
	return user.Email
}
