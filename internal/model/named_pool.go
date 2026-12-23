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

// PoolKindCount is what a named pool holds of one kind of account: its accounts that the vault
// holds, and those of them that can take a run now.
type PoolKindCount struct {
	Kind     string
	Accounts int
	Ready    int
}

// NamedPoolState is a named pool with what is in it now.
type NamedPoolState struct {
	Pool     NamedPool
	Kinds    []PoolKindCount // both kinds, always
	Accounts []string        // filing ids
	Keys     []string        // API key ids
}

// OpenPools is the named pools of a calling key. Pooled: the key was made with pools.
type OpenPools struct {
	Pooled bool
	Pools  []NamedPoolState
}

// PooledKey is a pooled API key with the name of its user.
type PooledKey struct {
	Key  APIKey
	User string
}

// NamedPoolSettings is everything an admin manages the named pools with.
type NamedPoolSettings struct {
	Pools    []NamedPoolState
	Accounts []PoolFiling
	Keys     []PooledKey
}

// KeyAccess is what a key that may send model requests reaches: a pooled key the accounts of its
// pools, by name; without any it reaches nothing.
type KeyAccess struct {
	UserID, KeyID string
	Pooled        bool
	Pools         []NamedPool
}

// LeaseAccess is an admitted lease token: its user, its id, when its lease runs out and its named
// pool, nil for none.
type LeaseAccess struct {
	UserID, TokenID string
	Until           time.Time
	Pool            *NamedPool
}
