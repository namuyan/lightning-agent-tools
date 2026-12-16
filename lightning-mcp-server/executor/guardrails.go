// Package executor implements the `execute` mode (PROJECT.md §6): it reads
// queued proposals, re-validates them, applies hard limits from
// guardrails.yaml, and either executes them with a restricted macaroon,
// queues them for human approval, or rejects them. Every outcome is written
// to the ledger table.
package executor

import (
	"fmt"
	"math"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

// Guardrails holds every hard limit. It is loaded from guardrails.yaml,
// which the agent user can read but not write.
type Guardrails struct {
	// DryRun records what would happen without touching the node.
	// Defaults to true; set false only after a dry-run week (§17.5).
	DryRun bool `yaml:"dry_run" json:"dry_run"`

	Limits ops.Limits           `yaml:"limits" json:"limits"`
	Health ops.HealthThresholds `yaml:"health" json:"health"`

	MaxHTLCMinPct  float64 `yaml:"max_htlc_min_pct" json:"max_htlc_min_pct"`
	MaxHTLCMaxPct  float64 `yaml:"max_htlc_max_pct" json:"max_htlc_max_pct"`
	MaxBaseFeeMsat int64   `yaml:"max_base_fee_msat" json:"max_base_fee_msat"`

	// AutoActions run without a human; ApprovalActions wait in
	// approvals/pending. Anything else is rejected.
	AutoActions     []string `yaml:"auto_actions" json:"auto_actions"`
	ApprovalActions []string `yaml:"approval_actions" json:"approval_actions"`

	// HaltAfterErrors creates the HALT file after this many execution
	// errors in one run.
	HaltAfterErrors int `yaml:"halt_after_errors" json:"halt_after_errors"`
}

// DefaultGuardrails returns the initial values (PROJECT.md §6.2).
func DefaultGuardrails() Guardrails {
	return Guardrails{
		DryRun:          true,
		Limits:          ops.DefaultLimits(),
		Health:          ops.DefaultHealthThresholds(),
		MaxHTLCMinPct:   10,
		MaxHTLCMaxPct:   99,
		MaxBaseFeeMsat:  1000,
		AutoActions:     []string{ops.ActionFeeUpdate, ops.ActionInboundFeeUpdate, ops.ActionMaxHTLCUpdate},
		ApprovalActions: []string{ops.ActionRebalance, ops.ActionLoopOut, ops.ActionLoopIn, ops.ActionOpenChannel, ops.ActionCloseChannel, ops.ActionExperimentStart, ops.ActionExperimentStop},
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

// Evaluate applies the guardrails to a proposal. lastChange is the time of
// the last policy change on the channel (zero if none).
func (g Guardrails) Evaluate(p ops.Proposal, cur CurrentPolicy, lastChange, now time.Time) Decision {
	if p.Decision == ops.DecisionSkip {
		return Decision{VerdictSkip, "agent skipped the candidate"}
	}
	if err := ops.ValidateFull(p); err != nil {
		return Decision{VerdictReject, "schema: " + err.Error()}
	}
	switch {
	case has(g.ApprovalActions, p.Type):
		return Decision{VerdictApproval, "type requires human approval"}
	case !has(g.AutoActions, p.Type):
		return Decision{VerdictReject, fmt.Sprintf("type %s is not enabled", p.Type)}
	}

	if !IsPolicyAction(p.Type) {
		return Decision{VerdictReject, "no automatic executor for " + p.Type}
	}
	if !cur.Known {
		return Decision{VerdictReject, "current policy unknown"}
	}
	if !lastChange.IsZero() {
		min := time.Duration(g.Limits.MinChangeHours) * time.Hour
		if since := now.Sub(lastChange); since < min {
			return Decision{VerdictReject, fmt.Sprintf("policy changed %.1f h ago; minimum interval is %d h",
				since.Hours(), g.Limits.MinChangeHours)}
		}
	}

	l := g.Limits
	switch p.Type {
	case ops.ActionFeeUpdate:
		if err := onlyKeys(p.Action, "fee_ppm", "base_fee_msat"); err != nil {
			return Decision{VerdictReject, err.Error()}
		}
		fee, ok, err := num(p.Action, "fee_ppm")
		if err != nil || !ok {
			return Decision{VerdictReject, "fee_ppm (integer) is required"}
		}
		if fee < l.FeeMinPPM || fee > l.FeeMaxPPM {
			return Decision{VerdictReject, fmt.Sprintf("fee_ppm %d outside [%d, %d]", fee, l.FeeMinPPM, l.FeeMaxPPM)}
		}
		if fee == cur.FeePPM {
			return Decision{VerdictReject, "fee_ppm equals the current value"}
		}
		if cur.FeePPM > 0 {
			step := math.Abs(float64(fee-cur.FeePPM)) / float64(cur.FeePPM) * 100
			if step > float64(l.FeeStepMaxPct)+1e-9 {
				return Decision{VerdictReject, fmt.Sprintf("fee step %.1f%% exceeds %d%% (current %d ppm)",
					step, l.FeeStepMaxPct, cur.FeePPM)}
			}
		} else if fee > l.FeeStepFromZeroPPM {
			return Decision{VerdictReject, fmt.Sprintf("from 0 ppm the first step may be at most %d ppm", l.FeeStepFromZeroPPM)}
		}
		if base, ok, err := num(p.Action, "base_fee_msat"); ok {
			if err != nil || base < 0 || base > g.MaxBaseFeeMsat {
				return Decision{VerdictReject, fmt.Sprintf("base_fee_msat must be 0..%d", g.MaxBaseFeeMsat)}
			}
		}
	case ops.ActionInboundFeeUpdate:
		if err := onlyKeys(p.Action, "inbound_fee_ppm"); err != nil {
			return Decision{VerdictReject, err.Error()}
		}
		v, ok, err := num(p.Action, "inbound_fee_ppm")
		if err != nil || !ok {
			return Decision{VerdictReject, "inbound_fee_ppm (integer) is required"}
		}
		if v > 0 || v < l.InboundMinPPM {
			return Decision{VerdictReject, fmt.Sprintf("inbound_fee_ppm %d outside [%d, 0] (discounts only)", v, l.InboundMinPPM)}
		}
		if v == cur.InboundFeePPM {
			return Decision{VerdictReject, "inbound_fee_ppm equals the current value"}
		}
		if d := v - cur.InboundFeePPM; d < -2*l.InboundStepPPM || d > 2*l.InboundStepPPM {
			return Decision{VerdictReject, fmt.Sprintf("inbound step %d ppm exceeds %d ppm", d, 2*l.InboundStepPPM)}
		}
	case ops.ActionMaxHTLCUpdate:
		if err := onlyKeys(p.Action, "max_htlc_msat"); err != nil {
			return Decision{VerdictReject, err.Error()}
		}
		v, ok, err := num(p.Action, "max_htlc_msat")
		if err != nil || !ok {
			return Decision{VerdictReject, "max_htlc_msat (integer) is required"}
		}
		capMsat := float64(cur.CapacitySat) * 1000
		lo, hi := capMsat*g.MaxHTLCMinPct/100, capMsat*g.MaxHTLCMaxPct/100
		if float64(v) < lo || float64(v) > hi {
			return Decision{VerdictReject, fmt.Sprintf("max_htlc_msat %d outside %.0f%%-%.0f%% of capacity", v, g.MaxHTLCMinPct, g.MaxHTLCMaxPct)}
		}
	}
	return Decision{VerdictAuto, "within guardrails"}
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
	}
	for _, a := range g.AutoActions {
		if !IsPolicyAction(a) {
			return fmt.Errorf("auto_actions may only contain policy actions in this phase (got %s)", a)
		}
	}
	return nil
}
