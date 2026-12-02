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
	Rank         int
	Usage        *Usage
	LiveRuns     int
	OwnerID      string
	SharedWith   []string
}

// PoolRun is one run of serve: a holo worker, or a session of an API key.
type PoolRun struct {
	ID         string
	Account    string
	EndpointID string
	UserID     string
	APIKeyID   string
	FirstAt    time.Time
	LastAt     time.Time
	InFlight   int
	Live       bool
	Usage      []RunUsage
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
	Reserve     float64
	KeepY       float64
	KeepLabelY  float64
	KeptHeight  float64
	Stop        float64
	StopY       float64
	StopLabelY  float64
	Schedule    *ChartSegment
	Pace        string
	PaceWord    string
	Since, AsOf int64
	WarnY       *float64 // the 80 % line, nil inside the kept band
	CriticalY   *float64 // the 95 % line, nil inside the kept band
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

// Handover is what a Mac hands a server (plan, scope 3): its accounts with their credentials, opaque
// to everything but core, which wrote them and reads them back; their usage history and reserves.
type Handover struct {
	Version   int
	Transfer  string
	CreatedAt time.Time
	Accounts  []HandoverAccount
	History   []UsageSample
	Reserves  map[string]float64
}

// HandoverAccount is one account of a handover: the vault entry as core stores it and, for a pooled
// ChatGPT login, its auth.json.
type HandoverAccount struct {
	Entry     []byte
	CodexAuth []byte
}

// HandoverFiling is what a server's vault did with a handover: every account it holds now, kept
// when the vault already held a newer login of it, and the keys that were new to it.
type HandoverFiling struct {
	Transfer string
	Accounts []HandoverFiled
	New      []string
}

// HandoverFiled is one account of a filing.
type HandoverFiled struct {
	Key  string
	Kept bool
}
