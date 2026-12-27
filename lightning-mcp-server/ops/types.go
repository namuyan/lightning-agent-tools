// Package ops implements the node-operations layer that sits on top of the
// upstream lightning-mcp-server: data model, channel health scoring, candidate
// generation, proposal validation and the agent briefing.
//
// Everything in this package is read-only with respect to the Lightning node.
// Writes to the node only ever happen in the separate `execute` mode
// (package executor), which runs as a different OS user with a restricted
// macaroon. See docs/lnops.md.
package ops

import "time"

// HealthLabel is the per-channel health classification (PROJECT.md §2.5).
type HealthLabel string

const (
	HealthHealthy  HealthLabel = "healthy"
	HealthWatch    HealthLabel = "watch"
	HealthDanger   HealthLabel = "danger"
	HealthCritical HealthLabel = "critical"
)

// Rank returns a sortable severity (higher is worse).
func (h HealthLabel) Rank() int {
	switch h {
	case HealthWatch:
		return 1
	case HealthDanger:
		return 2
	case HealthCritical:
		return 3
	default:
		return 0
	}
}

// Job is one of the agent job kinds.
type Job string

const (
	JobDaily  Job = "daily"
	JobWeekly Job = "weekly"
	JobAlert  Job = "alert"
)

// ValidJob reports whether j is a known job.
func ValidJob(j string) bool {
	switch Job(j) {
	case JobDaily, JobWeekly, JobAlert:
		return true
	}
	return false
}

// Proposal / action types (PROJECT.md §5.3).
const (
	ActionFeeUpdate        = "fee_update"
	ActionInboundFeeUpdate = "inbound_fee_update"
	ActionMaxHTLCUpdate    = "max_htlc_update"
	ActionRebalance        = "rebalance"
	ActionLoopOut          = "loop_out"
	ActionLoopIn           = "loop_in"
	ActionOpenChannel      = "open_channel"
	ActionCloseChannel     = "close_channel"
	ActionExperimentStart  = "experiment_start"
	ActionExperimentStop   = "experiment_stop"
	// ActionFeePolicyUpdate replaces the fee policy (the band table that
	// charge-lnd applies, IMPL 17). Always needs the owner's approval.
	ActionFeePolicyUpdate = "fee_policy_update"
)

// AllActions lists every action type the system knows about.
var AllActions = []string{
	ActionFeeUpdate, ActionInboundFeeUpdate, ActionMaxHTLCUpdate,
	ActionRebalance, ActionLoopOut, ActionLoopIn, ActionOpenChannel,
	ActionCloseChannel, ActionExperimentStart, ActionExperimentStop,
	ActionFeePolicyUpdate,
}

// ChannelMetrics is the per-channel input to health scoring and candidate
// generation. It is computed by the collector from ops.db.
type ChannelMetrics struct {
	ChanID       string `json:"chan_id"`
	PeerPubkey   string `json:"peer_pubkey"`
	CapacitySat  int64  `json:"capacity_sat"`
	LocalSat     int64  `json:"local_sat"`
	RemoteSat    int64  `json:"remote_sat"`
	Active       bool   `json:"active"`
	AgeDays      int    `json:"age_days"`
	Important    bool   `json:"important"` // top 20% by 30d volume
	InExperiment bool   `json:"in_experiment"`
	// ABGroup is "A" (LNDg Auto-Fees control group: hands off), "B"
	// (agent-managed) or "" (no A/B assignment).
	ABGroup string `json:"ab_group,omitempty"`

	// Failed HTLCs whose outgoing channel is this one, last 30 days.
	FailedInsufficient30d    int   `json:"failed_insufficient_30d"`
	FailedInsufficientSat30d int64 `json:"failed_insufficient_sat_30d"`

	// Days since the last forward that left through (out) or entered via
	// (in) this channel. -1 means "never seen".
	DaysSinceFwdOut int `json:"days_since_fwd_out"`
	DaysSinceFwdIn  int `json:"days_since_fwd_in"`

	Flow7dOutSat  int64 `json:"flow_7d_out_sat"`
	Flow7dInSat   int64 `json:"flow_7d_in_sat"`
	Flow30dOutSat int64 `json:"flow_30d_out_sat"`
	Flow30dInSat  int64 `json:"flow_30d_in_sat"`
	Fee30dSat     int64 `json:"fee_30d_sat"`

	// Trailing consecutive days with local ratio outside the mild
	// (20-80%) and severe (10-90%) bands.
	DaysOutsideMild   int `json:"days_outside_mild"`
	DaysOutsideSevere int `json:"days_outside_severe"`

	PeerUptime7dPct float64 `json:"peer_uptime_7d_pct"` // -1 if unknown
	InactiveHours   float64 `json:"inactive_hours"`     // current streak
	PeerOnline      bool    `json:"peer_online"`

	OurPolicyDisabled  bool `json:"our_policy_disabled"`
	PeerPolicyDisabled bool `json:"peer_policy_disabled"`
	StuckHTLCs         int  `json:"stuck_htlcs"`
	MinHTLCExpiryDelta int  `json:"min_htlc_expiry_blocks"` // -1 if none

	FeePPM           int64   `json:"fee_ppm"`
	BaseFeeMsat      int64   `json:"base_fee_msat"`
	InboundFeePPM    int64   `json:"inbound_fee_ppm"`
	MaxHTLCMsat      int64   `json:"max_htlc_msat"`
	HoursSinceChange float64 `json:"hours_since_policy_change"` // -1 if never
}

// LocalRatio returns local/capacity, or 0 when capacity is unknown.
func (m ChannelMetrics) LocalRatio() float64 {
	if m.CapacitySat <= 0 {
		return 0
	}
	return float64(m.LocalSat) / float64(m.CapacitySat)
}

