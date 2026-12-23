package core

import "testing"

// Beside a shared serve a bare vibemon would run the app on files the replicas do not use.
func TestABareVibemonRefusesBesideASharedServe(t *testing.T) {
	ran := false
	app := func() error { ran = true; return nil }

	t.Setenv("VIBEMON_SEAL_KEYS", "one:made-up")
	if err := bare(app); err == nil || ran {
		t.Errorf("beside a shared serve: %v, the app ran: %v", err, ran)
	}
	t.Setenv("VIBEMON_SEAL_KEYS", "")
	if err := bare(app); err != nil || !ran {
		t.Errorf("without one: %v, the app ran: %v", err, ran)
	}
}
