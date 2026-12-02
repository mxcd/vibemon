package core

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mxcd/vibemon/internal/model"
)

func TestRemoteStatusShowsTheServersAccounts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/overview" || r.Header.Get("Authorization") != "Bearer vmk_read" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"accounts":[{"email":"team@example.com","kind":"claude","usage":{"session":{"percent":42},"weekly":{"percent":61}},"liveRuns":2}]}`))
	}))
	defer server.Close()
	var out bytes.Buffer
	if err := remoteStatus(&out, server.URL, "vmk_read"); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "team@example.com") || !strings.Contains(got, " 42%") || !strings.Contains(got, "2 live") {
		t.Fatalf("status: %q", got)
	}
	if err := remoteStatus(&out, server.URL, "vmk_wrong"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("a refused key: %v", err)
	}
	if env := remoteEnv("https://vibemon.example.com"); !strings.Contains(env, "ANTHROPIC_BASE_URL=https://vibemon.example.com") ||
		strings.Contains(env, "vmk_") {
		t.Fatalf("env: %q", env)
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
	if got := readHistory(nowForHistory().Add(-historyKeep)); len(got) != 2 {
		t.Fatalf("read back %+v", got)
	}
}

type memoryHistory struct{ samples []model.UsageSample }

func (m *memoryHistory) Append(samples []model.UsageSample) error {
	m.samples = append(m.samples, samples...)
	return nil
}

func (m *memoryHistory) Store(samples []model.UsageSample) error { return m.Append(samples) }

func (m *memoryHistory) Since(since time.Time) ([]model.UsageSample, error) {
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
