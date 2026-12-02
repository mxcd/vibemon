package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/mxcd/vibemon/internal/database"
	"github.com/mxcd/vibemon/internal/model"
	"github.com/mxcd/vibemon/internal/repository/internal/sqlc"
)

// TableUsageSamples is the usage history's table.
const TableUsageSamples = "usage_samples"

// maximumSamples bounds one read of the history: 14 days of polls every 3 minutes for 30 accounts.
const maximumSamples = 250_000

// HistoryRepository keeps serve's usage history: the samples the rundown charts are drawn from.
type HistoryRepository struct {
	database *database.Database
}

// NewHistoryRepository builds the repository; Options.Database is required.
func NewHistoryRepository(options *Options) (*HistoryRepository, error) {
	if options == nil || options.Database == nil {
		return nil, errors.New(errNoDatabaseOption)
	}
	return &HistoryRepository{database: options.Database}, nil
}

// Append stores the samples in one transaction; one already stored (the account at that instant) is
// kept as it is, so a history.jsonl moved in twice adds nothing. It answers how many were new.
func (r *HistoryRepository) Append(ctx context.Context, samples []model.UsageSample) (int, error) {
	added := 0
	err := r.database.InTransaction(ctx, func(ctx context.Context) error {
		queries := sqlc.New(r.database.Executor(ctx))
		for _, sample := range samples {
			gauges, err := json.Marshal(sample.Gauges)
			if err != nil {
				return err
			}
			rows, err := queries.InsertUsageSample(ctx, sqlc.InsertUsageSampleParams{AccountKey: sample.Account,
				At: sample.At.UTC().Truncate(time.Microsecond), Gauges: string(gauges)})
			if err != nil {
				return mapError(err)
			}
			added += int(rows)
		}
		return nil
	})
	return added, err
}

// Since returns the samples taken at or after since, oldest first, at most maximumSamples.
func (r *HistoryRepository) Since(ctx context.Context, since time.Time) ([]model.UsageSample, error) {
	rows, err := sqlc.New(r.database.Executor(ctx)).ListUsageSamplesSince(ctx, sqlc.ListUsageSamplesSinceParams{Since: since.UTC(), PageLimit: maximumSamples})
	if err != nil {
		return nil, mapError(err)
	}
	samples := make([]model.UsageSample, 0, len(rows))
	for _, row := range rows {
		var gauges map[string]float64
		if json.Unmarshal([]byte(row.Gauges), &gauges) != nil {
			continue // a broken row costs one point on a chart, as a broken line of history.jsonl does
		}
		samples = append(samples, model.UsageSample{Account: row.AccountKey, At: row.At.UTC(), Gauges: gauges})
	}
	return samples, nil
}

// DeleteBefore drops the samples older than before and answers how many.
func (r *HistoryRepository) DeleteBefore(ctx context.Context, before time.Time) (int, error) {
	rows, err := sqlc.New(r.database.Executor(ctx)).DeleteUsageSamplesBefore(ctx, before.UTC())
	return int(rows), mapError(err)
}

// Count is how many samples are stored.
func (r *HistoryRepository) Count(ctx context.Context) (int, error) {
	count, err := sqlc.New(r.database.Executor(ctx)).CountUsageSamples(ctx)
	return int(count), mapError(err)
}
