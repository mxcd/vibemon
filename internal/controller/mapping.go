package controller

import (
	"github.com/mxcd/vibemon/internal/api"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/service"
)

func mapItems[From, To any](items []From, mapping func(From) To) []To {
	mapped := make([]To, 0, len(items))
	for _, item := range items {
		mapped = append(mapped, mapping(item))
	}
	return mapped
}

func orEmpty(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func toGaugeItem(gauge model.Gauge) api.GaugeItem {
	return api.GaugeItem{Label: gauge.Label, Percent: gauge.Percent, Severity: gauge.Severity, ResetsAt: gauge.ResetsAt,
		WindowSeconds: gauge.WindowSeconds}
}

func toAccountItem(account model.PoolAccount) api.AccountItem {
	item := api.AccountItem{ID: account.Key, Kind: account.Kind, Email: account.Email, Label: account.Label, Plan: account.Plan,
		Organization: account.Organization, APIKey: account.APIKey, HasLogin: account.HasLogin, HasToken: account.HasToken,
		NeedsReauth: account.NeedsReauth, Error: account.Error, BenchedUntil: account.BenchedUntil, BenchReason: account.BenchReason,
		Reserve: account.Reserve, Rank: account.Rank, LiveRuns: account.LiveRuns, OwnerID: account.OwnerID,
		SharedWith: orEmpty(account.SharedWith)}
	if usage := account.Usage; usage != nil {
		item.Usage = &api.UsageItem{Session: toGaugeItem(usage.Session), Weekly: toGaugeItem(usage.Weekly),
			Extra: mapItems(usage.Extra, toGaugeItem), FetchedAt: usage.FetchedAt}
		if usage.Scoped != nil {
			item.Usage.Scoped = new(toGaugeItem(*usage.Scoped))
		}
	}
	return item
}

func toRunItem(run model.PoolRun) api.RunItem {
	return api.RunItem{ID: run.ID, Account: run.Account, EndpointID: run.EndpointID, UserID: run.UserID, APIKeyID: run.APIKeyID,
		FirstAt: run.FirstAt, LastAt: run.LastAt, InFlight: run.InFlight, Live: run.Live,
		Usage: mapItems(run.Usage, func(usage model.RunUsage) api.RunUsageItem {
			return api.RunUsageItem{Model: usage.Model, Billing: usage.Billing, Unpriced: usage.Unpriced, Tokens: usage.Tokens,
				CostMicroUSD: usage.CostMicroUSD}
		})}
}

func toChartRowItem(row model.ChartRow) api.ChartRowItem {
	return api.ChartRowItem{AccountID: row.AccountKey, Email: row.Email, Kind: row.Kind, Charts: mapItems(row.Charts, toChartItem)}
}

func toChartItem(chart model.Chart) api.ChartItem {
	item := api.ChartItem{ID: chart.ID, Title: chart.Title, Class: chart.Class, Percent: chart.Percent, Lines: orEmpty(chart.Lines),
		EndX: chart.EndX, EndY: chart.EndY, Reserve: chart.Reserve, KeepY: chart.KeepY, KeepLabelY: chart.KeepLabelY,
		KeptHeight: chart.KeptHeight, Stop: chart.Stop, StopY: chart.StopY, StopLabelY: chart.StopLabelY, Pace: chart.Pace,
		PaceWord: chart.PaceWord, Since: chart.Since, AsOf: chart.AsOf, WarnY: chart.WarnY, CriticalY: chart.CriticalY,
		Ticks: mapItems(chart.Ticks, func(tick model.ChartTick) api.ChartTickItem { return api.ChartTickItem{X: tick.X, Label: tick.Label} })}
	if segment := chart.Schedule; segment != nil {
		item.Schedule = &api.ChartSegmentItem{X1: segment.X1, Y1: segment.Y1, X2: segment.X2, Y2: segment.Y2}
	}
	return item
}

func toUserItem(user model.User) api.UserItem {
	return api.UserItem{ID: user.ID, Email: user.Email, Name: user.Name, Role: string(user.Role), Active: user.Active,
		CreatedAt: user.CreatedAt, LastLoginAt: user.LastLoginAt}
}

func toKeyItem(key model.APIKey) api.KeyItem {
	scopes := make([]string, 0, len(key.Scopes))
	for _, scope := range key.Scopes {
		scopes = append(scopes, string(scope))
	}
	return api.KeyItem{ID: key.ID, Name: key.Name, Prefix: service.APIKeyPrefix + key.ID[:8], Scopes: scopes, CreatedAt: key.CreatedAt, ExpiresAt: key.ExpiresAt,
		LastUsedAt: key.LastUsedAt, RevokedAt: key.RevokedAt}
}

func toAuditItem(entry model.AuditEntry) api.AuditItem {
	return api.AuditItem{ID: entry.ID, At: entry.At, UserID: entry.UserID, Actor: entry.Actor, RealActor: entry.RealActor,
		ActorName: entry.ActorName, Action: entry.Action, Summary: entry.Summary, Parameters: entry.Parameters, Status: entry.Status,
		DurationMs: entry.Duration.Milliseconds()}
}
