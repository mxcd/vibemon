package controller

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/govengers/livewire"

	"github.com/mxcd/vibemon/internal/model"
)

// Review round 2: a usage read that waited for a flush too long is a retryable 409, not a 400.
func TestUsageReadBusyIsAConflict(t *testing.T) {
	var refusal *livewire.Error
	if err := usageError(fmt.Errorf("waited: %w", model.ErrBusy)); !errors.As(err, &refusal) || refusal.Status() != http.StatusConflict {
		t.Fatalf("a busy usage read: %v", err)
	}
	if err := usageError(model.Invalid("a label is ...")); !errors.As(err, &refusal) || refusal.Status() != http.StatusBadRequest {
		t.Fatalf("an invalid label: %v", err)
	}
}
