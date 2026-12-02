// Package auditnote carries the sentence a mutation's audit entry says, from the service that knows
// the names (the account's email, the user's name) to the audit store that writes the entry
// (review round 1, findings 15 and 16). Never a credential.
package auditnote

import (
	"context"
	"fmt"
	"sync"
)

type holderKey struct{}

type holder struct {
	mutex sync.Mutex
	text  string
}

// With gives ctx a place for the note of the mutation that runs on it.
func With(ctx context.Context) context.Context {
	return context.WithValue(ctx, holderKey{}, &holder{})
}

// Note records what the mutation did, in a sentence; without a place in ctx it is dropped.
func Note(ctx context.Context, format string, arguments ...any) {
	if h, ok := ctx.Value(holderKey{}).(*holder); ok {
		h.mutex.Lock()
		h.text = fmt.Sprintf(format, arguments...)
		h.mutex.Unlock()
	}
}

// Take returns the note and clears it, so the next call of a batch starts without one.
func Take(ctx context.Context) string {
	h, ok := ctx.Value(holderKey{}).(*holder)
	if !ok {
		return ""
	}
	h.mutex.Lock()
	defer h.mutex.Unlock()
	text := h.text
	h.text = ""
	return text
}
