package executor

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

// EvalContext is everything the executor knows about the world when it
// judges one proposal. All of it is read from lnd or ops.db at evaluation
// time, never taken from the proposal.
type EvalContext struct {
	Now        time.Time
	Cur        CurrentPolicy // our policy on the proposal's channel
	Target     CurrentPolicy // rebalance: policy of to_chan
	LastChange time.Time
	// Rebalance: both channels, read live, and the figures for the guide
	// limits.
	From, To      RebalanceSide
	QuotePPM      int64
	Quoted        bool
	Outflow30dSat int64
	Rebalances    ops.RebalanceRecord
	Probes        ops.ProbeSummary

	Budget    ops.Budget
	LoopTerms ops.LoopTerms

	ABGroup     string
	FromABGroup string // rebalance: group of from_chan
	Health      ops.HealthLabel
	Important   bool

	// Experiments.
	Experiment         *ops.Experiment // the experiment named by exp_id, if it exists
	RunningExperiments int
	ChanHasExperiment  bool

	// Advisory turns the guide limits (fee step, minimum interval) into
	// warnings: set for proposals the owner must approve anyway, and when
	// the owner approves. The result then carries a risk level instead of a
	// rejection. Absolute limits are unaffected.
	Advisory bool

	// Fee policy proposals: our channels (latest snapshot), the sha of the
	// stored policy ("none" if there is none) and when it was last applied.
	FeeChannels        []ops.FeeChannel
	FeePolicySHA       string
	FeePolicyChangedAt time.Time

	// FeePolicyActive: an approved fee policy exists, so charge-lnd owns
	// the outbound fees (single fee_update and fee_ppm experiments are
	// refused, see ops.FeePolicyConflict).
	FeePolicyActive bool
}

// Evaluate is the policy-only shorthand used by older callers and tests.
func (g Guardrails) Evaluate(p ops.Proposal, cur CurrentPolicy, lastChange, now time.Time) Decision {
	return g.EvaluateCtx(p, EvalContext{Now: now, Cur: cur, LastChange: lastChange})
}

// IsPaidAction reports whether t spends money.
func IsPaidAction(t string) bool {
	switch t {
	case ops.ActionRebalance, ops.ActionLoopOut, ops.ActionLoopIn, ops.ActionOpenChannel, ops.ActionCloseChannel:
		return true
	}
	return false
}

// ChanOf returns the channel a proposal acts on (action fields win over
// target, so that a proposal cannot point the check at another channel).
func ChanOf(p ops.Proposal) string {
	for _, k := range []string{"to_chan", "chan_id"} {
		if v, ok := p.Action[k].(string); ok && v != "" {
			return v
		}
	}
	return p.Target.ChanID
}

func strAct(p ops.Proposal, k string) string {
	v, _ := p.Action[k].(string)
	return v
}

func boolAct(p ops.Proposal, k string, def bool) bool {
	if v, ok := p.Action[k].(bool); ok {
		return v
	}
	return def
}

var (
	expIDRe  = regexp.MustCompile(`^EXP-\d{3,4}$`)
	pubkeyRe = regexp.MustCompile(`^0[23][0-9a-f]{64}$`)
	chanRe   = regexp.MustCompile(`^\d{6,20}$`)
)

func reject(format string, a ...any) Decision {
	return Decision{VerdictReject, fmt.Sprintf(format, a...)}
}

// EvaluateCtx applies every guardrail. Static limits are checked for all
// types (also those that need approval), so the human only ever sees
// proposals that are inside the limits.
func (g Guardrails) EvaluateCtx(p ops.Proposal, ec EvalContext) Decision {
	d, _ := g.EvaluateRisk(p, ec)
	return d
}

