package executor

import (
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

func prop(typ string, action map[string]any) ops.Proposal {
	return ops.Proposal{
		ID: "20261216-fee-0001", Type: typ, Decision: ops.DecisionAccept,
		Target: ops.Target{ChanID: "1"}, Action: action,
		Rationale:      "idle 16 days, ratio 0.86",
		Evidence:       []ops.Evidence{{Source: "candidate"}},
		ExpectedEffect: "restart flow", ReviewAfter: "2026-12-23",
	}
}

func TestEvaluate(t *testing.T) {
	g := DefaultGuardrails()
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	cur := CurrentPolicy{Known: true, ChannelPoint: "ab:0", CapacitySat: 1_000_000,
		FeePPM: 400, InboundFeePPM: 0, MaxHTLCMsat: 990_000_000, TimeLockDelta: 80}

	cases := []struct {
		name string
		p    ops.Proposal
		last time.Time
		want Verdict
		why  string
	}{
		{"ok-down", prop(ops.ActionFeeUpdate, map[string]any{"fee_ppm": 300.0}), time.Time{}, VerdictAuto, ""},
		{"too-big", prop(ops.ActionFeeUpdate, map[string]any{"fee_ppm": 200.0}), time.Time{}, VerdictReject, "exceeds 25%"},
		{"too-soon", prop(ops.ActionFeeUpdate, map[string]any{"fee_ppm": 300.0}), now.Add(-2 * time.Hour), VerdictReject, "minimum interval"},
		{"over-max", prop(ops.ActionFeeUpdate, map[string]any{"fee_ppm": 7000.0}), time.Time{}, VerdictReject, "outside"},
		{"extra-key", prop(ops.ActionFeeUpdate, map[string]any{"fee_ppm": 300.0, "time_lock_delta": 9.0}), time.Time{}, VerdictReject, "not allowed"},
		{"inbound-ok", prop(ops.ActionInboundFeeUpdate, map[string]any{"inbound_fee_ppm": -50.0}), time.Time{}, VerdictAuto, ""},
		{"inbound-positive", prop(ops.ActionInboundFeeUpdate, map[string]any{"inbound_fee_ppm": 10.0}), time.Time{}, VerdictReject, "discounts only"},
		{"maxhtlc-low", prop(ops.ActionMaxHTLCUpdate, map[string]any{"max_htlc_msat": 1000.0}), time.Time{}, VerdictReject, "of capacity"},
	}
	for _, c := range cases {
		d := g.Evaluate(c.p, cur, c.last, now)
		if d.Verdict != c.want || !strings.Contains(d.Reason, c.why) {
			t.Errorf("%s: got %s (%s)", c.name, d.Verdict, d.Reason)
		}
	}

	noEvidence := prop(ops.ActionFeeUpdate, map[string]any{"fee_ppm": 300.0})
	noEvidence.Evidence = nil
	if d := g.Evaluate(noEvidence, cur, time.Time{}, now); d.Verdict != VerdictReject {
		t.Fatalf("missing evidence must be rejected (P4): %v", d)
	}
	skip := noEvidence
	skip.Decision = ops.DecisionSkip
	if d := g.Evaluate(skip, cur, time.Time{}, now); d.Verdict != VerdictSkip {
		t.Fatalf("skip: %v", d)
	}
	if err := g.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := g
	bad.ApprovalActions = nil
	bad.AutoActions = append(bad.AutoActions, ops.ActionOpenChannel)
	if bad.Validate() == nil {
		t.Fatal("open_channel must never be automatic")
	}
}

// Absolute vs guide limits (IMPL 17.4/17.5).
func TestStaleAndAdvisory(t *testing.T) {
	g := DefaultGuardrails()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	cur := CurrentPolicy{Known: true, ChannelPoint: "ab:0", CapacitySat: 1_000_000,
		FeePPM: 6000, MaxHTLCMsat: 990_000_000, TimeLockDelta: 80}

	// Made when the fee was 3700; it is 6000 now: never applied, even approved.
	p := prop(ops.ActionFeeUpdate, map[string]any{"fee_ppm": 4625.0})
	p.Current = map[string]any{"fee_ppm": 3700.0, "base_fee_msat": 0.0}
	for _, adv := range []bool{false, true} {
		d, _ := g.EvaluateRisk(p, EvalContext{Now: now, Cur: cur, Advisory: adv})
		if d.Verdict != VerdictReject || !strings.Contains(d.Reason, "stale proposal") {
			t.Fatalf("advisory=%v: %v", adv, d)
		}
	}

	// 6000 -> 3611 (39.8%): rejected automatically, yellow when advisory.
	p = prop(ops.ActionFeeUpdate, map[string]any{"fee_ppm": 3611.0})
	p.Current = map[string]any{"fee_ppm": 6000.0}
	if d, _ := g.EvaluateRisk(p, EvalContext{Now: now, Cur: cur}); d.Verdict != VerdictReject {
		t.Fatalf("auto: %v", d)
	}
	d, r := g.EvaluateRisk(p, EvalContext{Now: now, Cur: cur, Advisory: true})
	if d.Verdict != VerdictApproval || r.Level != ops.RiskYellow {
		t.Fatalf("advisory: %v %+v", d, r)
	}
	// Absolute limits still hold with advisory.
	p = prop(ops.ActionFeeUpdate, map[string]any{"fee_ppm": 7000.0})
	if d, _ := g.EvaluateRisk(p, EvalContext{Now: now, Cur: cur, Advisory: true}); d.Verdict != VerdictReject {
		t.Fatalf("over max with advisory: %v", d)
	}
}
