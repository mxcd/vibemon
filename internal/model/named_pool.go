package model

import "time"

// NamedPool is a set of accounts with a name, which API keys are authorized on. (The pool, without a
// name, is all accounts together.)
type NamedPool struct {
	ID        string // what keys, tokens and members refer to: a pool made again under a name is a new one
	Name      string
	Title     string
	CreatedBy string
	CreatedAt time.Time
}

// PoolMember puts an account into a named pool.
type PoolMember struct {
	PoolID    string
	AccountID string // the id of the account's filing in the vault, not its vault key
	CreatedBy string
	CreatedAt time.Time
}

// PoolKey authorizes a pooled API key on a named pool.
type PoolKey struct {
	PoolID    string
	APIKeyID  string
	CreatedBy string
	CreatedAt time.Time
}