// EvaluateRisk is EvaluateCtx that also returns the risk level (how far the
// proposal goes beyond the guide limits). Without ec.Advisory, exceeding a
// guide limit is a rejection; with it, the proposal needs approval.
func (g Guardrails) EvaluateRisk(p ops.Proposal, ec EvalContext) (Decision, ops.Risk) {
	risk := ops.Risk{Level: ops.RiskGreen}
	if p.Decision == ops.DecisionSkip {
		return Decision{VerdictSkip, "agent skipped the candidate"}, risk
	}
	if err := ops.ValidateFull(p); err != nil {
		return reject("schema: %s", err), risk
	}
	if p.Type == ops.ActionFeePolicyUpdate {
		// Always enabled and always approved by the owner (IMPL 17).
		d, _, _ := g.evalFeePolicy(p, ec, &risk)
		return d, risk
	}
	if !has(g.ApprovalActions, p.Type) && !has(g.AutoActions, p.Type) {
		return reject("type %s is not enabled", p.Type), risk
	}
	if ec.FromABGroup == "A" {
		return reject("from_chan is in control group A (LNDg Auto-Fees); do not move its liquidity"), risk
	}
	if ec.ABGroup == "A" && p.Type != ops.ActionExperimentStop && p.Type != ops.ActionCloseChannel {
		return reject("channel %s is in control group A (LNDg Auto-Fees); leave it alone", ChanOf(p)), risk
	}
	if ec.FeePolicyActive {
		if why := ops.FeePolicyConflict(p); why != "" {
			return reject("%s", why), risk
		}
	}

	var d Decision
	switch {
	case IsPolicyAction(p.Type):
		d = g.evalPolicy(p, ec, &risk)
	case p.Type == ops.ActionRebalance:
		d = g.evalRebalance(p, ec, &risk)
	case p.Type == ops.ActionLoopOut || p.Type == ops.ActionLoopIn:
		d = g.evalLoop(p, ec)
	case p.Type == ops.ActionOpenChannel:
		d = g.evalOpen(p, ec)
	case p.Type == ops.ActionCloseChannel:
		d = g.evalClose(p)
	case p.Type == ops.ActionExperimentStart:
		d = g.evalExpStart(p, ec)
	case p.Type == ops.ActionExperimentStop:
		d = g.evalExpStop(p, ec)
	default:
		return reject("no executor for %s", p.Type), risk
	}
	if d.Verdict == VerdictReject {
		return d, risk
	}
	if risk.Exceeded() {
		return Decision{VerdictApproval, "within absolute limits; beyond guide limits, needs human approval (" + risk.Text() + ")"}, risk
	}
	if has(g.ApprovalActions, p.Type) {
		return Decision{VerdictApproval, "within guardrails; type requires human approval"}, risk
	}
	return Decision{VerdictAuto, "within guardrails"}, risk
}

func (g Guardrails) evalPolicy(p ops.Proposal, ec EvalContext, risk *ops.Risk) Decision {
	cur := ec.Cur
	if !cur.Known {
		return reject("current policy unknown")
	}
	// Absolute: a proposal made from values that are no longer true is not
	// applied (it could even move the fee the wrong way).
	if stale := ops.StaleFields(p.Current, map[string]int64{"fee_ppm": cur.FeePPM,
		"base_fee_msat": cur.BaseFeeMsat, "inbound_fee_ppm": cur.InboundFeePPM}); len(stale) > 0 {
		return reject("stale proposal: %s; the policy changed after the proposal was made", strings.Join(stale, "; "))
	}
	l := g.Limits
	switch p.Type {
	case ops.ActionFeeUpdate:
		if err := onlyKeys(p.Action, "fee_ppm", "base_fee_msat"); err != nil {
			return reject("%s", err)
		}
		fee, ok, err := num(p.Action, "fee_ppm")
		if err != nil || !ok {
			return reject("fee_ppm (integer) is required")
		}
		if fee < l.FeeMinPPM || fee > l.FeeMaxPPM {
			return reject("fee_ppm %d outside [%d, %d]", fee, l.FeeMinPPM, l.FeeMaxPPM)
		}
		if fee == cur.FeePPM {
			return reject("fee_ppm equals the current value")
		}
		if base, ok, err := num(p.Action, "base_fee_msat"); ok {
			if err != nil || base < 0 || base > g.MaxBaseFeeMsat {
				return reject("base_fee_msat must be 0..%d", g.MaxBaseFeeMsat)
			}
		}
	case ops.ActionInboundFeeUpdate:
		if err := onlyKeys(p.Action, "inbound_fee_ppm"); err != nil {
			return reject("%s", err)
		}
		v, ok, err := num(p.Action, "inbound_fee_ppm")
		if err != nil || !ok {
			return reject("inbound_fee_ppm (integer) is required")
		}
		if v > 0 || v < l.InboundMinPPM {
			return reject("inbound_fee_ppm %d outside [%d, 0] (discounts only)", v, l.InboundMinPPM)
		}
		if v == cur.InboundFeePPM {
			return reject("inbound_fee_ppm equals the current value")
		}
	case ops.ActionMaxHTLCUpdate:
		if err := onlyKeys(p.Action, "max_htlc_msat"); err != nil {
			return reject("%s", err)
		}
		v, ok, err := num(p.Action, "max_htlc_msat")
		if err != nil || !ok {
			return reject("max_htlc_msat (integer) is required")
		}
		capMsat := float64(cur.CapacitySat) * 1000
		lo, hi := capMsat*g.MaxHTLCMinPct/100, capMsat*g.MaxHTLCMaxPct/100
		if float64(v) < lo || float64(v) > hi {
			return reject("max_htlc_msat %d outside %.0f%%-%.0f%% of capacity", v, g.MaxHTLCMinPct, g.MaxHTLCMaxPct)
		}
	}
	// Guide limits: fee step and minimum interval.
	*risk = ops.PolicyRisk(p.Type, p.Action, cur.FeePPM, cur.InboundFeePPM, ec.LastChange, ec.Now, l)
	if risk.Exceeded() && !ec.Advisory {
		return reject("%s", risk.First())
	}
	return Decision{VerdictAuto, ""}
}

