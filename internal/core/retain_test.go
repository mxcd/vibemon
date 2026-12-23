package core

import "testing"

// A run that was loaded and is over is struck by the first save, with files and with another store.
func TestARunRetainedBeforeTheFirstSaveIsDeleted(t *testing.T) {
	stores := map[string]func(*testing.T){
		"files":  func(t *testing.T) { sandbox(t) },
		"shared": func(t *testing.T) { sharedStore(t) },
	}
	for name, setUp := range stores {
		t.Run(name, func(t *testing.T) {
			setUp(t)
			started := func() *server {
				t.Helper()
				s := newServer(&serverConfig{})
				if !inFiles() {
					s.runStore = store
				}
				if err := s.loadRuns(); err != nil {
					t.Fatal(err)
				}
				return s
			}
			first := started()
			first.runs["over"], first.dirty = &run{}, true
			if err := first.saveRuns(); err != nil {
				t.Fatal(err)
			}
			second := started()
			if second.runs["over"] == nil {
				t.Fatal("not stored")
			}
			second.retain()
			if err := second.saveRuns(); err != nil {
				t.Fatal(err)
			}
			if r := started().runs["over"]; r != nil {
				t.Errorf("still stored: %+v", r)
			}
		})
	}
}
