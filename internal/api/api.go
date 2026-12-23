// Package api holds the wire types of vibemon serve's API: what the livewire declarations read and
// answer, and what the generated TypeScript client of the dashboard is typed after (ARC-004).
package api

import "time"

// MeItem is the signed-in user, or the user of the API key.
type MeItem struct {
	ID       string   `json:"id"`
	Email    string   `json:"email"`
	Name     string   `json:"name"`
	Local    bool     `json:"local"`
	Role     string   `json:"role" enum:"admin,user"`
	Admin    bool     `json:"admin"`
	APIKeyID string   `json:"apiKeyId,omitempty"`
	Scopes   []string `json:"scopes"`
}

// GaugeItem is one limit window.
type GaugeItem struct {
	Label         string     `json:"label"`
	Percent       float64    `json:"percent"`
	Severity      string     `json:"severity"`
	ResetsAt      *time.Time `json:"resetsAt,omitempty"`
	WindowSeconds int64      `json:"windowSeconds,omitempty"`
	Keep          float64    `json:"keep"`
}

// UsageItem is an account's windows as the last poll saw them.
type UsageItem struct {
	Session   GaugeItem   `json:"session"`
	Weekly    GaugeItem   `json:"weekly"`
	Scoped    *GaugeItem  `json:"scoped,omitempty"`
	Extra     []GaugeItem `json:"extra,omitempty"`
	FetchedAt time.Time   `json:"fetchedAt"`
}

// AccountItem is an account of the pool; never a credential.
type AccountItem struct {
	ID           string     `json:"id"`
	Kind         string     `json:"kind" enum:"claude,codex"`
	Email        string     `json:"email"`
	Label        string     `json:"label,omitempty"`
	Plan         string     `json:"plan,omitempty"`
	Organization string     `json:"organization,omitempty"`
	APIKey       bool       `json:"apiKey"`
	HasLogin     bool       `json:"hasLogin"`
	HasToken     bool       `json:"hasToken"`
	NeedsReauth  bool       `json:"needsReauth"`
	Error        string     `json:"error,omitempty"`
	BenchedUntil *time.Time `json:"benchedUntil,omitempty"`
	BenchReason  string     `json:"benchReason,omitempty"`
	Reserve      float64    `json:"reserve"`
	ReserveMin   float64    `json:"reserveMin"`
	Rank         int        `json:"rank"`
	Usage        *UsageItem `json:"usage,omitempty"`
	LiveRuns     int        `json:"liveRuns"`
	OwnerID      string     `json:"ownerId,omitempty"`
	SharedWith   []string   `json:"sharedWith"`
	// Pools are the names of the named pools the account is in: for its owner and admins, else empty.
	Pools []string `json:"pools"`
}

// RunUsageItem is a run's tokens and cost of one model.
type RunUsageItem struct {
	Model        string           `json:"model"`
	Billing      string           `json:"billing"`
	Unpriced     bool             `json:"unpriced"`
	Tokens       map[string]int64 `json:"tokens"`
	CostMicroUSD map[string]int64 `json:"costMicroUsd"`
}

// RunItem is a run of serve: a lease token, or a session of an API key.
type RunItem struct {
	ID       string         `json:"id"`
	Account  string         `json:"account"`
	UserID   string         `json:"userId,omitempty"`
	APIKeyID string         `json:"apiKeyId,omitempty"`
	FirstAt  time.Time      `json:"firstAt"`
	LastAt   time.Time      `json:"lastAt"`
	InFlight int            `json:"inFlight"`
	Live     bool           `json:"live"`
	Usage    []RunUsageItem `json:"usage"`
	// Pool is the name of the run's named pool: for admins and the run's user; empty without one.
	Pool string `json:"pool,omitempty"`
}

// OverviewItem is the dashboard's main view.
type OverviewItem struct {
	Accounts   []AccountItem `json:"accounts"`
	Runs       []RunItem     `json:"runs"`
	Order      []string      `json:"order"`
	CodexOrder []string      `json:"codexOrder"`
}