// evalRebalance checks the six absolute limits of a rebalance (fee ceiling,
// amount, 24 h spend, budget, balance of both ends, channel state) and then
// sets the risk level from the two guide limits (IMPL 18).
func (g Guardrails) evalRebalance(p ops.Proposal, ec EvalContext, risk *ops.Risk) Decision {
	l := g.Limits
	if err := onlyKeys(p.Action, "from_chan", "to_chan", "amount_sat", "max_fee_ppm"); err != nil {
		return reject("%s", err)
	}
	from, to := strAct(p, "from_chan"), strAct(p, "to_chan")
	if !chanRe.MatchString(from) || !chanRe.MatchString(to) || from == to {
		return reject("from_chan and to_chan must be two different channel ids")
	}
	if p.Target.ChanID != "" && p.Target.ChanID != to {
		return reject("target.chan_id must be to_chan")
	}
	amt, ok1, _ := num(p.Action, "amount_sat")
	ppm, ok2, _ := num(p.Action, "max_fee_ppm")
	if !ok1 || !ok2 {
		return reject("amount_sat and max_fee_ppm are required integers")
	}
	if amt < l.RebalanceMinAmountSat || amt > l.RebalanceMaxAmountSat {
		return reject("amount_sat %d outside [%d, %d]", amt, l.RebalanceMinAmountSat, l.RebalanceMaxAmountSat)
	}
	if !ec.Target.Known {
		return reject("policy of to_chan %s unknown", to)
	}
	if limit := l.RebalanceMaxPPM(ec.Target.FeePPM); ppm <= 0 || ppm > limit {
		return reject("max_fee_ppm %d exceeds %d (to_chan fee %d ppm x %.2f)", ppm, limit, ec.Target.FeePPM, l.RebalanceFeeFactor)
	}
	cost := amt * ppm / 1_000_000
	if cost > ec.Budget.RemainingSat {
		return reject("max cost %d sat exceeds remaining liquidity budget %d sat", cost, ec.Budget.RemainingSat)
	}
	if left := l.RebalanceDailyBudgetSat - ec.Budget.Rebalance24hSat; cost > left {
		return reject("max cost %d sat exceeds the 24 h rebalance budget left (%d sat)", cost, left)
	}
	for _, s := range []struct {
		name string
		c    RebalanceSide
	}{{"from_chan", ec.From}, {"to_chan", ec.To}} {
		switch {
		case !s.c.Known || s.c.CapacitySat <= 0:
			return reject("state of %s unknown", s.name)
		case !s.c.Active:
			return reject("%s is not active (peer offline?)", s.name)
		case s.c.Disabled:
			return reject("%s is disabled by one side", s.name)
		case s.c.Critical:
			return reject("%s is critical", s.name)
		}
	}
	if after := float64(ec.From.LocalSat-amt) / float64(ec.From.CapacitySat); after < ops.RebalanceKeepRatio {
		return reject("from_chan would fall to %.0f%% on our side (must keep %.0f%%)", after*100, ops.RebalanceKeepRatio*100)
	}
	if after := float64(ec.To.LocalSat+amt) / float64(ec.To.CapacitySat); after > ops.RebalanceKeepRatio {
		return reject("to_chan would rise to %.0f%% on our side (at most %.0f%%)", after*100, ops.RebalanceKeepRatio*100)
	}
	*risk = ops.RebalanceRisk(ec.rebalanceFigures(amt, ppm), l)
	return Decision{VerdictAuto, ""}
}

