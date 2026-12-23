package ops

import (
	"strings"
	"testing"
)

func rebalanceInput() LiquidityInput {
	mk := func(id, peer string, local, fee int64) ChannelMetrics {
		m := baseMetrics()
		m.ChanID, m.PeerPubkey, m.CapacitySat, m.LocalSat, m.RemoteSat = id, peer, 10_000_000, local, 10_000_000-local
		m.DaysOutsideMild, m.FeePPM, m.Flow30dOutSat = 10, fee, 3_000_000
		return m
	}
	return LiquidityInput{
		Date: "2026-12-23", Limits: DefaultLimits(), Budget: Budget{RemainingSat: 50_000},
		Metrics: []ChannelMetrics{mk("1", "02t", 1_500_000, 3644), mk("2", "02k", 8_000_000, 501), mk("3", "02n", 8_000_000, 281)},
		Health:  map[string]HealthResult{"1": {Label: HealthWatch}, "2": {Label: HealthHealthy}, "3": {Label: HealthHealthy}},
	}
}

func rebalanceCand(in LiquidityInput) *Candidate {
	for _, c := range GenerateLiquidityCandidates(in) {
		if c.Type == ActionRebalance {
			return &c
		}
	}
	return nil
}

func TestRebalanceCandidateUsesQuote(t *testing.T) {
	in := rebalanceInput()
	quotes := map[string]int64{"2": 430, "3": 503}
	in.Quote = func(from, _ ChannelMetrics, _ int64) (int64, bool) { q, ok := quotes[from.ChanID]; return q, ok }

	// 3 is dearer to route (503) but its own sats sell for less: 784 < 931.
	c := rebalanceCand(in)
	if c == nil || c.Action["from_chan"] != "3" || c.Action["amount_sat"] != int64(1_000_000) || c.Action["max_fee_ppm"] != int64(1006) {
		t.Fatalf("candidate: %+v", c)
	}
	if c.Facts["quote_ppm"] != int64(503) || c.Facts["cost_rate_pct"] != int64(22) || c.Facts["stock_days_after"] != int64(25) {
		t.Fatalf("facts: %+v", c.Facts)
	}
	// The budget shrinks the amount instead of dropping the candidate.
	in.Budget.Rebalance24hSat = 1_500
	if c = rebalanceCand(in); c == nil || c.Action["amount_sat"] != int64(490_000) {
		t.Fatalf("want 490000 for the 500 sat left, got %+v", c)
	}
	in.Budget.Rebalance24hSat = 1_990
	if c = rebalanceCand(in); c != nil {
		t.Fatalf("below the minimum amount: %+v", c.Action)
	}
	in.Budget.Rebalance24hSat = 0

	// A route only for a quarter of the amount.
	in.Quote = func(from, _ ChannelMetrics, amt int64) (int64, bool) {
		return 400, from.ChanID == "2" && amt <= 250_000
	}
	if c = rebalanceCand(in); c == nil || c.Action["from_chan"] != "2" || c.Action["amount_sat"] != int64(250_000) {
		t.Fatalf("halving: %+v", c)
	}
	// No route, or only one above 80 % of the target fee: no candidate.
	in.Quote = func(_, _ ChannelMetrics, _ int64) (int64, bool) { return 0, false }
	if rebalanceCand(in) != nil {
		t.Fatal("no route must give no candidate")
	}
	in.Quote = func(_, _ ChannelMetrics, _ int64) (int64, bool) { return 2_916, true }
	if rebalanceCand(in) != nil {
		t.Fatal("a quote above the ceiling must give no candidate")
	}
	in.Quote = func(_, _ ChannelMetrics, _ int64) (int64, bool) { return 2_000, true }
	in.Limits.RebalanceDailyBudgetSat = 50_000
	if c = rebalanceCand(in); c == nil || c.Action["max_fee_ppm"] != int64(2_915) {
		t.Fatalf("the ceiling holds over the quote factor: %+v", c)
	}
	// Two channels with the target's peer: the way back is not certain.
	in.Metrics[1].PeerPubkey = "02t"
	if rebalanceCand(in) != nil {
		t.Fatal("two channels to the target's peer must give no candidate")
	}
}

func TestRebalanceRisk(t *testing.T) {
	l := DefaultLimits()
	f := RebalanceFigures{AmountSat: 1_000_000, MaxPPM: 860, QuotePPM: 430, Quoted: true, SourceFeePPM: 501, TargetFeePPM: 3644,
		SourceLocalSat: 8_000_000, SourceCapacitySat: 10_000_000, TargetLocalSat: 1_400_000, TargetCapacitySat: 10_000_000,
		SourceAlias: "Kazumyon", TargetAlias: "bfx\nlnd1", Outflow30dSat: 3_000_000}
	if r := RebalanceRisk(f, l); r.Level != RiskGreen || r.Exceeded() {
		t.Fatalf("green: %+v", r)
	} else if n := strings.Join(r.Notes, "\n"); !strings.Contains(n, "bfx lnd1: 自分側 14% → 24%") || !strings.Contains(n, "原価率: 26%") {
		t.Fatalf("notes: %s", n)
	}
	f.TargetLocalSat = 3_000_000 // 40 days of stock
	if r := RebalanceRisk(f, l); r.Level != RiskYellow {
		t.Fatalf("yellow: %+v", r)
	}
	f.Outflow30dSat = 0
	if r := RebalanceRisk(f, l); r.Level != RiskRed || !strings.Contains(r.LineJA(), "流出なし") {
		t.Fatalf("no outflow is red: %+v", r)
	}
	f.Outflow30dSat, f.QuotePPM = 30_000_000, 3_200 // 3701/3644: a loss even if sold
	if r := RebalanceRisk(f, l); r.Level != RiskRed {
		t.Fatalf("a loss is red: %+v", r)
	}
}

func TestRebalancePredictionMustBeAboutSales(t *testing.T) {
	check := func(metric, op, chanID string, v float64, decision string) error {
		ve := &ValidationError{}
		checkPrediction(ve, &Prediction{Metric: metric, Op: op, Value: v, ByDays: 14, Confidence: "low", ChanID: chanID},
			ActionRebalance, decision, "1")
		return ve.orNil()
	}
	for _, ok := range []error{check("fwd_out_sat", PredAtLeast, "", 1, DecisionAccept), check("fee_earned_sat", PredAtLeast, "1", 5, DecisionModify),
		check("local_ratio", PredAtMost, "", 0.1, DecisionSkip)} {
		if ok != nil {
			t.Fatal(ok)
		}
	}
	for _, bad := range []error{check("local_ratio", PredAtLeast, "", 0.2, DecisionAccept), check("fwd_out_sat", PredAtMost, "", 9e6, DecisionAccept),
		check("fwd_out_sat", PredAtLeast, "", 0, DecisionAccept), check("fwd_out_sat", PredAtLeast, "2", 1, DecisionAccept)} {
		if bad == nil {
			t.Fatal("must be refused")
		}
	}
}
