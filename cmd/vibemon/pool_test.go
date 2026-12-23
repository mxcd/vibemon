package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/service"
)

// fakePool stands in for core's engine: accounts and runs in memory, the operations recorded. It
// holds no credential; a credential "bad" is refused as a dead one would be.
type fakePool struct {
	mutex      sync.Mutex
	accounts   []model.PoolAccount
	runs       []model.PoolRun
	order      map[string][]string
	logins     []string // the credential of every login filed, as the Pool received it
	refreshes  int
	filings    int
	filedBy    map[string]int    // account key -> the add that filed its entry
	filingIDs  map[string]string // account key -> the filing id, until the account is removed
	onChange   func()
	chartsAsOf time.Time
	// charts, when set, draws the rundown instead of the stand-in rows: core's engine, so a test
	// drives core's chart cache and history read (review round 6, finding 4).
	charts interface {
		Rundown(ctx context.Context, rangeID string, gauges []string, uses func(key string) bool) (*model.Rundown, error)
	}
}

func newFakePool(now time.Time) *fakePool {
	reset := now.Add(3 * time.Hour)
	weekly := now.Add(4 * 24 * time.Hour)
	usage := func(session, week float64) *model.Usage {
		return &model.Usage{Session: model.Gauge{Label: "Session", Percent: session, Severity: "normal", ResetsAt: &reset},
			Weekly: model.Gauge{Label: "Weekly", Percent: week, Severity: "normal", ResetsAt: &weekly}, FetchedAt: now}
	}
	return &fakePool{
		accounts: []model.PoolAccount{
			{Key: "11111111-1111-4111-8111-111111111111", Kind: model.KindClaude, Email: "team@example.com", Plan: "Max 20x",
				HasLogin: true, Rank: 1, Usage: usage(42, 61), LiveRuns: 1},
			{Key: "codex:ops@example.com", Kind: model.KindCodex, Email: "ops@example.com", Plan: "Pro", HasLogin: true, Rank: 1,
				Usage: usage(12, 30)},
		},
		runs: []model.PoolRun{{ID: "0d4f6c1e-8a53-4c0b-9a57-5f1d2a7be001", Account: "11111111-1111-4111-8111-111111111111",
			FirstAt: now.Add(-time.Hour), LastAt: now.Add(-time.Minute), InFlight: 1, Live: true,
			Usage: []model.RunUsage{{Model: "claude-opus-5-5", Billing: "list", Tokens: map[string]int64{"input": 1200, "output": 800},
				CostMicroUSD: map[string]int64{"input": 18000, "output": 60000}}}}},
		order:      map[string][]string{model.KindClaude: {"auto"}},
		chartsAsOf: now,
	}
}

func (p *fakePool) changed() {
	if p.onChange != nil {
		p.onChange()
	}
}

func (p *fakePool) Accounts() []model.PoolAccount {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	return slices.Clone(p.accounts)
}

func (p *fakePool) Runs() []model.PoolRun {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	return slices.Clone(p.runs)
}