// HealthResult is the output of scoring one channel.
type HealthResult struct {
	ChanID  string      `json:"chan_id"`
	Label   HealthLabel `json:"label"`
	Reasons []string    `json:"reasons"`
}

// Candidate is a server-computed action the agent can accept, modify or skip.
type Candidate struct {
	ID             string         `json:"id"`
	Date           string         `json:"date"`
	Kind           string         `json:"kind"` // fee | rebalance | loop | open | close
	Type           string         `json:"type"` // action type
	ChanID         string         `json:"chan_id,omitempty"`
	PeerPubkey     string         `json:"peer_pubkey,omitempty"`
	Action         map[string]any `json:"action"`
	Current        map[string]any `json:"current"`
	Reason         string         `json:"reason"`
	Facts          map[string]any `json:"facts"`
	ExpectedEffect string         `json:"expected_effect"`
	Health         HealthLabel    `json:"health"`
}

// Evidence is one data reference backing a proposal.
type Evidence struct {
	Source string         `json:"source,omitempty"`
	Query  string         `json:"query,omitempty"`
	ChanID string         `json:"chan_id,omitempty"`
	Field  string         `json:"field,omitempty"`
	Value  any            `json:"value,omitempty"`
	Values map[string]any `json:"values,omitempty"`
	Filter string         `json:"filter,omitempty"`
}

// Target identifies what a proposal acts on.
type Target struct {
	ChanID     string `json:"chan_id,omitempty"`
	PeerPubkey string `json:"peer_pubkey,omitempty"`
}

// Proposal is the full internal proposal format (PROJECT.md §5.3). The agent
// normally submits the short candidate form, which the server expands.
type Proposal struct {
	ID             string         `json:"id"`
	RunID          string         `json:"run_id,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
	Source         string         `json:"source"` // agent | human
	Decision       string         `json:"decision"`
	FromCandidate  string         `json:"from_candidate,omitempty"`
	Type           string         `json:"type"`
	Target         Target         `json:"target"`
	Action         map[string]any `json:"action"`
	Current        map[string]any `json:"current,omitempty"`
	Rationale      string         `json:"rationale"`
	Evidence       []Evidence     `json:"evidence"`
	ExpectedEffect string         `json:"expected_effect"`
	SuccessMetric  string         `json:"success_metric,omitempty"`
	ReviewAfter    string         `json:"review_after"`
	ExperimentID   string         `json:"experiment_id,omitempty"`
	Confidence     string         `json:"confidence,omitempty"`
	Alternatives   []string       `json:"alternatives_considered,omitempty"`
	Prediction     *Prediction    `json:"prediction,omitempty"`
	// SummaryJA is the agent's 1-3 sentence summary in Japanese for the
	// owner (shown on Telegram). Required from the remote endpoint.
	SummaryJA string `json:"summary_ja,omitempty"`
	// RequireApproval is set by the server for proposals that came in
	// over the remote (HTTP) MCP endpoint: the executor queues them for
	// human approval even when the guardrails would allow them.
	RequireApproval bool `json:"require_approval,omitempty"`
	// Challenge marks a proposal of the weekly challenge slot, which
	// exists only during dry-run (challenge.go).
	Challenge           bool        `json:"challenge,omitempty"`
	PredictionIfNothing *Prediction `json:"prediction_if_nothing,omitempty"`
}

// LedgerEntry is one row of the ledger table.
type LedgerEntry struct {
	TS         int64  `json:"ts"`
	ProposalID string `json:"proposal_id"`
	Type       string `json:"type"`
	ChanID     string `json:"chan_id,omitempty"`
	Verdict    string `json:"verdict"` // executed|dry_run|rejected|pending_approval|skipped|error|approved|human_rejected
	Reason     string `json:"reason,omitempty"`
	CostSat    int64  `json:"cost_sat"`
	Detail     string `json:"detail,omitempty"`
}

// Budget summarises the liquidity budget (PROJECT.md §6.4).
type Budget struct {
	MonthBudgetSat int64 `json:"month_budget_sat"`
	Income30dSat   int64 `json:"income_30d_sat"`
	FixedMarginSat int64 `json:"fixed_margin_sat"`
	Spent30dSat    int64 `json:"spent_sat"`
	RemainingSat   int64 `json:"remaining_sat"`
	Income90dSat   int64 `json:"income_90d_sat"`
	Cost90dSat     int64 `json:"cost_90d_sat"`
	Net90dSat      int64 `json:"net_90d_sat"`
	// Rebalance24hSat is the rebalance spend in the last 24 h.
	Rebalance24hSat int64 `json:"rebalance_24h_sat"`
	// OwnerSpent30dSat and OwnerCost90dSat are the costs of liquidity
	// actions the owner ran by hand (a Loop or rebalance that lnops did not
	// start). They are not part of spent_sat, so they do not use up the
	// agent's budget, but they are part of cost_90d_sat and net_90d_sat.
	OwnerSpent30dSat int64 `json:"owner_spent_30d_sat"`
	OwnerCost90dSat  int64 `json:"owner_cost_90d_sat"`
}

// ComputeBudget derives the budget from income and cost totals.
func ComputeBudget(income30, cost30, income90, cost90, margin int64) Budget {
	b := Budget{
		Income30dSat:   income30,
		FixedMarginSat: margin,
		MonthBudgetSat: income30 + margin,
		Spent30dSat:    cost30,
		Income90dSat:   income90,
		Cost90dSat:     cost90,
		Net90dSat:      income90 - cost90,
	}
	b.RemainingSat = b.MonthBudgetSat - b.Spent30dSat
	return b
}
