package ops

import (
	"fmt"
	"math"
	"sort"
	"time"
)

// Limits are the agent-facing limits. The Executor enforces its own copy
// (guardrails.yaml); these are used to keep candidates inside them.
type Limits struct {
	MaxProposalsDaily  int   `json:"max_proposals_daily" yaml:"max_proposals_daily"`
	MaxProposalsWeekly int   `json:"max_proposals_weekly" yaml:"max_proposals_weekly"`
	FeeStepMaxPct      int   `json:"fee_step_max_pct" yaml:"fee_step_max_pct"`
	FeeStepFromZeroPPM int64 `json:"fee_step_from_zero_ppm" yaml:"fee_step_from_zero_ppm"`
	FeeMinPPM          int64 `json:"fee_min_ppm" yaml:"fee_min_ppm"`
	FeeMaxPPM          int64 `json:"fee_max_ppm" yaml:"fee_max_ppm"`
	InboundMinPPM      int64 `json:"inbound_min_ppm" yaml:"inbound_min_ppm"`
	InboundStepPPM     int64 `json:"inbound_step_ppm" yaml:"inbound_step_ppm"`
	MinChangeHours     int   `json:"min_change_interval_hours" yaml:"min_change_interval_hours"`
	FixedMarginSat     int64 `json:"fixed_margin_sat" yaml:"fixed_margin_sat"`

	// FeePolicyActive is set by the collector when a fee policy is
	// approved: charge-lnd then owns the fees, and no fee_update candidates
	// are made (IMPL 17). Not read from guardrails.yaml.
	FeePolicyActive bool `json:"-" yaml:"-"`

	// Circular rebalance (PROJECT.md §6.2): cost per rebalance <= target
	// channel fee ppm x RebalanceFeeFactor, plus a 24 h spend cap.
	RebalanceFeeFactor      float64 `json:"rebalance_fee_factor" yaml:"rebalance_fee_factor"`
	RebalanceMinAmountSat   int64   `json:"rebalance_min_amount_sat" yaml:"rebalance_min_amount_sat"`
	RebalanceMaxAmountSat   int64   `json:"rebalance_max_amount_sat" yaml:"rebalance_max_amount_sat"`
	RebalanceDailyBudgetSat int64   `json:"rebalance_daily_budget_sat" yaml:"rebalance_daily_budget_sat"`
	// A candidate's fee ceiling is its quote x RebalanceQuoteFactor (never
	// above the factor above).
	RebalanceQuoteFactor float64 `json:"rebalance_quote_factor" yaml:"rebalance_quote_factor"`
	// Guide limits, shown as a colour on approval (IMPL 18): cost rate (%)
	// and days of stock after the refill. 0 disables.
	RebalanceCostGuidePct   int `json:"rebalance_cost_guide_pct" yaml:"rebalance_cost_guide_pct"`
	RebalanceStockGuideDays int `json:"rebalance_stock_guide_days" yaml:"rebalance_stock_guide_days"`

	// Loop.
	// Probes (probe.go): payments that cannot settle, to see whether the
	// route of a rebalance works. Shown only, never used for a limit.
	ProbeEnabled    bool  `json:"probe_enabled" yaml:"probe_enabled"`
	ProbeDailyMax   int   `json:"probe_daily_max" yaml:"probe_daily_max"`
	ProbeAmountSat  int64 `json:"probe_amount_sat" yaml:"probe_amount_sat"`
	ProbeTimeoutSec int   `json:"probe_timeout_sec" yaml:"probe_timeout_sec"`
	ProbeFreshMin   int   `json:"probe_fresh_min" yaml:"probe_fresh_min"`

	LoopMaxCostPPM       int64 `json:"loop_max_cost_ppm" yaml:"loop_max_cost_ppm"`
	LoopMaxAmountSat     int64 `json:"loop_max_amount_sat" yaml:"loop_max_amount_sat"`
	LoopMaxRoutingFeePPM int64 `json:"loop_max_routing_fee_ppm" yaml:"loop_max_routing_fee_ppm"`
	LoopSweepConfTarget  int64 `json:"loop_sweep_conf_target" yaml:"loop_sweep_conf_target"`

	// Channel open / close (always human-approved).
	OpenMaxAmountSat   int64   `json:"open_max_amount_sat" yaml:"open_max_amount_sat"`
	OpenMinAmountSat   int64   `json:"open_min_amount_sat" yaml:"open_min_amount_sat"`
	OpenMaxSatPerVB    float64 `json:"open_max_sat_per_vb" yaml:"open_max_sat_per_vb"`
	OpenMaxPaybackDays int64   `json:"open_max_payback_days" yaml:"open_max_payback_days"`
	CloseIdleDays      int     `json:"close_idle_days" yaml:"close_idle_days"`
	CloseMaxSatPerVB   float64 `json:"close_max_sat_per_vb" yaml:"close_max_sat_per_vb"`

	// Experiments (PROJECT.md §7).
	ExperimentsMaxConcurrent int `json:"experiments_max_concurrent" yaml:"experiments_max_concurrent"`
	ExperimentMinDays        int `json:"experiment_min_days" yaml:"experiment_min_days"`

	// Agent liveness: alert when the last finished daily / weekly run
	// (ops_end_run) is older than this. 0 disables the check. No alert is
	// raised before the first run of that job ever finished.
	AgentDailyMaxHours int `json:"agent_daily_max_hours" yaml:"agent_daily_max_hours"`
	AgentWeeklyMaxDays int `json:"agent_weekly_max_days" yaml:"agent_weekly_max_days"`
}

