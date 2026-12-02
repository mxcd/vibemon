package controller

import (
	"testing"

	"github.com/govengers/livewire/livewiretest"
)

// The dashboard's TypeScript client and the OpenAPI document are what cmd/generate writes from the
// registry now: an API change without `go run ./cmd/generate` fails here.
func TestGeneratedClientIsCurrent(t *testing.T) {
	registry, err := Contract()
	if err != nil {
		t.Fatal(err)
	}
	livewiretest.GeneratedIsCurrent(t, registry, GeneratedOptions("../.."))
}