// RundownParameters choose the range and the windows of the charts.
type RundownParameters struct {
	Range  string   `query:"range" enum:"1h,6h,12h,24h,3d,7d,14d"`
	Gauges []string `query:"gauges"`
}

// ChartTickItem is a label on a chart's x axis.
type ChartTickItem struct {
	X     float64 `json:"x"`
	Label string  `json:"label"`
}

// ChartSegmentItem is a straight line in a chart's coordinates.
type ChartSegmentItem struct {
	X1 float64 `json:"x1"`
	Y1 float64 `json:"y1"`
	X2 float64 `json:"x2"`
	Y2 float64 `json:"y2"`
}

// ChartItem is one window over the range, in the coordinates of viewBox 0 0 320 106.
type ChartItem struct {
	ID         string            `json:"id"`
	Title      string            `json:"title"`
	Class      string            `json:"class"`
	Percent    float64           `json:"percent"`
	Lines      []string          `json:"lines"`
	EndX       float64           `json:"endX"`
	EndY       float64           `json:"endY"`
	Ticks      []ChartTickItem   `json:"ticks"`
	Reserve    float64           `json:"reserve"`
	RunsDown   bool              `json:"runsDown"`
	RunsDownTo float64           `json:"runsDownTo"`
	KeepY      float64           `json:"keepY"`
	KeepLabelY float64           `json:"keepLabelY"`
	KeepLine   string            `json:"keepLine"`
	KeptArea   string            `json:"keptArea"`
	Stop       float64           `json:"stop"`
	StopY      float64           `json:"stopY"`
	StopLabelY float64           `json:"stopLabelY"`
	Schedule   *ChartSegmentItem `json:"schedule,omitempty"`
	Pace       string            `json:"pace"`
	PaceWord   string            `json:"paceWord"`
	ResetsAt   *time.Time        `json:"resetsAt,omitempty"`
	Since      int64             `json:"since"`
	AsOf       int64             `json:"asOf"`
	WarnY      *float64          `json:"warnY,omitempty"`
	CriticalY  *float64          `json:"criticalY,omitempty"`
}

// ChartRowItem is one account's charts.
type ChartRowItem struct {
	AccountID string      `json:"accountId"`
	Email     string      `json:"email"`
	Kind      string      `json:"kind"`
	Charts    []ChartItem `json:"charts"`
}

// PoolBandItem is one account's headroom in a pool chart, stacked on the bands before it.
type PoolBandItem struct {
	AccountID string  `json:"accountId"`
	Email     string  `json:"email"`
	Plan      string  `json:"plan"`
	Weight    float64 `json:"weight"`
	Available float64 `json:"available"`
	Points    string  `json:"points"`
}

// PoolResetItem is a moment an account's headroom grows, seen in the history or ahead.
type PoolResetItem struct {
	X         float64   `json:"x"`
	At        time.Time `json:"at"`
	AccountID string    `json:"accountId"`
	Email     string    `json:"email"`
	Window    string    `json:"window"`
	Ahead     bool      `json:"ahead"`
	Frees     float64   `json:"frees"`
}

// PoolColumnItem is every band's value at one moment, in percent of the pool.
type PoolColumnItem struct {
	X      float64   `json:"x"`
	At     int64     `json:"at"`
	Values []float64 `json:"values"`
}

// PoolChartItem is one account kind's pool in one window, in the coordinates of viewBox 0 0 960 280;
// percents are of the pool, its accounts weighted by plan.
type PoolChartItem struct {
	ID         string           `json:"id"`
	Kind       string           `json:"kind" enum:"claude,codex"`
	Window     string           `json:"window" enum:"weekly,model,session"`
	Title      string           `json:"title"`
	Available  float64          `json:"available"`
	Budget     float64          `json:"budget"`
	BudgetLine string           `json:"budgetLine"`
	NowX       float64          `json:"nowX"`
	Bands      []PoolBandItem   `json:"bands"`
	Ticks      []ChartTickItem  `json:"ticks"`
	Resets     []PoolResetItem  `json:"resets"`
	Columns    []PoolColumnItem `json:"columns"`
	Since      int64            `json:"since"`
	AsOf       int64            `json:"asOf"`
	Until      int64            `json:"until"`
}

