package core

import (
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A run that is null in what is stored, written by hand, is no run: the start passes over it, keeps the
// runs beside it and the next save removes it.
func TestARunThatIsNullIsPassedOver(t *testing.T) {
	good := `{"lease":true,"userId":"u","expires":` + strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10) +
		`,"lastAt":"` + time.Now().Format(time.RFC3339) + `"}`
	check := func(t *testing.T, s *server, stored func() []string) {
		t.Helper()
		if err := s.loadState(); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		s.liveCountsLocked("", s.now()) // judges every run
		runs, kept := len(s.runs), s.runs["good"] != nil
		s.dirty = true
		s.mu.Unlock()
		if runs != 1 || !kept {
			t.Fatalf("the run table: %d, the good run %v", runs, kept)
		}
		if err := s.saveRuns(); err != nil {
			t.Fatal(err)
		}
		if ids := stored(); len(ids) != 1 || ids[0] != "good" {
			t.Errorf("stored after the save: %v", ids)
		}
	}
	t.Run("files", func(t *testing.T) {
		s := pickServe(t, Vault{}, prefs{})
		if err := os.WriteFile(runsPath(), []byte(`{"runs":{"gone":null,"good":`+good+`}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		check(t, s, func() []string {
			raw, err := os.ReadFile(runsPath())
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, id := range []string{"gone", "good"} {
				if strings.Contains(string(raw), `"`+id+`"`) {
					ids = append(ids, id)
				}
			}
			return ids
		})
	})
	t.Run("the store of a replica", func(t *testing.T) {
		m := sharedStore(t)
		m.runs = map[string][]byte{"gone": []byte("null"), "good": []byte(good)}
		s := newServer(&serverConfig{})
		s.runStore = m
		check(t, s, func() []string { return slices.Sorted(maps.Keys(m.runs)) })
	})
}

// An account that is null in the vault is none, with files and with the store of a replica.
func TestAnAccountThatIsNullIsNone(t *testing.T) {
	body := []byte(`{"gone":null,"key:a":{"uuid":"key:a","email":"a","apiKey":"made-up key"}}`)
	check := func(t *testing.T) {
		t.Helper()
		v, err := loadVault()
		if err != nil {
			t.Fatal(err)
		}
		if got := v.sorted(); len(got) != 1 || got[0].Email != "a" {
			t.Errorf("accounts: %d", len(got))
		}
		if err := saveVault(v); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("files", func(t *testing.T) {
		sandbox(t)
		if err := secrets.write(vaultService, string(body)); err != nil {
			t.Fatal(err)
		}
		check(t)
	})
	t.Run("the store of a replica", func(t *testing.T) {
		sharedStore(t).documents["vault"] = body
		check(t)
	})
}

// A lease batch that is null has no id: it would never be acknowledged, and no later usage would reach
// the database behind it.
func TestALeaseBatchThatIsNullHoldsNothingBack(t *testing.T) {
	m := sharedStore(t)
	m.meter = []byte(`{"batches":[null]}`)
	s := newServer(&serverConfig{})
	s.runStore = m
	if err := s.loadState(); err != nil {
		t.Fatal(err)
	}
	if len(s.leaseBatches) != 0 {
		t.Errorf("batches: %+v", s.leaseBatches)
	}
}
