package core

import (
	"net/http"
	"testing"
)

// Claude Code gives up on overloaded_error after 3 attempts: what only means "in a moment" says
// api_error, and what is a real shortage or a state of the lease does not.
func TestRefusalsThatMeanInAMomentAreNoOverload(t *testing.T) {
	t.Parallel()
	for reason, want := range map[string]struct {
		claudeType string
		retryAfter int
	}{
		"unsent": {"api_error", 1}, "key-unread": {"api_error", 5}, "lease-unread": {"api_error", 5},
		"busy": {"overloaded_error", 1}, "lapsed": {"overloaded_error", 30}, "no-account": {"overloaded_error", 60},
	} {
		got := refusals[reason]
		if got.status != http.StatusServiceUnavailable || got.claudeType != want.claudeType || got.retryAfterSec != want.retryAfter {
			t.Errorf("%s: %d %s after %d s", reason, got.status, got.claudeType, got.retryAfterSec)
		}
	}
}
