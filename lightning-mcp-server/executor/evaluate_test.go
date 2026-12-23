package executor

import (
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

const pk = "02aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestEvaluatePaidAndExperiments(t *testing.T) {
	g := DefaultGuardrails()
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	budget := ops.Budget{RemainingSat: 5000}
	side := func(local int64) RebalanceSide {
		return RebalanceSide{Known: true, Active: true, LocalSat: local, CapacitySat: 10_000_000, FeePPM: 50}
	}
	base := EvalContext{Now: now, Budget: budget,
		From: side(8_000_000), To: side(1_500_000), QuotePPM: 100, Quoted: true, Outflow30dSat: 6_000_000,
		Cur:       CurrentPolicy{Known: true, CapacitySat: 1_000_000, FeePPM: 400, TimeLockDelta: 80, MaxHTLCMsat: 990_000_000},
		Target:    CurrentPolicy{Known: true, FeePPM: 500},
		LoopTerms: ops.LoopTerms{OutMinSat: 250_000, OutMaxSat: 5_000_000, InMinSat: 250_000, InMaxSat: 5_000_000},
		Health:    ops.HealthHealthy}

	reb := func(a map[string]any) ops.Proposal {
		p := prop(ops.ActionRebalance, a)
		p.Target.ChanID = "222222"
		return p
	}
	cases := []struct {
		name string
		p    ops.Proposal
		mod  func(*EvalContext)
		want Verdict
		why  string
	}{
		{"rebalance-ok", reb(map[string]any{"from_chan": "111111", "to_chan": "222222", "amount_sat": 500000.0, "max_fee_ppm": 400.0}), nil, VerdictApproval, ""},
		{"rebalance-too-expensive", reb(map[string]any{"from_chan": "111111", "to_chan": "222222", "amount_sat": 500000.0, "max_fee_ppm": 450.0}), nil, VerdictReject, "exceeds 400"},
		{"rebalance-daily-cap", reb(map[string]any{"from_chan": "111111", "to_chan": "222222", "amount_sat": 500000.0, "max_fee_ppm": 400.0}),
			func(e *EvalContext) { e.Budget.Rebalance24hSat = 1900 }, VerdictReject, "24 h"},
		{"rebalance-source-half", reb(map[string]any{"from_chan": "111111", "to_chan": "222222", "amount_sat": 500000.0, "max_fee_ppm": 400.0}),
			func(e *EvalContext) { e.From = side(5_400_000) }, VerdictReject, "from_chan would fall to 49%"},
		{"rebalance-target-half", reb(map[string]any{"from_chan": "111111", "to_chan": "222222", "amount_sat": 500000.0, "max_fee_ppm": 400.0}),
			func(e *EvalContext) { e.To = side(4_600_000) }, VerdictReject, "to_chan would rise to 51%"},
		{"rebalance-offline", reb(map[string]any{"from_chan": "111111", "to_chan": "222222", "amount_sat": 500000.0, "max_fee_ppm": 400.0}),
			func(e *EvalContext) { e.From.Active = false }, VerdictReject, "from_chan is not active"},
		{"rebalance-disabled", reb(map[string]any{"from_chan": "111111", "to_chan": "222222", "amount_sat": 500000.0, "max_fee_ppm": 400.0}),
			func(e *EvalContext) { e.To.Disabled = true }, VerdictReject, "to_chan is disabled"},
		{"rebalance-critical", reb(map[string]any{"from_chan": "111111", "to_chan": "222222", "amount_sat": 500000.0, "max_fee_ppm": 400.0}),
			func(e *EvalContext) { e.To.Critical = true }, VerdictReject, "to_chan is critical"},
		{"rebalance-unknown", reb(map[string]any{"from_chan": "111111", "to_chan": "222222", "amount_sat": 500000.0, "max_fee_ppm": 400.0}),
			func(e *EvalContext) { e.From = RebalanceSide{} }, VerdictReject, "state of from_chan unknown"},
		{"rebalance-no-outflow", reb(map[string]any{"from_chan": "111111", "to_chan": "222222", "amount_sat": 500000.0, "max_fee_ppm": 400.0}),
			func(e *EvalContext) { e.Outflow30dSat = 0 }, VerdictApproval, "risk red: no outflow"},
		{"loop-out-ok", prop(ops.ActionLoopOut, map[string]any{"chan_id": "111111", "amount_sat": 500000.0, "max_cost_sat": 2000.0}), nil, VerdictApproval, ""},
		{"loop-out-terms", prop(ops.ActionLoopOut, map[string]any{"chan_id": "111111", "amount_sat": 100000.0, "max_cost_sat": 200.0}), nil, VerdictReject, "terms"},
		{"loop-out-ppm", prop(ops.ActionLoopOut, map[string]any{"chan_id": "111111", "amount_sat": 500000.0, "max_cost_sat": 4000.0}), nil, VerdictReject, "ppm"},
		{"loop-in-budget", prop(ops.ActionLoopIn, map[string]any{"chan_id": "111111", "last_hop": pk, "amount_sat": 1500000.0, "max_cost_sat": 7000.0}), nil, VerdictReject, "budget"},
		{"open-ok", prop(ops.ActionOpenChannel, map[string]any{"peer_pubkey": pk, "amount_sat": 1000000.0, "sat_per_vbyte": 5.0}), nil, VerdictApproval, ""},
		{"open-fee", prop(ops.ActionOpenChannel, map[string]any{"peer_pubkey": pk, "amount_sat": 1000000.0, "sat_per_vbyte": 50.0}), nil, VerdictReject, "sat_per_vbyte"},
		{"close-force", prop(ops.ActionCloseChannel, map[string]any{"chan_id": "111111", "sat_per_vbyte": 2.0, "force": true}), nil, VerdictReject, "cooperative"},
		{"close-ok", prop(ops.ActionCloseChannel, map[string]any{"chan_id": "111111", "sat_per_vbyte": 2.0}), nil, VerdictApproval, ""},
		{"ab-group-a", prop(ops.ActionFeeUpdate, map[string]any{"fee_ppm": 300.0}), func(e *EvalContext) { e.ABGroup = "A" }, VerdictReject, "control group"},
		{"exp-start-ok", prop(ops.ActionExperimentStart, map[string]any{"exp_id": "EXP-006", "chan_id": "111111", "variable": "inbound_fee_ppm", "value": -50.0, "days": 14.0}), nil, VerdictAuto, ""},
		{"exp-start-two-vars", prop(ops.ActionExperimentStart, map[string]any{"exp_id": "EXP-006", "chan_id": "111111", "variable": "fee_ppm,inbound", "value": 1.0, "days": 14.0}), nil, VerdictReject, "one variable"},
		{"exp-start-unhealthy", prop(ops.ActionExperimentStart, map[string]any{"exp_id": "EXP-006", "chan_id": "111111", "variable": "fee_ppm", "value": 350.0, "days": 14.0}),
			func(e *EvalContext) { e.Health = ops.HealthDanger }, VerdictReject, "healthy"},
		{"exp-start-step", prop(ops.ActionExperimentStart, map[string]any{"exp_id": "EXP-006", "chan_id": "111111", "variable": "fee_ppm", "value": 100.0, "days": 14.0}), nil, VerdictReject, "intervention"},
		{"exp-start-busy", prop(ops.ActionExperimentStart, map[string]any{"exp_id": "EXP-006", "chan_id": "111111", "variable": "fee_ppm", "value": 350.0, "days": 14.0}),
			func(e *EvalContext) { e.RunningExperiments = 2 }, VerdictReject, "running"},
		{"exp-stop-ok", prop(ops.ActionExperimentStop, map[string]any{"exp_id": "EXP-001", "revert": true, "reason": "danger"}),
			func(e *EvalContext) { e.Experiment = &ops.Experiment{ID: "EXP-001", Status: "running"} }, VerdictAuto, ""},
		{"exp-stop-missing", prop(ops.ActionExperimentStop, map[string]any{"exp_id": "EXP-009"}), nil, VerdictReject, "not found"},
		{"fee-update-under-policy", prop(ops.ActionFeeUpdate, map[string]any{"fee_ppm": 350.0}),
			func(e *EvalContext) { e.FeePolicyActive = true }, VerdictReject, "fee policy is active"},
		{"exp-fee-under-policy", prop(ops.ActionExperimentStart, map[string]any{"exp_id": "EXP-006", "chan_id": "111111", "variable": "fee_ppm", "value": 350.0, "days": 14.0}),
			func(e *EvalContext) { e.FeePolicyActive = true }, VerdictReject, "fee policy is active"},
		{"exp-inbound-under-policy", prop(ops.ActionExperimentStart, map[string]any{"exp_id": "EXP-006", "chan_id": "111111", "variable": "inbound_fee_ppm", "value": -50.0, "days": 14.0}),
			func(e *EvalContext) { e.FeePolicyActive = true }, VerdictAuto, ""},
	}
	for _, c := range cases {
		ec := base
		if c.mod != nil {
			c.mod(&ec)
		}
		d := g.EvaluateCtx(c.p, ec)
		if d.Verdict != c.want || !strings.Contains(d.Reason, c.why) {
			t.Errorf("%s: got %s (%s)", c.name, d.Verdict, d.Reason)
		}
	}
}
