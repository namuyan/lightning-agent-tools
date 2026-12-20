package ops

import (
	"testing"
	"time"
)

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

func TestOnchainBalanceLimitsOpenAndLoopIn(t *testing.T) {
	l := DefaultLimits()
	l.OpenMinAmountSat, l.OpenMaxAmountSat = 10_000_000, 10_000_000
	m := baseMetrics()
	m.ChanID, m.PeerPubkey, m.LocalSat, m.RemoteSat, m.CapacitySat = "1", "021", 500_000, 9_500_000, 10_000_000
	m.DaysOutsideMild, m.FeePPM, m.Flow30dOutSat = 10, 3000, 100_000
	m.FailedInsufficient30d, m.FailedInsufficientSat30d, m.PeerUptime7dPct = 6, 5_000_000, 100
	base := LiquidityInput{
		Date: "2026-12-20", Metrics: []ChannelMetrics{m},
		Health:       map[string]HealthResult{"1": {ChanID: "1", Label: HealthHealthy}},
		Budget:       Budget{RemainingSat: 100_000},
		Limits:       l,
		FeeRateSatVB: 2,
	}
	count := func(in LiquidityInput, typ string) (n int, amt int64) {
		for _, c := range GenerateLiquidityCandidates(in) {
			if c.Type == typ {
				n++
				amt, _ = c.Action["amount_sat"].(int64)
			}
		}
		return
	}

	// Unknown balance: nothing filtered, the amount follows the limits.
	if n, amt := count(base, ActionOpenChannel); n != 1 || amt != 10_000_000 {
		t.Fatalf("unknown balance: want 1 open of 10M, got %d (%d)", n, amt)
	}
	// Too little on-chain for 10M + the funding fee: no open.
	in := base
	in.Onchain = OnchainBalance{Known: true, SpendableSat: 10_000_000}
	if n, _ := count(in, ActionOpenChannel); n != 0 {
		t.Fatal("open offered without enough on-chain funds")
	}
	in.Onchain.SpendableSat = 10_001_000
	if n, _ := count(in, ActionOpenChannel); n != 1 {
		t.Fatal("open must be offered when the balance covers amount + fee")
	}

	// Loop In is shrunk to the balance minus the miner-fee margin.
	in = base
	in.Health = map[string]HealthResult{"1": {ChanID: "1", Label: HealthWatch}}
	in.LoopTerms = LoopTerms{InMinSat: 250_000, InMaxSat: 5_000_000}
	in.LoopIn = []LoopQuote{{AmountSat: 1_000_000, CostSat: 300}, {AmountSat: 2_000_000, CostSat: 500}}
	if n, amt := count(in, ActionLoopIn); n != 1 || amt != 2_000_000 {
		t.Fatalf("unknown balance: want loop in 2M, got %d (%d)", n, amt)
	}
	in.Onchain = OnchainBalance{Known: true, SpendableSat: 1_065_000}
	if n, amt := count(in, ActionLoopIn); n != 1 || amt != 1_010_000 {
		t.Fatalf("want loop in shrunk to 1.01M, got %d (%d)", n, amt)
	}
	in.Onchain.SpendableSat = 200_000
	if n, _ := count(in, ActionLoopIn); n != 0 {
		t.Fatal("loop in below the loopd minimum must not be offered")
	}
}

func TestParseOnchainBalance(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	if b := parseOnchainBalance("", now); b.Known {
		t.Fatal("no balance recorded yet")
	}
	raw := `{"confirmed_sat":3000000,"reserved_anchor_sat":100000,"spendable_sat":2900000,"updated_at":1800000000}`
	if b := parseOnchainBalance(raw, now); !b.Known || b.SpendableSat != 2_900_000 {
		t.Fatalf("balance: %+v", b)
	}
	if b := parseOnchainBalance(raw, now.Add(72*time.Hour)); b.Known {
		t.Fatal("a 3-day-old balance must count as unknown")
	}
}
