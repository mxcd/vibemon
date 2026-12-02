// Command generate writes the dashboard's TypeScript client of the API (web/src/api) and its
// OpenAPI document from the livewire registry. Run it after a change to the API and commit what it
// writes; TestGeneratedClientIsCurrent fails while a committed file is not current:
//
//	go run ./cmd/generate
package main

import (
	"fmt"
	"os"

	"github.com/govengers/livewire/generate"

	"github.com/mxcd/vibemon/internal/controller"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	registry, err := controller.Contract()
	if err != nil {
		return err
	}
	return generate.Write(registry, controller.GeneratedOptions("."))
}
