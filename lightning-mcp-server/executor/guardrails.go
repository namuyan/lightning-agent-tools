// Package executor implements the `execute` mode (PROJECT.md §6): it reads
// queued proposals, re-validates them, applies hard limits from
// guardrails.yaml, and either executes them with a restricted macaroon,
// queues them for human approval, or rejects them. Every outcome is written
// to the ledger table.
package executor

import (
	"fmt"
	"math"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

// Guardrails holds every hard limit. It is loaded from guardrails.yaml,
// which the agent user can read but not write.
type Guardrails struct {
	// DryRun records what would happen without touching the node.
	// Defaults to true; set false only after a dry-run week (§17.5).
	DryRun bool `yaml:"dry_run" json:"dry_run"`
	// FeePolicyDryRun lets charge-lnd (the approved fee table) leave
	// dry-run on its own while proposals and Loop stay in dry-run. Unset, it
	// follows dry_run. charge-lnd changes fees only when this is false AND
	// the wrapper did not pass --fee-policy-dry-run
	// (LNOPS_FEEPOLICY_FORCE_DRY_RUN=0 in .env).
	FeePolicyDryRun *bool `yaml:"fee_policy_dry_run,omitempty" json:"fee_policy_dry_run,omitempty"`
	// FeeForceDry is set by --fee-policy-dry-run.
	FeeForceDry bool `yaml:"-" json:"-"`

	Limits ops.Limits           `yaml:"limits" json:"limits"`
	Health ops.HealthThresholds `yaml:"health" json:"health"`

	MaxHTLCMinPct  float64 `yaml:"max_htlc_min_pct" json:"max_htlc_min_pct"`
	MaxHTLCMaxPct  float64 `yaml:"max_htlc_max_pct" json:"max_htlc_max_pct"`
	MaxBaseFeeMsat int64   `yaml:"max_base_fee_msat" json:"max_base_fee_msat"`

	// AutoActions run without a human; ApprovalActions wait in
	// approvals/pending. Anything else is rejected.
	AutoActions     []string `yaml:"auto_actions" json:"auto_actions"`
	ApprovalActions []string `yaml:"approval_actions" json:"approval_actions"`

	// RebalanceCmd was the external rebalancer. lnops now pays through lnd
	// itself (LndRebalancer); the key is still accepted when empty so that
	// existing files load.
	RebalanceCmd []string `yaml:"rebalance_cmd" json:"rebalance_cmd"`

	// HaltAfterErrors creates the HALT file after this many execution
	// errors in one run.
	HaltAfterErrors int `yaml:"halt_after_errors" json:"halt_after_errors"`
}

// DefaultGuardrails returns the initial values (PROJECT.md §6.2).
func DefaultGuardrails() Guardrails {
	return Guardrails{
		DryRun:         true,
		Limits:         ops.DefaultLimits(),
		Health:         ops.DefaultHealthThresholds(),
		MaxHTLCMinPct:  10,
		MaxHTLCMaxPct:  99,
		MaxBaseFeeMsat: 1000,
		AutoActions: []string{ops.ActionFeeUpdate, ops.ActionInboundFeeUpdate, ops.ActionMaxHTLCUpdate,
			ops.ActionExperimentStart, ops.ActionExperimentStop},
		ApprovalActions: []string{ops.ActionRebalance, ops.ActionLoopOut, ops.ActionLoopIn,
			ops.ActionOpenChannel, ops.ActionCloseChannel},
		HaltAfterErrors: 3,
	}
}

// CurrentPolicy is the live state of our side of a channel, read from lnd
// right before evaluation (never taken from the proposal).
type CurrentPolicy struct {
	Known              bool
	ChannelPoint       string
	CapacitySat        int64
	FeePPM             int64
	BaseFeeMsat        int64
	InboundFeePPM      int64
	InboundBaseFeeMsat int64
	MaxHTLCMsat        int64
	TimeLockDelta      int64
	Disabled           bool
}

// Verdict is the result of evaluating one proposal.
type Verdict string

const (
	VerdictAuto     Verdict = "auto"
	VerdictApproval Verdict = "pending_approval"
	VerdictReject   Verdict = "rejected"
	VerdictSkip     Verdict = "skipped"
)

// Decision is the evaluation outcome with a one-line reason.
type Decision struct {
	Verdict Verdict
	Reason  string
}

func has(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// IsPolicyAction reports whether t changes our channel policy.
func IsPolicyAction(t string) bool {
	return t == ops.ActionFeeUpdate || t == ops.ActionInboundFeeUpdate || t == ops.ActionMaxHTLCUpdate
}

func num(m map[string]any, k string) (int64, bool, error) {
	v, ok := m[k]
	if !ok {
		return 0, false, nil
	}
	f, ok := v.(float64)
	if !ok {
		switch n := v.(type) {
		case int64:
			f = float64(n)
		case int:
			f = float64(n)
		default:
			return 0, true, fmt.Errorf("%s must be a number", k)
		}
	}
	if f != math.Trunc(f) {
		return 0, true, fmt.Errorf("%s must be an integer", k)
	}
	return int64(f), true, nil
}

func onlyKeys(m map[string]any, allowed ...string) error {
	for k := range m {
		if !has(allowed, k) {
			return fmt.Errorf("action key %q is not allowed for this type", k)
		}
	}
	return nil
}

// Validate checks the guardrails themselves for obviously unsafe values.
func (g Guardrails) Validate() error {
	l := g.Limits
	switch {
	case l.FeeStepMaxPct <= 0 || l.FeeStepMaxPct > 100:
		return fmt.Errorf("limits.fee_step_max_pct must be 1..100")
	case l.FeeMinPPM < 0 || l.FeeMaxPPM < l.FeeMinPPM:
		return fmt.Errorf("limits.fee_min_ppm/fee_max_ppm are inconsistent")
	case l.InboundMinPPM > 0:
		return fmt.Errorf("limits.inbound_min_ppm must be <= 0")
	case l.MinChangeHours < 1:
		return fmt.Errorf("limits.min_change_interval_hours must be >= 1")
	case g.MaxHTLCMinPct <= 0 || g.MaxHTLCMaxPct > 100 || g.MaxHTLCMinPct >= g.MaxHTLCMaxPct:
		return fmt.Errorf("max_htlc_min_pct/max_htlc_max_pct are inconsistent")
	case l.RebalanceFeeFactor <= 0 || l.RebalanceFeeFactor > 1:
		return fmt.Errorf("limits.rebalance_fee_factor must be in (0, 1] so rebalances never cost more than they earn")
	case l.RebalanceQuoteFactor < 1:
		return fmt.Errorf("limits.rebalance_quote_factor must be >= 1")
	case l.RebalanceCostGuidePct < 0 || l.RebalanceStockGuideDays < 0:
		return fmt.Errorf("limits.rebalance_cost_guide_pct/rebalance_stock_guide_days must be >= 0")
	case l.ProbeDailyMax < 0 || l.ProbeDailyMax > 24:
		return fmt.Errorf("limits.probe_daily_max must be 0..24")
	case l.ProbeAmountSat <= 0 || l.ProbeAmountSat > l.RebalanceMaxAmountSat:
		return fmt.Errorf("limits.probe_amount_sat must be 1..rebalance_max_amount_sat")
	case l.ProbeTimeoutSec < 10 || l.ProbeTimeoutSec > 300:
		return fmt.Errorf("limits.probe_timeout_sec must be 10..300")
	case l.ProbeFreshMin < 0:
		return fmt.Errorf("limits.probe_fresh_min must be >= 0")
	case len(g.RebalanceCmd) > 0:
		return fmt.Errorf("rebalance_cmd is no longer supported: lnops rebalances through lnd itself; remove the key")
	case l.ExperimentMinDays < 14:
		return fmt.Errorf("limits.experiment_min_days must be >= 14 (PROJECT.md §7.2)")
	}
	for _, a := range g.AutoActions {
		switch a {
		case ops.ActionOpenChannel, ops.ActionCloseChannel:
			return fmt.Errorf("%s must always require human approval (PROJECT.md P6)", a)
		}
		if has(g.ApprovalActions, a) {
			return fmt.Errorf("%s is listed in both auto_actions and approval_actions", a)
		}
	}
	return nil
}

// FeeDryRun reports whether charge-lnd runs (and fee table approvals) are
// dry runs.
func (g Guardrails) FeeDryRun() bool {
	if g.FeeForceDry {
		return true
	}
	if g.FeePolicyDryRun != nil {
		return *g.FeePolicyDryRun
	}
	return g.DryRun
}
