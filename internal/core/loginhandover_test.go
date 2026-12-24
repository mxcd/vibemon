package core

import (
	"errors"
	"testing"

	"github.com/mxcd/vibemon/internal/model"
)

// A process that stands down calls no provider, so it cannot identify a login any more. That says
// nothing about the login: the answer is busy. Claude's login is identified under vault.lock, which it
// waits for here while the process stands down; codex's before the lock.
func TestALoginThatMeetsAHandoverIsBusy(t *testing.T) {
	for name, waits := range map[string]bool{"a Claude login": true, "a ChatGPT login": false} {
		t.Run(name, func(t *testing.T) {
			m, changes := accountChanges(t)
			release := func() {}
			if waits {
				unlock, err := vaultLock(true)
				if err != nil {
					t.Fatal(err)
				}
				release = unlock
			} else {
				m.stoodDown.Store(true)
			}
			done := make(chan error, 1)
			go func() { done <- changes[name]() }()
			m.stoodDown.Store(true)
			release()
			if err := <-done; !errors.Is(err, model.ErrBusy) || errors.Is(err, model.ErrInvalid) {
				t.Errorf("%v", err)
			}
		})
	}
}
