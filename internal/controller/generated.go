package controller

import (
	"path/filepath"

	"github.com/govengers/livewire/generate"
)

// GeneratedOptions are where cmd/generate writes the clients, relative to root (the module's
// directory): the dashboard's TypeScript client and the OpenAPI document.
func GeneratedOptions(root string) *generate.Options {
	return &generate.Options{
		TypeScriptDirectory: filepath.Join(root, "web", "src", "api"),
		OpenAPIFile:         filepath.Join(root, "openapi.yaml"),
		OpenAPI:             generate.OpenAPIOptions{Title: "vibemon", Version: "1", Description: "vibemon serve's API: the pool, accounts, shares, users, API keys and the audit log."},
	}
}
