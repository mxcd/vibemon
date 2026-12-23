package model

import "time"

// LeaseToken is a credential a client minted with a key of the scope lease for one unit of work: it
// belongs to the key's user (not to the key), carries the client's opaque label and is admitted by
// the proxy while its lease runs and it is not revoked. Its secret is only ever held as its hash.
type LeaseToken struct {
	ID         string
	UserID     string
	Label      string
	SecretHash string
	CreatedAt  time.Time
	LeaseUntil time.Time
	RevokedAt  *time.Time
	// PoolID is the named pool the token was minted for; "" for none. The pool may be gone since.
	PoolID string
	// Unmetered is how many of its requests' usage was not complete, as written so far.
	Unmetered int64
}

// Over reports whether the token admits nothing at now: revoked, or its lease ran out.
func (t *LeaseToken) Over(now time.Time) bool { return t.RevokedAt != nil || !now.Before(t.LeaseUntil) }

// LeaseUsageLine is a lease token's tokens and cost of one model, kind and billing. Kind is input,
// output, cache-read or cache-write; Billing list (a subscription answered) or billed (an API key);
// Unpriced when the price table has no price for the model (its cost is an upper bound).
type LeaseUsageLine struct {
	Model        string
	Kind         string
	Billing      string
	Tokens       int64
	CostMicroUSD int64
	Unpriced     bool
}

// LeaseUsage is a lease token's usage as the proxy holds it before it reaches the database: what it
// used and its unmetered requests since the last write, and its requests in flight.
type LeaseUsage struct {
	TokenID   string
	Lines     []LeaseUsageLine
	Unmetered int64
	InFlight  int
}

// LeaseBatch is usage the proxy moves into the database in one step: its id makes a replay of it
// (after a crash between the database's commit and the proxy's acknowledgement) add nothing.
type LeaseBatch struct {
	ID    string
	Usage []LeaseUsage
}

// LabelUsage is the usage of every token of a user with one label.
type LabelUsage struct {
	Label     string
	Final     bool
	Unmetered int64
	Lines     []LeaseUsageLine
}
