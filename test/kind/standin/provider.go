package main

import (
	"encoding/json"
	"net/http"
	"time"
)

// provider stands in for the model providers, for API keys and Claude logins: every made-up credential
// works, and a refresh answers a new pair.
func provider(listen string) error {
	window := func() map[string]any {
		return map[string]any{"utilization": 1, "resets_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	}
	answer := func(path string, body func() any) {
		http.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(body())
		})
	}
	answer("/claude/profile", func() any {
		return map[string]any{"account": map[string]any{"uuid": "made-up", "email": "login@example.com"},
			"organization": map[string]any{"rate_limit_tier": "default_claude_max_5x", "organization_type": "claude_max"}}
	})
	answer("/claude/usage", func() any { return map[string]any{"five_hour": window(), "seven_day": window()} })
	answer("/claude/token", func() any {
		return map[string]any{"access_token": "made-up-access", "refresh_token": "made-up-refresh-" + time.Now().String(), "expires_in": 8 * 3600}
	})
	answer("/v1/messages", func() any {
		return map[string]any{"type": "message", "model": "claude-sonnet-4-5",
			"usage": map[string]any{"input_tokens": 10, "output_tokens": 5}}
	})
	return http.ListenAndServe(listen, nil)
}