// RundownItem is the charts of the accounts the user may use, and their pools.
type RundownItem struct {
	Range  string          `json:"range"`
	Ranges []string        `json:"ranges"`
	Rows   []ChartRowItem  `json:"rows"`
	Pools  []PoolChartItem `json:"pools"`
}

// UserItem is a user as the user list and the share picker show them; a local user signs in with
// its username and a password instead of through the IdP.
type UserItem struct {
	ID          string     `json:"id"`
	Email       string     `json:"email"`
	Name        string     `json:"name"`
	Local       bool       `json:"local"`
	Username    string     `json:"username,omitempty"`
	Role        string     `json:"role" enum:"admin,user"`
	Active      bool       `json:"active"`
	CreatedAt   time.Time  `json:"createdAt"`
	LastLoginAt *time.Time `json:"lastLoginAt,omitempty"`
}

// KeyItem is an API key, never its secret: the prefix is the key's start (vmk_ and its id's first
// eight characters) to recognise it by.
type KeyItem struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	Scopes     []string   `json:"scopes"`
	CreatedAt  time.Time  `json:"createdAt"`
	ExpiresAt  *time.Time `json:"expiresAt"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
	RevokedAt  *time.Time `json:"revokedAt"`
	// Pooled: the key was made with named pools and reaches the accounts of Pools and no others;
	// with none left it reaches nothing.
	Pooled bool     `json:"pooled"`
	Pools  []string `json:"pools"`
}

// CreatedKeyItem is a new key with its text, the secret, shown once.
type CreatedKeyItem struct {
	KeyItem
	Secret string `json:"secret"`
}

// AuditItem is one entry of the audit log.
type AuditItem struct {
	ID         string    `json:"id"`
	At         time.Time `json:"at"`
	UserID     string    `json:"userId,omitempty"`
	Actor      string    `json:"actor"`
	RealActor  string    `json:"realActor"`
	ActorName  string    `json:"actorName"`
	Action     string    `json:"action"`
	Summary    string    `json:"summary"`
	Parameters string    `json:"parameters"`
	Status     int       `json:"status"`
	DurationMs int64     `json:"durationMs"`
}

// AccountParameters name one account.
type AccountParameters struct {
	ID string `path:"id"`
}

// ShareParameters name one share of an account.
type ShareParameters struct {
	ID     string `path:"id"`
	UserID string `path:"userId"`
}

// KindParameters name an account kind.
type KindParameters struct {
	Kind string `path:"kind" enum:"claude,codex"`
}

// UserParameters name one user.
type UserParameters struct {
	ID string `path:"id"`
}

// KeyParameters name one API key.
type KeyParameters struct {
	ID string `path:"id"`
}

// AddAccountRequest adds an account: a Claude login (Claude Code's .credentials.json) or setup-token
// (with its email), a ChatGPT login (codex's auth.json, optionally the email it must be), or an API
// key of either kind (with its name and a monthly budget in US dollars, 0 for none).
type AddAccountRequest struct {
	Kind       string  `json:"kind" validate:"required,oneof=claude codex"`
	Method     string  `json:"method" validate:"required,oneof=login token key"`
	Credential string  `json:"credential" validate:"required,max=65536"`
	Email      string  `json:"email,omitempty" validate:"omitempty,max=254"`
	Name       string  `json:"name,omitempty" validate:"omitempty,max=64"`
	BudgetUSD  float64 `json:"budgetUsd,omitempty" validate:"gte=0"`
}

// ReserveRequest keeps a percent of every window of an account out of the pool; 0 removes it. Min,
// when sent, is what a window's reserve runs down to by its reset once the window reaches it; at
// the reserve or above it the reserve stays whole. Without it the minimum set before stays.
type ReserveRequest struct {
	Percent float64  `json:"percent" validate:"gte=0,lte=100"`
	Min     *float64 `json:"min,omitempty" validate:"omitempty,gte=0,lte=100"`
}

// ShareRequest shares an account with a user.
type ShareRequest struct {
	UserID string `json:"userId" validate:"required,uuid"`
}

// OrderRequest is a kind's order: account ids and, for Claude, auto.
type OrderRequest struct {
	Keys []string `json:"keys" validate:"max=200"`
}

// CreateKeyRequest issues an API key of the caller.
type CreateKeyRequest struct {
	Name      string     `json:"name" validate:"required,max=100"`
	Scopes    []string   `json:"scopes" validate:"required,min=1,dive,oneof=read write inference lease"`
	ExpiresAt *time.Time `json:"expiresAt"`
	// Pools makes a pooled key of the named pools with these ids (GET /pools/settings): admins only, and
	// not with the scopes read or write. A key made without never gets one.
	Pools []string `json:"pools,omitempty" validate:"max=200"`
}

// RoleRequest sets a user's role.
type RoleRequest struct {
	Role string `json:"role" validate:"required,oneof=admin user"`
}

// CreateLocalUserRequest creates a local user: the username they sign in with (1 to 64 of a-z, 0-9,
// '.', '_', '-', stored lower case), the name others see (the username when empty), an optional
// email and the role (user when empty).
type CreateLocalUserRequest struct {
	Username string `json:"username" validate:"required,max=64"`
	Name     string `json:"name" validate:"max=200"`
	Email    string `json:"email" validate:"omitempty,email,max=320"`
	Role     string `json:"role" validate:"omitempty,oneof=admin user"`
}

// CreatedLocalUserItem is a new local user with its generated password, shown once.
type CreatedLocalUserItem struct {
	UserItem
	Password string `json:"password"`
}

// PasswordItem is a local user's new generated password, shown once.
type PasswordItem struct {
	Password string `json:"password"`
}

// ChangePasswordRequest replaces the caller's own password: the current one and the new one, at
// least 12 characters.
type ChangePasswordRequest struct {
	Current string `json:"current" validate:"required,max=128"`
	New     string `json:"new" validate:"required,min=12,max=128"`
}

// ActiveRequest signs a user in or out for good.
type ActiveRequest struct {
	Active bool `json:"active"`
}

// NamedPoolKindItem is what a named pool holds of one kind of account: its accounts, and how many of
// them can take a run now.
type NamedPoolKindItem struct {
	Kind     string `json:"kind" enum:"claude,codex"`
	Accounts int    `json:"accounts"`
	Ready    int    `json:"ready"`
}

// NamedPoolItem is a named pool that the caller's key may use; kinds holds both kinds, always.
type NamedPoolItem struct {
	Name  string              `json:"name"`
	Title string              `json:"title"`
	Kinds []NamedPoolKindItem `json:"kinds"`
}

// NamedPoolsItem is the named pools of the calling key, sorted by name. pooled: the key was made with
// pools; without any left it reaches nothing. A key without pools and a browser session are not pooled.
type NamedPoolsItem struct {
	Pooled bool            `json:"pooled"`
	Items  []NamedPoolItem `json:"items"`
}

// MintTokenRequest asks for a lease token: label is the client's, 1 to 200 of A-Z a-z 0-9 . _ : -;
// leaseSeconds 60 to 3600, 900 when absent.
// pool names the named pool the lease stays in; absent or empty: none is named.
type MintTokenRequest struct {
	Label        string `json:"label" validate:"required"`
	LeaseSeconds *int   `json:"leaseSeconds,omitempty"`
	Pool         string `json:"pool,omitempty"`
}

// MintedTokenItem is a minted lease token: the token's text is answered once. pool is the
// named pool of the lease, empty without one.
type MintedTokenItem struct {
	ID         string    `json:"id"`
	Token      string    `json:"token"`
	Label      string    `json:"label"`
	LeaseUntil time.Time `json:"leaseUntil"`
	Pool       string    `json:"pool"`
}

// TokenParameters name a lease token.
type TokenParameters struct {
	ID string `path:"id"`
}

// ExtendTokenRequest sets the lease to leaseSeconds from now: 60 to 3600, 900 when absent.
type ExtendTokenRequest struct {
	LeaseSeconds *int `json:"leaseSeconds,omitempty"`
}

// TokenLeaseItem is a lease token's lease after an extension.
type TokenLeaseItem struct {
	ID         string    `json:"id"`
	LeaseUntil time.Time `json:"leaseUntil"`
}

// UsageParameters name the label whose usage is read.
type UsageParameters struct {
	Label string `query:"label"`
}

// UsageEntryItem is the tokens and cost of one model, kind and billing.
type UsageEntryItem struct {
	Model        string `json:"model"`
	Kind         string `json:"kind" enum:"input,output,cache-read,cache-write"`
	Billing      string `json:"billing" enum:"list,billed"`
	Tokens       int64  `json:"tokens"`
	CostMicroUSD int64  `json:"costMicroUsd"`
	Unpriced     bool   `json:"unpriced"`
}

// LabelUsageItem is a label's usage: the totals over every token of the caller's user with it. final: every such
// token is revoked or lapsed and none has a request in flight; unmetered: requests whose usage is not
// complete (the totals are complete only when it is 0).
type LabelUsageItem struct {
	Label     string           `json:"label"`
	Final     bool             `json:"final"`
	Unmetered int64            `json:"unmetered"`
	Entries   []UsageEntryItem `json:"entries"`
}

// NamedPoolSettingItem is a named pool as an admin manages it: its accounts by filing id and the
// pooled keys authorized on it, by id.
type NamedPoolSettingItem struct {
	// ID is what the admin routes name the pool by: a pool made again under a name has another one.
	ID       string              `json:"id"`
	Name     string              `json:"name"`
	Title    string              `json:"title"`
	Kinds    []NamedPoolKindItem `json:"kinds"`
	Accounts []string            `json:"accounts"`
	Keys     []string            `json:"keys"`
}

// NamedPoolAccountItem is an account that can be put into a named pool. ID is the id of its filing:
// an account removed and added again has a new one, and is in no pool.
type NamedPoolAccountItem struct {
	ID   string `json:"id"`
	Kind string `json:"kind" enum:"claude,codex"`
	Name string `json:"name"`
}

// NamedPoolKeyItem is a pooled key of any user that is not revoked. User is the name of its user,
// the email without one.
type NamedPoolKeyItem struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Prefix string   `json:"prefix"`
	User   string   `json:"user"`
	Pools  []string `json:"pools"`
}

// NamedPoolSettingsItem is what an admin manages the named pools with: the pools by name, every
// account and every pooled key that is not revoked.
type NamedPoolSettingsItem struct {
	Pools    []NamedPoolSettingItem `json:"pools"`
	Accounts []NamedPoolAccountItem `json:"accounts"`
	Keys     []NamedPoolKeyItem     `json:"keys"`
}

// NamedPoolParameters name one named pool by its id, so that an action on a pool deleted meanwhile
// never reaches one made again under its name.
type NamedPoolParameters struct {
	ID string `path:"id"`
}

// NamedPoolAccountParameters name one account of a named pool, by its filing id.
type NamedPoolAccountParameters struct {
	ID        string `path:"id"`
	AccountID string `path:"accountId"`
}

// NamedPoolKeyParameters name one key of a named pool.
type NamedPoolKeyParameters struct {
	ID    string `path:"id"`
	KeyID string `path:"keyId"`
}

// CreateNamedPoolRequest makes a named pool. Name is what clients send: 1 to 63 of a-z 0-9 and -,
// neither first nor last a -. Title is for people, 1 to 100 characters.
type CreateNamedPoolRequest struct {
	Name  string `json:"name" validate:"required,max=63"`
	Title string `json:"title" validate:"required,max=100"`
}

// NamedPoolTitleRequest renames what a named pool is called for people; its name stays.
type NamedPoolTitleRequest struct {
	Title string `json:"title" validate:"required,max=100"`
}