// DefaultLimits returns the initial values from PROJECT.md §6.2.
func DefaultLimits() Limits {
	return Limits{
		MaxProposalsDaily:  5,
		MaxProposalsWeekly: 8,
		FeeStepMaxPct:      25,
		FeeStepFromZeroPPM: 50,
		FeeMinPPM:          0,
		FeeMaxPPM:          6000,
		InboundMinPPM:      -500,
		InboundStepPPM:     50,
		MinChangeHours:     24,
		FixedMarginSat:     0,

		RebalanceFeeFactor:      0.8,
		RebalanceMinAmountSat:   50_000,
		RebalanceMaxAmountSat:   1_000_000,
		RebalanceDailyBudgetSat: 2_000,
		RebalanceQuoteFactor:    2,
		RebalanceCostGuidePct:   50,
		RebalanceStockGuideDays: 30,

		ProbeDailyMax:   4,
		ProbeAmountSat:  500_000,
		ProbeTimeoutSec: 60,
		ProbeFreshMin:   60,

		LoopMaxCostPPM:       5_000,
		LoopMaxAmountSat:     2_000_000,
		LoopMaxRoutingFeePPM: 1_000,
		LoopSweepConfTarget:  100,

		OpenMaxAmountSat:   2_000_000,
		OpenMinAmountSat:   500_000,
		OpenMaxSatPerVB:    10,
		OpenMaxPaybackDays: 365,
		CloseIdleDays:      90,
		CloseMaxSatPerVB:   10,

		ExperimentsMaxConcurrent: 2,
		ExperimentMinDays:        14,

		AgentDailyMaxHours: 36,
		AgentWeeklyMaxDays: 9,
	}
}

// AgentOverdue reports whether the agent's last finished run of a job is
// older than allowed. It returns false while the job never ran (the agent
// is not set up yet) or the check is disabled (max <= 0).
func AgentOverdue(last *RunRecord, now time.Time, max time.Duration) (bool, string) {
	if last == nil || max <= 0 {
		return false, ""
	}
	age := now.Sub(last.EndedAt)
	if age <= max {
		return false, ""
	}
	return true, fmt.Sprintf("agent %s run has not finished for %.0f h (last %s, limit %.0f h): check the Muse schedule and the remote MCP endpoint",
		last.Job, age.Hours(), last.EndedAt.UTC().Format("2006-01-02 15:04 UTC"), max.Hours())
}

// MaxProposals returns the per-run proposal limit for a job.
func (l Limits) MaxProposals(job Job) int {
	switch job {
	case JobDaily:
		return l.MaxProposalsDaily
	case JobWeekly:
		return l.MaxProposalsWeekly
	default:
		return 0
	}
}

// FeeDown returns the next lower fee within the step limit.
func (l Limits) FeeDown(cur int64) int64 {
	n := int64(math.Floor(float64(cur) * (1 - float64(l.FeeStepMaxPct)/100)))
	if n >= cur {
		n = cur - 1
	}
	if n < l.FeeMinPPM {
		n = l.FeeMinPPM
	}
	return n
}

// FeeUp returns the next higher fee within the step limit.
func (l Limits) FeeUp(cur int64) int64 {
	var n int64
	if cur <= 0 {
		n = l.FeeStepFromZeroPPM
	} else {
		n = int64(math.Floor(float64(cur) * (1 + float64(l.FeeStepMaxPct)/100)))
		if n <= cur {
			n = cur + 1
		}
	}
	if n > l.FeeMaxPPM {
		n = l.FeeMaxPPM
	}
	return n
}