func (p *fakePool) Rundown(ctx context.Context, rangeID string, gauges []string, uses func(key string) bool) (*model.Rundown, error) {
	if p.charts != nil {
		return p.charts.Rundown(ctx, rangeID, gauges, uses)
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	rundown := &model.Rundown{}
	for _, account := range p.accounts {
		if account.Usage == nil || !uses(account.Key) {
			continue
		}
		warn, critical := 34.8, 17.4
		resets := p.chartsAsOf.Add(3 * time.Hour)
		rundown.Rows = append(rundown.Rows, model.ChartRow{AccountKey: account.Key, Email: account.Email, Kind: account.Kind, Charts: []model.Chart{{
			ID: "chart-" + account.Key + "-session", Title: "5h window", Percent: account.Usage.Session.Percent,
			Lines: []string{"28,86 100,70 200,60 312,51"}, EndX: 312, EndY: 51, Ticks: []model.ChartTick{{X: 100, Label: "12:00"}, {X: 250, Label: "18:00"}},
			Schedule: &model.ChartSegment{X1: 200, Y1: 86, X2: 312, Y2: 6}, Pace: "1.2", PaceWord: "behind",
			ResetsAt: &resets, Since: p.chartsAsOf.Add(-24 * time.Hour).UnixMilli(), AsOf: p.chartsAsOf.UnixMilli(), WarnY: &warn, CriticalY: &critical,
		}}})
		// One pool per account here: the stand-in accounts are one of each kind.
		rundown.Pools = append(rundown.Pools, model.PoolChart{ID: "pool-" + account.Kind + "-weekly", Kind: account.Kind, Window: "weekly",
			Title: "Weekly", Available: 100 - account.Usage.Weekly.Percent, Budget: 100, BudgetLine: "44,22 944,22", NowX: 800,
			Bands: []model.PoolBand{{AccountKey: account.Key, Email: account.Email, Plan: account.Plan, Weight: 1,
				Available: 100 - account.Usage.Weekly.Percent, Points: "44,120 944,22 944,248 44,248"}},
			Ticks:   []model.ChartTick{{X: 300, Label: "12:00"}},
			Resets:  []model.PoolReset{{X: 900, At: p.chartsAsOf.Add(4 * 24 * time.Hour), AccountKey: account.Key, Email: account.Email, Window: "Weekly", Ahead: true, Frees: account.Usage.Weekly.Percent}},
			Columns: []model.PoolColumn{{X: 44, At: p.chartsAsOf.Add(-24 * time.Hour).UnixMilli(), Values: []float64{40}}, {X: 944, At: p.chartsAsOf.Add(7 * 24 * time.Hour).UnixMilli(), Values: []float64{100}}},
			Since:   p.chartsAsOf.Add(-24 * time.Hour).UnixMilli(), AsOf: p.chartsAsOf.UnixMilli(), Until: p.chartsAsOf.Add(7 * 24 * time.Hour).UnixMilli()})
	}
	return rundown, nil
}

func (p *fakePool) Refresh() {
	p.mutex.Lock()
	p.refreshes++
	p.mutex.Unlock()
}

// Filings gives each account an id that lasts until it is removed, as the vault does.
func (p *fakePool) Filings() ([]model.PoolFiling, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if p.filingIDs == nil {
		p.filingIDs = map[string]string{}
	}
	filings := make([]model.PoolFiling, 0, len(p.accounts))
	for _, account := range p.accounts {
		if p.filingIDs[account.Key] == "" {
			p.filingIDs[account.Key] = uuid.NewString()
		}
		filings = append(filings, model.PoolFiling{ID: p.filingIDs[account.Key], Key: account.Key, Kind: account.Kind, Name: account.Email,
			Ready: !account.NeedsReauth && account.BenchedUntil == nil})
	}
	return filings, nil
}

// add files the account after admit allowed it, as core does under vault.lock; its Undo puts back
// what the account replaced while the entry is still the one it filed.
func (p *fakePool) add(account model.PoolAccount, admit service.Admit) (*model.Filing, error) {
	p.mutex.Lock()
	defer p.changed()
	defer p.mutex.Unlock()
	index := slices.IndexFunc(p.accounts, func(held model.PoolAccount) bool { return held.Key == account.Key })
	if admit != nil {
		if err := admit(account.Key, index >= 0); err != nil {
			return nil, err
		}
	}
	p.filings++
	filing := p.filings
	if p.filedBy == nil {
		p.filedBy = map[string]int{}
	}
	filedBefore := p.filedBy[account.Key]
	p.filedBy[account.Key] = filing // marks the entry this add filed
	var before *model.PoolAccount
	if index >= 0 {
		before = new(p.accounts[index])
		p.accounts[index] = account
	} else {
		p.accounts = append(p.accounts, account)
	}
	undo := func() error {
		p.mutex.Lock()
		defer p.changed()
		defer p.mutex.Unlock()
		at := slices.IndexFunc(p.accounts, func(held model.PoolAccount) bool { return held.Key == account.Key })
		switch {
		case at < 0 || p.filedBy[account.Key] != filing:
			return errors.New("changed since the add")
		case before != nil:
			p.accounts[at] = *before
			p.filedBy[account.Key] = filedBefore
		default:
			p.accounts = slices.Delete(p.accounts, at, at+1)
			delete(p.filedBy, account.Key)
		}
		return nil
	}
	return &model.Filing{Key: account.Key, Undo: undo}, nil
}

// keyOfEmail is the key of the Claude account with the email, or a new one: core's findByEmail.
func (p *fakePool) keyOfEmail(email string, fresh string) string {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	for _, held := range p.accounts {
		if held.Kind == model.KindClaude && strings.EqualFold(held.Email, email) {
			return held.Key
		}
	}
	return fresh
}

func (p *fakePool) AddClaudeLogin(raw []byte, admit service.Admit) (*model.Filing, error) {
	if strings.Contains(string(raw), "bad") {
		return nil, model.Invalid("the login was refused: log in again")
	}
	key := fmt.Sprintf("22222222-2222-4222-8222-%012d", len(raw))
	p.noteLogin(raw)
	return p.add(model.PoolAccount{Key: key, Kind: model.KindClaude, Email: "login@example.com", HasLogin: true}, admit)
}

func (p *fakePool) noteLogin(raw []byte) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.logins = append(p.logins, string(raw))
}