func (g Guardrails) evalLoop(p ops.Proposal, ec EvalContext) Decision {
	l := g.Limits
	keys := []string{"chan_id", "amount_sat", "max_cost_sat"}
	if p.Type == ops.ActionLoopIn {
		keys = append(keys, "last_hop")
	}
	if err := onlyKeys(p.Action, keys...); err != nil {
		return reject("%s", err)
	}
	if !chanRe.MatchString(strAct(p, "chan_id")) {
		return reject("chan_id is required")
	}
	if p.Type == ops.ActionLoopIn && !pubkeyRe.MatchString(strAct(p, "last_hop")) {
		return reject("last_hop must be the peer's 66-hex pubkey")
	}
	amt, ok1, _ := num(p.Action, "amount_sat")
	maxCost, ok2, _ := num(p.Action, "max_cost_sat")
	if !ok1 || !ok2 || amt <= 0 || maxCost <= 0 {
		return reject("amount_sat and max_cost_sat must be positive integers")
	}
	if amt > l.LoopMaxAmountSat {
		return reject("amount_sat %d exceeds %d", amt, l.LoopMaxAmountSat)
	}
	t := ec.LoopTerms
	lo, hi := t.OutMinSat, t.OutMaxSat
	if p.Type == ops.ActionLoopIn {
		lo, hi = t.InMinSat, t.InMaxSat
	}
	if hi > 0 && (amt < lo || amt > hi) {
		return reject("amount_sat %d outside loop server terms [%d, %d]", amt, lo, hi)
	}
	// Allow 20% above the cost ceiling for fee variation between quote and
	// execution; the executor re-quotes and enforces max_cost_sat.
	if maxCost*1_000_000/amt > l.LoopMaxCostPPM*6/5 {
		return reject("max_cost_sat %d is %d ppm of the amount; the limit is %d ppm", maxCost, maxCost*1_000_000/amt, l.LoopMaxCostPPM)
	}
	if maxCost > ec.Budget.RemainingSat {
		return reject("max_cost_sat %d exceeds remaining liquidity budget %d sat", maxCost, ec.Budget.RemainingSat)
	}
	return Decision{VerdictAuto, ""}
}

func (g Guardrails) evalOpen(p ops.Proposal, ec EvalContext) Decision {
	l := g.Limits
	if err := onlyKeys(p.Action, "peer_pubkey", "amount_sat", "sat_per_vbyte"); err != nil {
		return reject("%s", err)
	}
	if !pubkeyRe.MatchString(strAct(p, "peer_pubkey")) {
		return reject("peer_pubkey must be a 66-hex pubkey")
	}
	amt, ok1, _ := num(p.Action, "amount_sat")
	satvb, ok2, _ := num(p.Action, "sat_per_vbyte")
	if !ok1 || !ok2 {
		return reject("amount_sat and sat_per_vbyte are required integers")
	}
	if amt < l.OpenMinAmountSat || amt > l.OpenMaxAmountSat {
		return reject("amount_sat %d outside [%d, %d]", amt, l.OpenMinAmountSat, l.OpenMaxAmountSat)
	}
	if satvb < 1 || float64(satvb) > l.OpenMaxSatPerVB {
		return reject("sat_per_vbyte %d outside [1, %.0f]", satvb, l.OpenMaxSatPerVB)
	}
	if cost := satvb * openTxVBytes; cost > ec.Budget.RemainingSat {
		return reject("estimated open fee %d sat exceeds remaining liquidity budget %d sat", cost, ec.Budget.RemainingSat)
	}
	return Decision{VerdictAuto, ""}
}

const (
	openTxVBytes  = 250
	closeTxVBytes = 200
)

