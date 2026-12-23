package core

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/mxcd/vibemon/internal/model"
)

// The usage history feeds the dashboard's rundown charts: one JSON line per account per poll,
// appended by whoever polled (the monitor every tick, `vibemon usage` on demand). Nothing else in
// vibemon reads it, so a lost or corrupt line costs one point on a chart and nothing more.
//
// ponytail: append-only JSONL, compacted by size. A week of three accounts is well under a
// megabyte; move to SQLite if the retention ever grows past a few months.

type sample struct {
	At      time.Time          `json:"at"`
	Account string             `json:"account"` // vault key
	Gauges  map[string]float64 `json:"gauges"`  // by gauge label: Session, Weekly, the model names
}

const (
	historyKeep      = 14 * 24 * time.Hour
	historyCompactAt = 8 << 20
)

func historyPath() string { return filepath.Join(stateDir(), "history.jsonl") }

// HistoryStore keeps the samples somewhere else than history.jsonl: vibemon serve's database, so the
// samples of a server that kept history.jsonl before and every poll after them are in one place
// (plan D13).
type HistoryStore interface {
	// Append queues the samples of a poll; Store stores samples before it returns.
	Append(samples []model.UsageSample) error
	Store(samples []model.UsageSample) error
	// Since reads on ctx, the caller's: a request that ends stops waiting for the database.
	Since(ctx context.Context, since time.Time) ([]model.UsageSample, error)
}

// historyStore is serve's store; nil keeps the file (the desktop, a CLI poll).
var historyStore atomic.Pointer[HistoryStore]

// historyVersion grows with every append to the store: the chart cache's key, as the file's size and
// mtime are without one.
var historyVersion atomic.Int64

// UseHistory makes serve keep its history in store; a history.jsonl from before is moved into it
// once and renamed history.jsonl.imported. serve wrote its polls to that file until it had a
// database, so an upgraded server keeps its charts; on a new state directory there is none.
func (s *Serve) UseHistory(store HistoryStore) error {
	// A replica's history file is nobody's to move: state import takes an installation's in.
	var old []sample
	if inFiles() {
		old = readHistoryFile(time.Now().Add(-historyKeep))
	}
	if len(old) > 0 {
		// Stored, not queued, before the file goes: a failed write keeps the file for the next start
		// (review round 2, H).
		if err := store.Store(modelSamples(old)); err != nil {
			return err
		}
		if err := os.Rename(historyPath(), historyPath()+".imported"); err != nil {
			return err
		}
		log.Printf("vibemon serve: %d samples of %s moved into the database", len(old), historyPath())
	}
	historyStore.Store(&store)
	historyVersion.Add(1)
	return nil
}

func modelSamples(samples []sample) []model.UsageSample {
	out := make([]model.UsageSample, 0, len(samples))
	for _, s := range samples {
		out = append(out, model.UsageSample{Account: s.Account, At: s.At, Gauges: s.Gauges})
	}
	return out
}

// recordHistory appends one sample per polled account. Lines are far below PIPE_BUF, so O_APPEND
// keeps the monitor and a concurrent CLI poll from interleaving without a lock.
func recordHistory(polled map[string]Usage, now time.Time) error {
	if len(polled) == 0 {
		return nil
	}
	if store := historyStore.Load(); store != nil {
		var samples []model.UsageSample
		for key, u := range polled {
			samples = append(samples, model.UsageSample{Account: key, At: now, Gauges: gaugesOf(u)})
		}
		defer historyVersion.Add(1)
		return (*store).Append(samples)
	}
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(historyPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	for key, u := range polled {
		line, err := json.Marshal(sample{At: now, Account: key, Gauges: gaugesOf(u)})
		if err != nil {
			continue
		}
		if _, err := f.Write(append(line, '\n')); err != nil {
			f.Close()
			return err
		}
	}
	info, err := f.Stat()
	f.Close()
	if err == nil && info.Size() > historyCompactAt {
		return compactHistory(now.Add(-historyKeep))
	}
	return nil
}

func gaugesOf(u Usage) map[string]float64 {
	g := map[string]float64{u.Session.Label: u.Session.Percent, u.Weekly.Label: u.Weekly.Percent}
	if u.Scoped != nil {
		g[u.Scoped.Label] = u.Scoped.Percent
	}
	for _, e := range u.Extra {
		g[e.Label] = e.Percent
	}
	return g
}

// historySince returns every sample taken at or after since: from serve's store when it has one,
// read on ctx, else from history.jsonl. The monitor and the CLI may append out of order by a few
// seconds; chart builders sort per series.
func historySince(ctx context.Context, since time.Time) ([]sample, error) {
	store := historyStore.Load()
	if store == nil {
		return readHistoryFile(since), nil
	}
	stored, err := (*store).Since(ctx, since)
	if err != nil {
		return nil, fmt.Errorf("the usage history: %w", err)
	}
	out := make([]sample, 0, len(stored))
	for _, s := range stored {
		out = append(out, sample{At: s.At, Account: s.Account, Gauges: s.Gauges})
	}
	return out, nil
}

// readHistoryFile returns every sample of history.jsonl taken at or after since, in file order.
func readHistoryFile(since time.Time) []sample {
	f, err := os.Open(historyPath())
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []sample
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		var s sample
		if json.Unmarshal(sc.Bytes(), &s) != nil || s.At.Before(since) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// compactHistory rewrites the file with only the samples newer than since, atomically, so a reader
// never sees a half-written file.
func compactHistory(since time.Time) error {
	kept := readHistoryFile(since)
	tmp := historyPath() + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	for _, s := range kept {
		line, err := json.Marshal(s)
		if err != nil {
			continue
		}
		w.Write(append(line, '\n'))
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, historyPath())
}
