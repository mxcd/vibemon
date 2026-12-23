package core

import (
	"errors"
	"io/fs"
	"testing"
)

// The read comes first and ends the test if it got through: nothing is written or removed then.
func TestNoTestBinaryReachesTheKeychain(t *testing.T) {
	const service = "vibemon-test-no-such-item"
	if _, err := (keychain{}).read(service); !errors.Is(err, errNotInATest) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("read: %v", err)
	}
	if err := (keychain{}).write(service, "x"); !errors.Is(err, errNotInATest) {
		t.Errorf("write: %v", err)
	}
	if err := (keychain{}).remove(service); !errors.Is(err, errNotInATest) {
		t.Errorf("remove: %v", err)
	}
}