func (g Guardrails) evalClose(p ops.Proposal) Decision {
	if err := onlyKeys(p.Action, "chan_id", "sat_per_vbyte"); err != nil {
		return reject("%s (only cooperative closes are supported)", err)
	}
	if !chanRe.MatchString(strAct(p, "chan_id")) {
		return reject("chan_id is required")
	}
	satvb, ok, _ := num(p.Action, "sat_per_vbyte")
	if !ok || satvb < 1 || float64(satvb) > g.Limits.CloseMaxSatPerVB {
		return reject("sat_per_vbyte must be 1..%.0f", g.Limits.CloseMaxSatPerVB)
	}
	return Decision{VerdictAuto, ""}
}

// ExperimentPolicyProposal converts an experiment_start into the policy
// change it implies, so that the normal policy guardrails apply.
func ExperimentPolicyProposal(p ops.Proposal) (ops.Proposal, error) {
	variable := strAct(p, "variable")
	value, ok, err := num(p.Action, "value")
	if err != nil || !ok {
		return ops.Proposal{}, fmt.Errorf("value (integer) is required")
	}
	q := p
	q.Action = map[string]any{variable: float64(value)}
	switch variable {
	case "fee_ppm":
		q.Type = ops.ActionFeeUpdate
	case "inbound_fee_ppm":
		q.Type = ops.ActionInboundFeeUpdate
	case "max_htlc_msat":
		q.Type = ops.ActionMaxHTLCUpdate
	default:
		return ops.Proposal{}, fmt.Errorf("variable must be fee_ppm, inbound_fee_ppm or max_htlc_msat (one variable only)")
	}
	return q, nil
}

func (g Guardrails) evalExpStart(p ops.Proposal, ec EvalContext) Decision {
	l := g.Limits
	if err := onlyKeys(p.Action, "exp_id", "title", "chan_id", "variable", "value", "days", "purpose", "kb_path"); err != nil {
		return reject("%s", err)
	}
	id := strAct(p, "exp_id")
	if !expIDRe.MatchString(id) {
		return reject("exp_id must look like EXP-006")
	}
	if ec.Experiment != nil {
		return reject("experiment %s already exists (%s)", id, ec.Experiment.Status)
	}
	if !chanRe.MatchString(strAct(p, "chan_id")) {
		return reject("chan_id is required")
	}
	days, ok, _ := num(p.Action, "days")
	if !ok || days < int64(l.ExperimentMinDays) || days > 90 {
		return reject("days must be %d..90", l.ExperimentMinDays)
	}
	if ec.RunningExperiments >= l.ExperimentsMaxConcurrent {
		return reject("%d experiments already running (max %d)", ec.RunningExperiments, l.ExperimentsMaxConcurrent)
	}
	if ec.ChanHasExperiment {
		return reject("channel already has a running experiment (one at a time)")
	}
	purpose := strAct(p, "purpose")
	switch {
	case ec.Health == ops.HealthHealthy:
	case purpose == "recovery" && ec.Health == ops.HealthWatch:
	default:
		return reject("experiments need a healthy channel (recovery experiments may use watch); channel is %q", ec.Health)
	}
	if ec.Important {
		return reject("channel is in the top 20%% by volume; no experiments there until Phase 3")
	}
	q, err := ExperimentPolicyProposal(p)
	if err != nil {
		return reject("%s", err)
	}
	// Experiments run unattended: the guide limits are strict here.
	strict := ec
	strict.Advisory = false
	var ignored ops.Risk
	if d := g.evalPolicy(q, strict, &ignored); d.Verdict == VerdictReject {
		return reject("intervention: %s", d.Reason)
	}
	return Decision{VerdictAuto, ""}
}

func (g Guardrails) evalExpStop(p ops.Proposal, ec EvalContext) Decision {
	if err := onlyKeys(p.Action, "exp_id", "reason", "revert", "conclusion"); err != nil {
		return reject("%s", err)
	}
	if ec.Experiment == nil {
		return reject("experiment %q not found", strAct(p, "exp_id"))
	}
	if st := ec.Experiment.Status; st != "running" && st != "ended" {
		return reject("experiment %s is %s, not running", ec.Experiment.ID, st)
	}
	switch strAct(p, "conclusion") {
	case "", "supported", "not_supported", "inconclusive":
	default:
		return reject("conclusion must be supported, not_supported or inconclusive")
	}
	if _, ok := p.Action["revert"]; ok {
		if _, isBool := p.Action["revert"].(bool); !isBool {
			return reject("revert must be true or false")
		}
	}
	return Decision{VerdictAuto, ""}
}
