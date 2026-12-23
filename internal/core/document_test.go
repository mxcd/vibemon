package core

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/mxcd/vibemon/internal/state"
)

// writers are what reads a document and writes it back, or decides on it.
func writers() map[string]struct {
	document string
	write    func() error
} {
	preferences := func() error { return updatePrefs(func(p *prefs) error { p.AutoSwitch = false; return nil }) }
	ledger := func() error {
		_, err := updateFleet(func(st *fleetState) { st.Prompted = nil })
		return err
	}
	rank := func() error {
		_, err := newServer(&serverConfig{}).ranking(kindClaude, "")
		return err
	}
	return map[string]struct {
		document string
		write    func() error
	}{
		"the preferences":           {state.DocumentPreferences, preferences},
		"the ledger":                {state.DocumentFleet, ledger},
		"the ranking's preferences": {state.DocumentPreferences, rank},
		"the ranking's ledger":      {state.DocumentFleet, rank},
	}
}

// A document that does not read once is not taken for an empty one.
func TestAFailedReadWritesNothing(t *testing.T) {
	for name, w := range writers() {
		t.Run(name, func(t *testing.T) {
			m := sharedStore(t)
			stored := `{"autoSwitch":true,"prompted":{"codex:a":"2026-01-01T00:00:00Z"}}`
			m.documents[w.document] = []byte(stored)
			m.failRead = w.document
			if err := w.write(); err == nil {
				t.Error("no error")
			}
			if got := string(m.documents[w.document]); got != stored {
				t.Errorf("replaced by %s", got)
			}
			if err := w.write(); err != nil {
				t.Errorf("once it reads: %v", err)
			}
		})
	}
}

func TestADocumentThatDoesNotParse(t *testing.T) {
	for name, w := range writers() {
		t.Run(name+", shared", func(t *testing.T) {
			m := sharedStore(t)
			m.documents[w.document] = []byte("{")
			if err := w.write(); err == nil || string(m.documents[w.document]) != "{" {
				t.Errorf("%v, stored %s", err, m.documents[w.document])
			}
		})
		t.Run(name+", files", func(t *testing.T) {
			sandbox(t)
			path := fleetPath()
			if w.document == state.DocumentPreferences {
				var err error
				if path, err = prefsPath(); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := w.write(); err != nil {
				t.Error(err)
			}
		})
	}
}
