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

func orEmpty[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}

func toGaugeItem(gauge model.Gauge) api.GaugeItem {
	return api.GaugeItem{Label: gauge.Label, Percent: gauge.Percent, Severity: gauge.Severity, ResetsAt: gauge.ResetsAt,
		WindowSeconds: gauge.WindowSeconds, Keep: gauge.Keep}
}

func toAccountItem(account model.PoolAccount) api.AccountItem {
	item := api.AccountItem{ID: account.Key, Kind: account.Kind, Email: account.Email, Label: account.Label, Plan: account.Plan,
		Organization: account.Organization, APIKey: account.APIKey, HasLogin: account.HasLogin, HasToken: account.HasToken,
		NeedsReauth: account.NeedsReauth, Error: account.Error, BenchedUntil: account.BenchedUntil, BenchReason: account.BenchReason,
		Reserve: account.Reserve, ReserveMin: account.ReserveMin, Rank: account.Rank, LiveRuns: account.LiveRuns, OwnerID: account.OwnerID,
		SharedWith: orEmpty(account.SharedWith), Pools: orEmpty(account.Pools)}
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
	return api.RunItem{ID: run.ID, Account: run.Account, UserID: run.UserID, APIKeyID: run.APIKeyID, Pool: run.Pool,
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
		RunsDown: chart.RunsDown, RunsDownTo: chart.RunsDownTo, KeepLine: chart.KeepLine, KeptArea: chart.KeptArea, Stop: chart.Stop, StopY: chart.StopY, StopLabelY: chart.StopLabelY, Pace: chart.Pace,
		PaceWord: chart.PaceWord, ResetsAt: chart.ResetsAt, Since: chart.Since, AsOf: chart.AsOf, WarnY: chart.WarnY, CriticalY: chart.CriticalY,
		Ticks: mapItems(chart.Ticks, func(tick model.ChartTick) api.ChartTickItem { return api.ChartTickItem{X: tick.X, Label: tick.Label} })}
	if segment := chart.Schedule; segment != nil {
		item.Schedule = &api.ChartSegmentItem{X1: segment.X1, Y1: segment.Y1, X2: segment.X2, Y2: segment.Y2}
	}
	return item
}

func toPoolChartItem(pool model.PoolChart) api.PoolChartItem {
	return api.PoolChartItem{ID: pool.ID, Kind: pool.Kind, Window: pool.Window, Title: pool.Title, Available: pool.Available,
		Budget: pool.Budget, BudgetLine: pool.BudgetLine, NowX: pool.NowX, Since: pool.Since, AsOf: pool.AsOf, Until: pool.Until,
		Bands: mapItems(pool.Bands, func(band model.PoolBand) api.PoolBandItem {
			return api.PoolBandItem{AccountID: band.AccountKey, Email: band.Email, Plan: band.Plan, Weight: band.Weight,
				Available: band.Available, Points: band.Points}
		}),
		Ticks: mapItems(pool.Ticks, func(tick model.ChartTick) api.ChartTickItem { return api.ChartTickItem{X: tick.X, Label: tick.Label} }),
		Resets: mapItems(pool.Resets, func(reset model.PoolReset) api.PoolResetItem {
			return api.PoolResetItem{X: reset.X, At: reset.At, AccountID: reset.AccountKey, Email: reset.Email, Window: reset.Window,
				Ahead: reset.Ahead, Frees: reset.Frees}
		}),
		Columns: mapItems(pool.Columns, func(column model.PoolColumn) api.PoolColumnItem {
			return api.PoolColumnItem{X: column.X, At: column.At, Values: orEmpty(column.Values)}
		})}
}

func toUserItem(user model.User) api.UserItem {
	return api.UserItem{ID: user.ID, Email: user.Email, Name: user.Name, Local: user.Local(), Username: user.Username(),
		Role: string(user.Role), Active: user.Active, CreatedAt: user.CreatedAt, LastLoginAt: user.LastLoginAt}
}

func toKeyItem(key model.APIKey) api.KeyItem {
	scopes := make([]string, 0, len(key.Scopes))
	for _, scope := range key.Scopes {
		scopes = append(scopes, string(scope))
	}
	return api.KeyItem{ID: key.ID, Name: key.Name, Prefix: service.APIKeyPrefix + key.ID[:8], Scopes: scopes, CreatedAt: key.CreatedAt, ExpiresAt: key.ExpiresAt,
		LastUsedAt: key.LastUsedAt, RevokedAt: key.RevokedAt, Pooled: key.Pooled, Pools: orEmpty(key.Pools)}
}

func toAuditItem(entry model.AuditEntry) api.AuditItem {
	return api.AuditItem{ID: entry.ID, At: entry.At, UserID: entry.UserID, Actor: entry.Actor, RealActor: entry.RealActor,
		ActorName: entry.ActorName, Action: entry.Action, Summary: entry.Summary, Parameters: entry.Parameters, Status: entry.Status,
		DurationMs: entry.Duration.Milliseconds()}
}