func (p *fakePool) filedLogins() []string {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	return slices.Clone(p.logins)
}

func (p *fakePool) AddClaudeToken(email, token string, admit service.Admit) (*model.Filing, error) {
	if !strings.Contains(email, "@") || token == "bad" {
		return nil, model.Invalid("that does not look like a `claude setup-token` token (expected sk-ant-oat…)")
	}
	key := p.keyOfEmail(email, strings.ToLower(email))
	return p.add(model.PoolAccount{Key: key, Kind: model.KindClaude, Email: email, HasToken: true}, admit)
}

func (p *fakePool) AddAPIKey(kind, name, key string, budget float64, admit service.Admit) (*model.Filing, error) {
	vaultKey := "key:" + name
	if kind == model.KindCodex {
		vaultKey = "codex:key:" + name
	}
	return p.add(model.PoolAccount{Key: vaultKey, Kind: kind, Email: name, APIKey: true}, admit)
}

func (p *fakePool) AddCodexLogin(raw []byte, email string, admit service.Admit) (*model.Filing, error) {
	if email == "" {
		email = "codex@example.com"
	}
	p.noteLogin(raw)
	return p.add(model.PoolAccount{Key: "codex:" + email, Kind: model.KindCodex, Email: email, HasLogin: true}, admit)
}

func (p *fakePool) Remove(key string) error {
	p.mutex.Lock()
	defer p.changed()
	defer p.mutex.Unlock()
	for i, account := range p.accounts {
		if account.Key == key {
			p.accounts = slices.Delete(p.accounts, i, i+1)
			delete(p.filingIDs, key)
			return nil
		}
	}
	return errors.New("no such account")
}

func (p *fakePool) Order(kind string) []string {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	return slices.Clone(p.order[kind])
}

func (p *fakePool) SetOrder(kind string, keys []string) error {
	p.mutex.Lock()
	defer p.changed()
	defer p.mutex.Unlock()
	if kind == model.KindCodex && slices.Contains(keys, "auto") {
		return errors.New("auto is for Claude accounts")
	}
	p.order[kind] = slices.Clone(keys)
	return nil
}

func (p *fakePool) SetReserve(key string, percent float64, floor *float64) error {
	p.mutex.Lock()
	defer p.changed()
	defer p.mutex.Unlock()
	for i := range p.accounts {
		if p.accounts[i].Key == key {
			p.accounts[i].Reserve, p.accounts[i].ReserveMin = percent, percent
			if floor != nil && *floor < percent {
				p.accounts[i].ReserveMin = *floor
			}
			return nil
		}
	}
	return errors.New("no such account")
}
