package ops

import (
	"fmt"
	"math"
	"sort"
)

// LiquidityInput bundles what the paid-action candidate generators need.
type LiquidityInput struct {
	Date      string
	Metrics   []ChannelMetrics
	Health    map[string]HealthResult
	Budget    Budget
	Limits    Limits
	LoopTerms LoopTerms
	LoopOut   []LoopQuote // latest quote batch, sorted by amount
	LoopIn    []LoopQuote
	// FeeRateSatVB is the current on-chain estimate for opens/closes
	// (0 = unknown: no open/close candidates).
	FeeRateSatVB float64
	Graph        []GraphNode
	// Onchain is the wallet's spendable on-chain balance. Opens and Loop In
	// are paid from it; with Known false nothing is filtered.
	Onchain OnchainBalance
}

// loopInOnchainMarginSat is kept free for the Loop In HTLC's miner fee.
const loopInOnchainMarginSat = 50_000

// Approximate vbytes of a funding and a cooperative closing transaction.
const (
	openTxVBytes  = 250
	closeTxVBytes = 200
)

func eligible(m ChannelMetrics, h HealthResult) bool {
	return m.ABGroup != "A" && h.Label != HealthCritical && m.Active
}

func needsLiquidity(m ChannelMetrics, h HealthResult) bool {
	return (h.Label == HealthWatch || h.Label == HealthDanger) && m.DaysOutsideMild >= 7
}

