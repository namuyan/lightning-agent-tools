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
		{"over-max", prop(ops.ActionFeeUpdate, map[string]any{"fee_ppm": 3000.0}), time.Time{}, VerdictReject, "outside"},
		{"extra-key", prop(ops.ActionFeeUpdate, map[string]any{"fee_ppm": 300.0, "time_lock_delta": 9.0}), time.Time{}, VerdictReject, "not allowed"},
		{"inbound-ok", prop(ops.ActionInboundFeeUpdate, map[string]any{"inbound_fee_ppm": -50.0}), time.Time{}, VerdictAuto, ""},
		{"inbound-positive", prop(ops.ActionInboundFeeUpdate, map[string]any{"inbound_fee_ppm": 10.0}), time.Time{}, VerdictReject, "discounts only"},
		{"maxhtlc-low", prop(ops.ActionMaxHTLCUpdate, map[string]any{"max_htlc_msat": 1000.0}), time.Time{}, VerdictReject, "of capacity"},
		{"loop-approval", prop(ops.ActionLoopOut, map[string]any{"amount_sat": 500000.0}), time.Time{}, VerdictApproval, ""},
		{"open-approval", prop(ops.ActionOpenChannel, map[string]any{"amount_sat": 1.0}), time.Time{}, VerdictApproval, ""},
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
	bad.AutoActions = append(bad.AutoActions, ops.ActionOpenChannel)
	if bad.Validate() == nil {
		t.Fatal("open_channel must never be automatic")
	}
}
