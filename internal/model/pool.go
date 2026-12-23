package model

import "time"

// The account kinds of the pool.
const (
	KindClaude = "claude"
	KindCodex  = "codex"
)

// Gauge is one limit window of an account: how full, how bad, and when it resets.
type Gauge struct {
	Label         string
	Percent       float64
	Severity      string
	ResetsAt      *time.Time
	WindowSeconds int64
	Keep          float64 // the percent of this window the account keeps back now (its reserve, maybe run down)
}

// Usage is an account's windows as the last poll saw them.
type Usage struct {
	Session   Gauge
	Weekly    Gauge
	Scoped    *Gauge
	Extra     []Gauge
	FetchedAt time.Time
}

// PoolAccount is an account of the vault as the dashboard shows it, never a credential, with who
// owns it and who it is shared with (filled by the service).
type PoolAccount struct {
	Key          string
	Kind         string
	Email        string
	Label        string
	Plan         string
	Organization string
	APIKey       bool
	HasLogin     bool
	HasToken     bool
	NeedsReauth  bool
	Error        string
	BenchedUntil *time.Time
	BenchReason  string
	Reserve      float64
	ReserveMin   float64 // what the reserve runs down to once a window reaches it; the reserve when it does not
	Rank         int
	Usage        *Usage
	LiveRuns     int
	OwnerID      string
	SharedWith   []string
	Pools        []string // the names of the named pools it is in, filled by the service
}

// PoolRun is one run of serve: a lease token, or a session of an API key.
type PoolRun struct {
	ID       string
	Account  string
	UserID   string
	APIKeyID string
	Pool     string // the name of the named pool it runs in, "" for none
	FirstAt  time.Time
	LastAt   time.Time
	InFlight int
	Live     bool
	Usage    []RunUsage
}

// PoolFiling is one account the vault holds, under the id a named pool refers to (Account.ID).
type PoolFiling struct {
	ID, Key, Kind, Name string
	Ready               bool // it can take a run now
}

// RunUsage is a run's tokens and cost of one model since its first request.
type RunUsage struct {
	Model        string
	Billing      string
	Unpriced     bool
	Tokens       map[string]int64
	CostMicroUSD map[string]int64
}

// ChartRanges are the rundown's ranges, shortest first.
var ChartRanges = []string{"1h", "6h", "12h", "24h", "3d", "7d", "14d"}

// ChartRow is one account's rundown charts, drawn by the server's geometry (viewBox 0 0 320 106).
type ChartRow struct {
	AccountKey string
	Email      string
	Kind       string
	Charts     []Chart
}

// Chart is one limit window over the range: polylines, ticks, the kept band, the pool's stop and the
// window's schedule, in the SVG's coordinates; Since and AsOf bound the x axis in unix ms.
type Chart struct {
	ID          string
	Title       string
	Class       string
	Percent     float64
	Lines       []string
	EndX, EndY  float64
	Ticks       []ChartTick
	Reserve     float64 // kept back at the last poll
	RunsDown    bool    // the reserve runs down to RunsDownTo at the reset
	RunsDownTo  float64
	KeepY       float64 // the keep line at the left edge
	KeepLabelY  float64
	KeepLine    string // the keep line, sloped while the reserve runs down; "" without a reserve
	KeptArea    string // the band above it
	Stop        float64
	StopY       float64
	StopLabelY  float64
	Schedule    *ChartSegment
	Pace        string
	PaceWord    string
	ResetsAt    *time.Time // the window's reset, nil without one after the last poll
	Since, AsOf int64
	WarnY       *float64 // the 80 % line, nil inside the kept band
	CriticalY   *float64 // the 95 % line, nil inside the kept band
}

// Rundown is what the overview's charts show: a row of charts per account, and the pool chart per
// account kind and window.
type Rundown struct {
	Rows  []ChartRow
	Pools []PoolChart
}

// PoolChart is one kind's pool in one window (viewBox 0 0 960 280): every account's headroom stacked
// as a share of the pool, from the range behind the last poll (AsOf) through one window length ahead
// (Until), with the resets that raise it. Percents are of the pool: the accounts' plan weights.
type PoolChart struct {
	ID, Kind, Window, Title string
	Available, Budget       float64
	BudgetLine              string
	NowX                    float64
	Bands                   []PoolBand
	Ticks                   []ChartTick
	Resets                  []PoolReset
	Columns                 []PoolColumn
	Since, AsOf, Until      int64
}

// PoolBand is one account's headroom in a pool chart.
type PoolBand struct {
	AccountKey, Email, Plan string
	Weight, Available       float64
	Points                  string
}

// PoolReset is a moment an account's headroom grows: a reset seen in the history, or one ahead.
type PoolReset struct {
	X                         float64
	At                        time.Time
	AccountKey, Email, Window string
	Ahead                     bool
	Frees                     float64
}

// PoolColumn is every band's value at one moment, for the pointer.
type PoolColumn struct {
	X      float64
	At     int64
	Values []float64
}

// ChartTick is a label on the x axis.
type ChartTick struct {
	X     float64
	Label string
}

// ChartSegment is a straight line in the chart's coordinates.
type ChartSegment struct{ X1, Y1, X2, Y2 float64 }

// Overview is the dashboard's main view of the pool for one user.
type Overview struct {
	Accounts   []PoolAccount
	Runs       []PoolRun
	Order      []string
	CodexOrder []string
}

// UsageSample is one account's windows at one poll: the percents by gauge label (Session, Weekly,
// the model names), as the rundown charts read them.
type UsageSample struct {
	Account string
	At      time.Time
	Gauges  map[string]float64
}

// Filing is what an account operation wrote into the vault: the account's key, and Undo, which puts
// back what the write replaced (the entries it merged or overwrote, a ChatGPT login's auth.json) for
// a transaction that asked for it and did not commit. Undo keeps what changed since the write: a
// login the server refreshed meanwhile is never dropped.
type Filing struct {
	Key  string
	Undo func() error
}