// nearestQuote returns the quote whose amount is closest to amt.
func nearestQuote(qs []LoopQuote, amt int64) (LoopQuote, bool) {
	if len(qs) == 0 {
		return LoopQuote{}, false
	}
	best := qs[0]
	for _, q := range qs[1:] {
		if abs64(q.AmountSat-amt) < abs64(best.AmountSat-amt) {
			best = q
		}
	}
	return best, true
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func floorTo(v, step int64) int64 { return v / step * step }

// GenerateLiquidityCandidates builds rebalance, loop, close and open
// candidates. All of them cost money, so each one is checked against the
// remaining budget; ids are assigned later by the caller.
func GenerateLiquidityCandidates(in LiquidityInput) []Candidate {
	l := in.Limits
	var out []Candidate
	byLabel := func(ms []ChannelMetrics) {
		sort.SliceStable(ms, func(i, j int) bool {
			hi, hj := in.Health[ms[i].ChanID].Label.Rank(), in.Health[ms[j].ChanID].Label.Rank()
			if hi != hj {
				return hi > hj
			}
			return ms[i].ChanID < ms[j].ChanID
		})
	}
	ms := append([]ChannelMetrics(nil), in.Metrics...)
	byLabel(ms)

	remaining := in.Budget.RemainingSat
	rebalanceLeft := l.RebalanceDailyBudgetSat - in.Budget.Rebalance24hSat

	// Sources for circular rebalances: channels with spare local balance.
	type src struct {
		m      ChannelMetrics
		excess int64
	}
	var sources []*src
	for _, m := range ms {
		h := in.Health[m.ChanID]
		if !eligible(m, h) || m.LocalRatio() < 0.6 {
			continue
		}
		sources = append(sources, &src{m, m.LocalSat - m.CapacitySat/2})
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].excess > sources[j].excess })

	rebalanced := map[string]bool{}

	// ---------------------------------------------------------- rebalance
	for _, m := range ms {
		h := in.Health[m.ChanID]
		if !eligible(m, h) || !needsLiquidity(m, h) || m.LocalRatio() > 0.2 {
			continue
		}
		if m.Flow30dOutSat == 0 && m.FailedInsufficient30d == 0 {
			continue // idle: refilling it would be wasted money
		}
		maxPPM := int64(math.Floor(float64(m.FeePPM) * l.RebalanceFeeFactor))
		if maxPPM < 10 {
			continue
		}
		deficit := m.CapacitySat/2 - m.LocalSat
		for _, s := range sources {
			if s.excess < l.RebalanceMinAmountSat || s.m.ChanID == m.ChanID {
				continue
			}
			amt := floorTo(min64(deficit, s.excess, l.RebalanceMaxAmountSat), 10_000)
			if amt < l.RebalanceMinAmountSat {
				continue
			}
			maxCost := amt * maxPPM / 1_000_000
			if maxCost > remaining || maxCost > rebalanceLeft {
				continue
			}
			s.excess -= amt
			remaining -= maxCost
			rebalanceLeft -= maxCost
			rebalanced[m.ChanID] = true
			out = append(out, Candidate{
				Kind: "rebalance", Type: ActionRebalance, ChanID: m.ChanID, PeerPubkey: m.PeerPubkey,
				Action:  map[string]any{"from_chan": s.m.ChanID, "to_chan": m.ChanID, "amount_sat": amt, "max_fee_ppm": maxPPM},
				Current: map[string]any{"amount_sat": int64(0), "max_fee_ppm": int64(0), "local_ratio": round2(m.LocalRatio())},
				Reason:  "local_light_circular_rebalance",
				Facts: map[string]any{
					"target_fee_ppm": m.FeePPM, "earn_ppm": m.FeePPM, "max_cost_sat": maxCost,
					"source_local_ratio": round2(s.m.LocalRatio()), "target_local_ratio": round2(m.LocalRatio()),
					"flow_30d_out_sat": m.Flow30dOutSat, "failed_insufficient_30d": m.FailedInsufficient30d,
					"budget_remaining_sat": in.Budget.RemainingSat,
				},
				ExpectedEffect: fmt.Sprintf("Move %d sat from %s to %s for at most %d sat (%d ppm < earn %d ppm); target local ratio %.2f→~%.2f.",
					amt, s.m.ChanID, m.ChanID, maxCost, maxPPM, m.FeePPM, m.LocalRatio(),
					float64(m.LocalSat+amt)/float64(m.CapacitySat)),
				Health: h.Label,
			})
			break
		}
	}

	// ---------------------------------------------------------- loop
	t := in.LoopTerms
	for _, m := range ms {
		h := in.Health[m.ChanID]
		if !eligible(m, h) || !needsLiquidity(m, h) {
			continue
		}
		ratio := m.LocalRatio()
		switch {
		case ratio >= 0.8 && t.OutMinSat > 0 && m.Flow30dInSat > 0:
			amt := floorTo(min64(m.LocalSat-m.CapacitySat/2, t.OutMaxSat, l.LoopMaxAmountSat), 10_000)
			if amt < t.OutMinSat {
				continue
			}
			q, ok := nearestQuote(in.LoopOut, amt)
			if !ok {
				continue
			}
			ppm := q.CostPPM()
			est := amt * ppm / 1_000_000
			maxCost := est + est/10 + 1 // quotes store the worst case; +10% for fee drift
			if ppm > l.LoopMaxCostPPM || maxCost > remaining {
				continue
			}
			remaining -= maxCost
			out = append(out, Candidate{
				Kind: "loop", Type: ActionLoopOut, ChanID: m.ChanID, PeerPubkey: m.PeerPubkey,
				Action:  map[string]any{"chan_id": m.ChanID, "amount_sat": amt, "max_cost_sat": maxCost},
				Current: map[string]any{"amount_sat": int64(0), "max_cost_sat": int64(0), "local_ratio": round2(ratio)},
				Reason:  "local_heavy_loop_out",
				Facts: map[string]any{"quote_cost_ppm": ppm, "quote_amount_sat": q.AmountSat, "worst_case_cost_sat": est,
					"flow_30d_in_sat": m.Flow30dInSat, "budget_remaining_sat": in.Budget.RemainingSat},
				ExpectedEffect: fmt.Sprintf("Loop Out %d sat (worst case ~%d sat, %d ppm) moves local ratio %.2f→~%.2f and adds inbound capacity.",
					amt, est, ppm, ratio, float64(m.LocalSat-amt)/float64(m.CapacitySat)),
				Health: h.Label,
			})
		case ratio <= 0.2 && t.InMinSat > 0 && !rebalanced[m.ChanID] &&
			(m.Flow30dOutSat > 0 || m.FailedInsufficient30d > 0):
			amt := floorTo(min64(m.CapacitySat/2-m.LocalSat, t.InMaxSat, l.LoopMaxAmountSat), 10_000)
			if in.Onchain.Known {
				amt = min64(amt, floorTo(in.Onchain.SpendableSat-loopInOnchainMarginSat, 10_000))
			}
			if amt < t.InMinSat {
				continue
			}
			q, ok := nearestQuote(in.LoopIn, amt)
			if !ok {
				continue
			}
			ppm := q.CostPPM()
			est := amt * ppm / 1_000_000
			maxCost := est + est/10 + 1 // quotes store the worst case; +10% for fee drift
			if ppm > l.LoopMaxCostPPM || maxCost > remaining {
				continue
			}
			remaining -= maxCost
			out = append(out, Candidate{
				Kind: "loop", Type: ActionLoopIn, ChanID: m.ChanID, PeerPubkey: m.PeerPubkey,
				Action:  map[string]any{"chan_id": m.ChanID, "last_hop": m.PeerPubkey, "amount_sat": amt, "max_cost_sat": maxCost},
				Current: map[string]any{"amount_sat": int64(0), "max_cost_sat": int64(0), "local_ratio": round2(ratio)},
				Reason:  "local_light_loop_in",
				Facts: map[string]any{"quote_cost_ppm": ppm, "quote_amount_sat": q.AmountSat, "worst_case_cost_sat": est,
					"flow_30d_out_sat": m.Flow30dOutSat, "failed_insufficient_30d": m.FailedInsufficient30d,
					"budget_remaining_sat": in.Budget.RemainingSat, "onchain_spendable_sat": in.Onchain.factValue(),
					"note": "no rebalance source was available"},
				ExpectedEffect: fmt.Sprintf("Loop In %d sat via this peer (worst case ~%d sat, %d ppm) raises local ratio %.2f→~%.2f. Needs on-chain funds.",
					amt, est, ppm, ratio, float64(m.LocalSat+amt)/float64(m.CapacitySat)),
				Health: h.Label,
			})
		}
	}

	if in.FeeRateSatVB <= 0 {
		return out
	}
	satvb := int64(math.Ceil(in.FeeRateSatVB))

	// ---------------------------------------------------------- close
	if float64(satvb) <= l.CloseMaxSatPerVB {
		for _, m := range ms {
			h := in.Health[m.ChanID]
			if h.Label != HealthDanger || m.Important || m.InExperiment {
				continue
			}
			idle := idleDays(m)
			poorPeer := m.PeerUptime7dPct >= 0 && m.PeerUptime7dPct < 80
			if idle < l.CloseIdleDays && !(poorPeer && idle >= 30) {
				continue
			}
			cost := satvb * closeTxVBytes
			out = append(out, Candidate{
				Kind: "close", Type: ActionCloseChannel, ChanID: m.ChanID, PeerPubkey: m.PeerPubkey,
				Action:  map[string]any{"chan_id": m.ChanID, "sat_per_vbyte": satvb},
				Current: map[string]any{"local_sat": m.LocalSat, "capacity_sat": m.CapacitySat},
				Reason:  map[bool]string{true: "poor_peer_uptime", false: "long_idle"}[poorPeer && idle < l.CloseIdleDays],
				Facts: map[string]any{"idle_days": idle, "peer_uptime_7d_pct": m.PeerUptime7dPct,
					"fee_30d_sat": m.Fee30dSat, "estimated_close_fee_sat": cost, "sat_per_vbyte": satvb},
				ExpectedEffect: fmt.Sprintf("Cooperative close frees %d sat local balance for better use; on-chain cost ~%d sat at %d sat/vB.",
					m.LocalSat, cost, satvb),
				Health: h.Label,
			})
		}
	}

	// ---------------------------------------------------------- open
	// Phase 3 entry conditions: no danger/critical channels and budget left.
	for _, h := range in.Health {
		if h.Label == HealthDanger || h.Label == HealthCritical {
			return out
		}
	}
	if remaining <= 0 || float64(satvb) > l.OpenMaxSatPerVB {
		return out
	}
	openCost := satvb * openTxVBytes
	peers := map[string]bool{}
	for _, m := range ms {
		peers[m.PeerPubkey] = true
	}
	opened := 0
	for _, m := range ms {
		if m.FailedInsufficient30d < 5 || m.LocalRatio() > 0.3 || m.PeerUptime7dPct < 99 || openCost > remaining {
			continue
		}
		amt := min64(max64(m.CapacitySat, l.OpenMinAmountSat), l.OpenMaxAmountSat)
		if !in.Onchain.covers(amt + openCost) {
			continue
		}
		income30 := m.FailedInsufficientSat30d * m.FeePPM / 1_000_000
		if income30 <= 0 {
			continue
		}
		payback := openCost * 30 / income30
		if payback > l.OpenMaxPaybackDays {
			continue
		}
		remaining -= openCost
		opened++
		out = append(out, Candidate{
			Kind: "open", Type: ActionOpenChannel, ChanID: "", PeerPubkey: m.PeerPubkey,
			Action:  map[string]any{"peer_pubkey": m.PeerPubkey, "amount_sat": amt, "sat_per_vbyte": satvb},
			Current: map[string]any{"amount_sat": int64(0)},
			Reason:  "failed_htlc_demand",
			Facts: map[string]any{"existing_chan_id": m.ChanID, "failed_insufficient_30d": m.FailedInsufficient30d,
				"failed_insufficient_sat_30d": m.FailedInsufficientSat30d, "fee_ppm": m.FeePPM,
				"estimated_open_fee_sat": openCost, "estimated_income_30d_sat": income30, "payback_days": payback,
				"onchain_spendable_sat": in.Onchain.factValue()},
			ExpectedEffect: fmt.Sprintf("A second %d sat channel to this peer could capture ~%d sat/30d of failed demand; payback ~%d days.",
				amt, income30, payback),
			Health: in.Health[m.ChanID].Label,
		})
	}
	// Exploratory candidates from the graph (low confidence, max 2).
	explore := 0
	for _, n := range in.Graph {
		if explore >= 2 || peers[n.Pubkey] || !n.HasAddress || n.NumChannels < 50 || openCost > remaining ||
			!in.Onchain.covers(l.OpenMinAmountSat+openCost) {
			continue
		}
		explore++
		remaining -= openCost
		out = append(out, Candidate{
			Kind: "open", Type: ActionOpenChannel, PeerPubkey: n.Pubkey,
			Action:  map[string]any{"peer_pubkey": n.Pubkey, "amount_sat": l.OpenMinAmountSat, "sat_per_vbyte": satvb},
			Current: map[string]any{"amount_sat": int64(0)},
			Reason:  "graph_exploratory",
			Facts: map[string]any{"num_channels": n.NumChannels, "capacity_sat": n.CapacitySat,
				"median_fee_ppm": n.MedianFeePPM, "estimated_open_fee_sat": openCost,
				"onchain_spendable_sat": in.Onchain.factValue(),
				"confidence":            "low", "note": "no routing-demand evidence; treat as an experiment"},
			ExpectedEffect: fmt.Sprintf("Exploratory %d sat channel to a well-connected node (%d channels); track for 30 days.",
				l.OpenMinAmountSat, n.NumChannels),
		})
	}
	return out
}

func min64(vs ...int64) int64 {
	m := vs[0]
	for _, v := range vs[1:] {
		if v < m {
			m = v
		}
	}
	return m
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// NumberCandidates assigns sequential ids for a date.
func NumberCandidates(date string, cs []Candidate) {
	for i := range cs {
		cs[i].ID = fmt.Sprintf("cand-%s-%04d", compactDate(date), i+1)
		cs[i].Date = date
	}
}
