package core

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/model"
)

func TestHistoryRoundTrip(t *testing.T) {
	sandbox(t)
	now := time.Now()
	old := map[string]Usage{"a": {Session: Gauge{Label: "Session", Percent: 10}, Weekly: Gauge{Label: "Weekly", Percent: 5}}}
	fresh := map[string]Usage{
		"a": {Session: Gauge{Label: "Session", Percent: 40}, Weekly: Gauge{Label: "Weekly", Percent: 7}, Scoped: &Gauge{Label: "Fable", Percent: 90}},
		"b": {Session: Gauge{Label: "Session"}, Weekly: Gauge{Label: "Weekly", Percent: 1}, Extra: []Gauge{{Label: "gpt-reserve", Percent: 3}}},
	}
	if err := recordHistory(old, now.Add(-20*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := recordHistory(fresh, now); err != nil {
		t.Fatal(err)
	}
	if got := readHistoryFile(now.Add(-time.Hour)); len(got) != 2 {
		t.Fatalf("want the 2 fresh samples, got %d", len(got))
	}
	all := readHistoryFile(time.Time{})
	if len(all) != 3 || all[0].Account != "a" || all[0].Gauges["Session"] != 10 {
		t.Fatalf("file order and content: %+v", all)
	}
	for _, s := range all[1:] {
		switch s.Account {
		case "a":
			if s.Gauges["Fable"] != 90 {
				t.Errorf("scoped gauge lost: %v", s.Gauges)
			}
		case "b":
			if s.Gauges["gpt-reserve"] != 3 || s.Gauges["Session"] != 0 {
				t.Errorf("extra gauge lost: %v", s.Gauges)
			}
		}
	}

	if err := compactHistory(now.Add(-historyKeep)); err != nil {
		t.Fatal(err)
	}
	if got := readHistoryFile(time.Time{}); len(got) != 2 {
		t.Fatalf("compaction should drop the 20-day-old sample, kept %d", len(got))
	}
	raw, _ := os.ReadFile(historyPath())
	if strings.Count(string(raw), "\n") != 2 {
		t.Errorf("compacted file is not one line per sample: %q", raw)
	}
	// A torn line must cost one point, not the whole file.
	if err := os.WriteFile(historyPath(), append(raw, []byte(`{"at":"2026-`)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readHistoryFile(time.Time{}); len(got) != 2 {
		t.Errorf("a corrupt tail line should be skipped, got %d samples", len(got))
	}
}

// serve's history goes into its store, a history.jsonl from before with it.
func TestUseHistoryMovesTheFileIntoTheStore(t *testing.T) {
	sandbox(t)
	if err := recordHistory(map[string]Usage{"u-a": {Session: Gauge{Label: "Session", Percent: 9}}}, nowForHistory()); err != nil {
		t.Fatal(err)
	}
	store := &memoryHistory{}
	if err := (&Serve{}).UseHistory(store); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { historyStore.Store(nil) })
	if len(store.samples) != 1 || store.samples[0].Account != "u-a" {
		t.Fatalf("moved: %+v", store.samples)
	}
	if err := recordHistory(map[string]Usage{"u-b": {Weekly: Gauge{Label: "Weekly", Percent: 3}}}, nowForHistory()); err != nil {
		t.Fatal(err)
	}
	if got := readThrough(t, nowForHistory().Add(-historyKeep)); len(got) != 2 {
		t.Fatalf("read back %+v", got)
	}
}

type memoryHistory struct{ samples []model.UsageSample }

func (m *memoryHistory) Append(samples []model.UsageSample) error {
	m.samples = append(m.samples, samples...)
	return nil
}

func (m *memoryHistory) Store(samples []model.UsageSample) error { return m.Append(samples) }

func (m *memoryHistory) Since(_ context.Context, since time.Time) ([]model.UsageSample, error) {
	var out []model.UsageSample
	for _, s := range m.samples {
		if !s.At.Before(since) {
			out = append(out, s)
		}
	}
	return out, nil
}

func nowForHistory() time.Time { return time.Now() }

type failingHistory struct{ memoryHistory }

func (f *failingHistory) Store([]model.UsageSample) error { return errors.New("database down") }

// Review round 2, H: history.jsonl is renamed only once its samples are stored.
func TestUseHistoryKeepsTheFileWhenStoringFails(t *testing.T) {
	sandbox(t)
	if err := recordHistory(map[string]Usage{"u-a": {Session: Gauge{Label: "Session", Percent: 9}}}, nowForHistory()); err != nil {
		t.Fatal(err)
	}
	if err := (&Serve{}).UseHistory(&failingHistory{}); err == nil {
		t.Fatal("a failed store went unnoticed")
	}
	historyStore.Store(nil)
	if _, err := os.Stat(historyPath()); err != nil {
		t.Fatalf("the file went although nothing was stored: %v", err)
	}
}

// readThrough reads the history as the charts do: the store when serve set one.
func readThrough(t *testing.T, since time.Time) []sample {
	t.Helper()
	samples, err := historySince(context.Background(), since)
	if err != nil {
		t.Fatal(err)
	}
	return samples
}