// GenerateFeeCandidates builds zero-cost recovery candidates (fee and inbound
// fee changes) for channels labelled watch or danger. Healthy and critical
// channels never get candidates: healthy ones need none, critical ones go to
// the human.
//
// Direction conventions (local ratio = local / capacity):
//   - local heavy (>= 0.8): we need outbound flow → lower outbound fee,
//     and remove any inbound discount that keeps pulling liquidity in.
//   - local light (<= 0.2): we need inbound flow → add an inbound discount;
//     if the channel is actively draining, also offer a modest fee raise.
//   - balanced but idle: lower outbound fee to restart flow.
func GenerateFeeCandidates(date string, metrics []ChannelMetrics,
	health map[string]HealthResult, l Limits) []Candidate {

	sorted := append([]ChannelMetrics(nil), metrics...)
	sort.SliceStable(sorted, func(i, j int) bool {
		hi, hj := health[sorted[i].ChanID].Label.Rank(), health[sorted[j].ChanID].Label.Rank()
		if hi != hj {
			return hi > hj
		}
		return sorted[i].ChanID < sorted[j].ChanID
	})

	var out []Candidate
	seq := 0
	add := func(c Candidate) {
		if l.FeePolicyActive && c.Type == ActionFeeUpdate {
			return // charge-lnd sets the fees
		}
		seq++
		c.ID = fmt.Sprintf("cand-%s-%04d", compactDate(date), seq)
		c.Date = date
		c.Kind = "fee"
		out = append(out, c)
	}

	for _, m := range sorted {
		h := health[m.ChanID]
		if h.Label != HealthWatch && h.Label != HealthDanger {
			continue
		}
		if m.ABGroup == "A" {
			continue // control group: LNDg Auto-Fees owns this channel
		}
		if m.HoursSinceChange >= 0 && m.HoursSinceChange < float64(l.MinChangeHours) {
			continue
		}
		ratio := m.LocalRatio()
		facts := map[string]any{
			"local_ratio":        round2(ratio),
			"capacity_sat":       m.CapacitySat,
			"days_since_fwd_out": m.DaysSinceFwdOut,
			"days_since_fwd_in":  m.DaysSinceFwdIn,
			"flow_7d_out_sat":    m.Flow7dOutSat,
			"flow_7d_in_sat":     m.Flow7dInSat,
			"fee_30d_sat":        m.Fee30dSat,
			"health_reasons":     h.Reasons,
		}
		current := map[string]any{
			"fee_ppm":         m.FeePPM,
			"base_fee_msat":   m.BaseFeeMsat,
			"inbound_fee_ppm": m.InboundFeePPM,
			"local_ratio":     round2(ratio),
		}
		base := Candidate{ChanID: m.ChanID, PeerPubkey: m.PeerPubkey,
			Current: current, Facts: facts, Health: h.Label}

		switch {
		case ratio >= 0.8:
			if m.FeePPM > l.FeeMinPPM {
				c := base
				c.Type = ActionFeeUpdate
				nf := l.FeeDown(m.FeePPM)
				c.Action = map[string]any{"fee_ppm": nf}
				c.Reason = "local_heavy_lower_fee"
				c.ExpectedEffect = fmt.Sprintf(
					"Cheaper outbound route (%d→%d ppm) should restart outbound flow and lower local ratio from %.2f.",
					m.FeePPM, nf, ratio)
				add(c)
			}
			if m.InboundFeePPM < 0 {
				c := base
				c.Type = ActionInboundFeeUpdate
				c.Action = map[string]any{"inbound_fee_ppm": int64(0)}
				c.Reason = "local_heavy_remove_inbound_discount"
				c.ExpectedEffect = fmt.Sprintf(
					"Removing inbound discount (%d→0 ppm) stops attracting more inbound flow into a channel already at %.2f local.",
					m.InboundFeePPM, ratio)
				add(c)
			}
		case ratio <= 0.2:
			if m.InboundFeePPM > l.InboundMinPPM {
				c := base
				c.Type = ActionInboundFeeUpdate
				ni := m.InboundFeePPM - l.InboundStepPPM
				if ni > 0 {
					ni = 0
				}
				if ni < l.InboundMinPPM {
					ni = l.InboundMinPPM
				}
				c.Action = map[string]any{"inbound_fee_ppm": ni}
				c.Reason = "local_light_inbound_discount"
				c.ExpectedEffect = fmt.Sprintf(
					"Inbound discount (%d→%d ppm) makes routes entering via this channel cheaper, raising local ratio from %.2f at no cost.",
					m.InboundFeePPM, ni, ratio)
				add(c)
			}
			if m.Flow7dOutSat > 0 && m.FeePPM < l.FeeMaxPPM {
				c := base
				c.Type = ActionFeeUpdate
				nf := l.FeeUp(m.FeePPM)
				c.Action = map[string]any{"fee_ppm": nf}
				c.Reason = "local_light_draining_raise_fee"
				c.ExpectedEffect = fmt.Sprintf(
					"Raising fee (%d→%d ppm) slows the outbound drain (%d sat/7d) while earning more per forward.",
					m.FeePPM, nf, m.Flow7dOutSat)
				add(c)
			}
		default:
			if idleDays(m) >= 14 && m.FeePPM > l.FeeMinPPM {
				c := base
				c.Type = ActionFeeUpdate
				nf := l.FeeDown(m.FeePPM)
				c.Action = map[string]any{"fee_ppm": nf}
				c.Reason = "idle_lower_fee"
				c.ExpectedEffect = fmt.Sprintf(
					"Channel idle for %d days; lowering fee (%d→%d ppm) should bring forwards back.",
					idleDays(m), m.FeePPM, nf)
				add(c)
			}
		}
	}
	return out
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }

func compactDate(d string) string {
	out := make([]byte, 0, len(d))
	for i := 0; i < len(d); i++ {
		if d[i] != '-' {
			out = append(out, d[i])
		}
	}
	return string(out)
}
