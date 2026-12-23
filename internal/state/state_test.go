package state

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func TestJudge(t *testing.T) {
	cause := errors.New("cut")
	for name, c := range map[string]struct {
		err      error
		rejected bool
		wait     time.Duration
	}{
		"refused":                 {fmt.Errorf("HTTP 401: %w", ErrRefused), true, 0},
		"any other error":         {cause, false, time.Minute},
		"unknown, short back-off": {&CallError{Err: cause, Wait: time.Second}, false, time.Minute},
		"unknown, long back-off":  {&CallError{Err: cause, Wait: time.Hour}, false, time.Hour},
		"unused":                  {fmt.Errorf("refresh: %w", &CallError{Err: cause, Unused: true, Wait: time.Second}), false, time.Second},
		"unused, no wait":         {&CallError{Err: cause, Unused: true}, false, 0},
	} {
		if rejected, wait := Judge(c.err); rejected != c.rejected || wait != c.wait {
			t.Errorf("%s: rejected %v, wait %v", name, rejected, wait)
		}
	}
}
