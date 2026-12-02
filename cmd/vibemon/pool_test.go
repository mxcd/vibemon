package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mxcd/vibemon/internal/core"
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
	transfers  map[string]string // vault key -> the handover that filed it
	refreshes  int
	onChange   func()
	chartsAsOf time.Time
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

func (p *fakePool) Charts(rangeID string, gauges []string) []model.ChartRow {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	var rows []model.ChartRow
	for _, account := range p.accounts {
		if account.Usage == nil {
			continue
		}
		warn, critical := 34.8, 17.4
		rows = append(rows, model.ChartRow{AccountKey: account.Key, Email: account.Email, Kind: account.Kind, Charts: []model.Chart{{
			ID: "chart-" + account.Key + "-session", Title: "5h window", Percent: account.Usage.Session.Percent,
			Lines: []string{"28,86 100,70 200,60 312,51"}, EndX: 312, EndY: 51, Ticks: []model.ChartTick{{X: 100, Label: "12:00"}, {X: 250, Label: "18:00"}},
			Schedule: &model.ChartSegment{X1: 200, Y1: 86, X2: 312, Y2: 6}, Pace: "1.2", PaceWord: "behind",
			Since: p.chartsAsOf.Add(-24 * time.Hour).UnixMilli(), AsOf: p.chartsAsOf.UnixMilli(), WarnY: &warn, CriticalY: &critical,
		}}})
	}
	return rows
}

func (p *fakePool) Refresh() {
	p.mutex.Lock()
	p.refreshes++
	p.mutex.Unlock()
}

// add files the account after admit allowed it, as core does under vault.lock.
func (p *fakePool) add(account model.PoolAccount, admit service.Admit) (string, error) {
	p.mutex.Lock()
	defer p.changed()
	defer p.mutex.Unlock()
	index := slices.IndexFunc(p.accounts, func(held model.PoolAccount) bool { return held.Key == account.Key })
	if admit != nil {
		if err := admit(account.Key, index >= 0); err != nil {
			return "", err
		}
	}
	if index >= 0 {
		p.accounts[index] = account
		return account.Key, nil
	}
	p.accounts = append(p.accounts, account)
	return account.Key, nil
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

func (p *fakePool) AddClaudeLogin(raw []byte, admit service.Admit) (string, error) {
	if strings.Contains(string(raw), "bad") {
		return "", model.Invalid("the login was refused: log in again")
	}
	key := fmt.Sprintf("22222222-2222-4222-8222-%012d", len(raw))
	return p.add(model.PoolAccount{Key: key, Kind: model.KindClaude, Email: "login@example.com", HasLogin: true}, admit)
}

func (p *fakePool) AddClaudeToken(email, token string, admit service.Admit) (string, error) {
	if !strings.Contains(email, "@") || token == "bad" {
		return "", model.Invalid("that does not look like a `claude setup-token` token (expected sk-ant-oat…)")
	}
	key := p.keyOfEmail(email, strings.ToLower(email))
	return p.add(model.PoolAccount{Key: key, Kind: model.KindClaude, Email: email, HasToken: true}, admit)
}

func (p *fakePool) AddAPIKey(kind, name, key string, budget float64, admit service.Admit) (string, error) {
	vaultKey := "key:" + name
	if kind == model.KindCodex {
		vaultKey = "codex:key:" + name
	}
	return p.add(model.PoolAccount{Key: vaultKey, Kind: kind, Email: name, APIKey: true}, admit)
}

func (p *fakePool) AddCodexLogin(raw []byte, email string, admit service.Admit) (string, error) {
	if email == "" {
		email = "codex@example.com"
	}
	return p.add(model.PoolAccount{Key: "codex:" + email, Kind: model.KindCodex, Email: email, HasLogin: true}, admit)
}

func (p *fakePool) Remove(key string) error {
	p.mutex.Lock()
	defer p.changed()
	defer p.mutex.Unlock()
	for i, account := range p.accounts {
		if account.Key == key {
			p.accounts = slices.Delete(p.accounts, i, i+1)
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

func (p *fakePool) SetReserve(key string, percent float64) error {
	p.mutex.Lock()
	defer p.changed()
	defer p.mutex.Unlock()
	for i := range p.accounts {
		if p.accounts[i].Key == key {
			p.accounts[i].Reserve = percent
			return nil
		}
	}
	return errors.New("no such account")
}

func (p *fakePool) ParseHandover(raw []byte) (*model.Handover, error) { return core.ParseHandover(raw) }

func (p *fakePool) ImportHandover(handover *model.Handover, authorize service.Admit) (*model.HandoverFiling, error) {
	type entry struct {
		UUID  string `json:"uuid"`
		Email string `json:"email"`
		Kind  string `json:"kind"`
	}
	var entries []entry
	for _, imported := range handover.Accounts {
		var e entry
		if err := json.Unmarshal(imported.Entry, &e); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	held := map[string]bool{}
	for _, account := range p.Accounts() {
		held[account.Key] = true
	}
	for _, e := range entries {
		if err := authorize(e.UUID, held[e.UUID]); err != nil {
			return nil, err
		}
	}
	filing := &model.HandoverFiling{Transfer: handover.Transfer}
	for _, e := range entries {
		kind := e.Kind
		if kind == "" {
			kind = model.KindClaude
		}
		if _, err := p.add(model.PoolAccount{Key: e.UUID, Kind: kind, Email: e.Email, HasLogin: true}, nil); err != nil {
			return nil, err
		}
		if !held[e.UUID] {
			filing.New = append(filing.New, e.UUID)
		}
		filing.Accounts = append(filing.Accounts, model.HandoverFiled{Key: e.UUID})
		p.mutex.Lock()
		if p.transfers == nil {
			p.transfers = map[string]string{}
		}
		p.transfers[e.UUID] = handover.Transfer
		p.mutex.Unlock()
	}
	return filing, nil
}

func (p *fakePool) HeldBy(transfer string, keys []string) (map[string]bool, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	held := map[string]bool{}
	for _, key := range keys {
		if p.transfers[key] == transfer && transfer != "" {
			held[key] = true
		}
	}
	return held, nil
}
