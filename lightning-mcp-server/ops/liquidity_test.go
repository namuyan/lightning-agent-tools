package ops

import "testing"

func TestGenerateLiquidityCandidates(t *testing.T) {
	l := DefaultLimits()
	mk := func(id string, local int64, label HealthLabel) (ChannelMetrics, HealthResult) {
		m := baseMetrics()
		m.ChanID, m.PeerPubkey, m.LocalSat, m.RemoteSat = id, "02"+id, local, 1_000_000-local
		m.DaysOutsideMild, m.FeePPM = 10, 500
		m.Flow30dOutSat, m.Flow30dInSat = 100_000, 100_000
		return m, HealthResult{ChanID: id, Label: label}
	}
	light, hl := mk("1", 100_000, HealthWatch) // needs inbound liquidity
	heavy, hh := mk("2", 900_000, HealthWatch) // source / loop out
	ctrl, hc := mk("3", 50_000, HealthWatch)
	ctrl.ABGroup = "A" // control group: never touched
	in := LiquidityInput{
		Date: "2026-12-16", Metrics: []ChannelMetrics{light, heavy, ctrl},
		Health:    map[string]HealthResult{"1": hl, "2": hh, "3": hc},
		Budget:    Budget{RemainingSat: 10_000},
		Limits:    l,
		LoopTerms: LoopTerms{OutMinSat: 250_000, OutMaxSat: 5_000_000, InMinSat: 250_000, InMaxSat: 5_000_000},
		LoopOut:   []LoopQuote{{AmountSat: 250_000, CostSat: 1000}, {AmountSat: 500_000, CostSat: 1800}},
	}
	cs := GenerateLiquidityCandidates(in)
	NumberCandidates(in.Date, cs)
	var reb, lo int
	for _, c := range cs {
		if c.ChanID == "3" {
			t.Fatalf("control group channel got a candidate: %+v", c)
		}
		switch c.Type {
		case ActionRebalance:
			reb++
			if c.Action["from_chan"] != "2" || c.Action["to_chan"] != "1" || c.Action["max_fee_ppm"] != int64(400) {
				t.Fatalf("rebalance: %+v", c.Action)
			}
		case ActionLoopOut:
			lo++
			if c.Action["amount_sat"] != int64(400_000) {
				t.Fatalf("loop out amount: %+v", c.Action)
			}
		case ActionLoopIn:
			t.Fatal("loop in must not be offered when a rebalance source exists")
		}
	}
	if reb != 1 || lo != 1 {
		t.Fatalf("want 1 rebalance + 1 loop out, got %d/%d: %+v", reb, lo, cs)
	}
	if cs[0].ID != "cand-20261216-0001" {
		t.Fatalf("ids: %s", cs[0].ID)
	}

	// No budget: nothing that costs money.
	in.Budget.RemainingSat = 0
	if cs := GenerateLiquidityCandidates(in); len(cs) != 0 {
		t.Fatalf("no budget must give no paid candidates: %+v", cs)
	}

	// Close and open candidates need a fee estimate.
	in.Budget.RemainingSat = 10_000
	in.FeeRateSatVB = 3
	dead, hd := mk("4", 500_000, HealthDanger)
	dead.DaysSinceFwdOut, dead.DaysSinceFwdIn = 120, 120
	in.Metrics = append(in.Metrics, dead)
	in.Health["4"] = hd
	var closes int
	for _, c := range GenerateLiquidityCandidates(in) {
		if c.Type == ActionCloseChannel {
			closes++
		}
		if c.Type == ActionOpenChannel {
			t.Fatal("no opens while a channel is in danger")
		}
	}
	if closes != 1 {
		t.Fatalf("want 1 close candidate, got %d", closes)
	}
}
