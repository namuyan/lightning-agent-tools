package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/loopclient"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

// Loop implements LoopOps with loopd's REST API. Before every swap it
// re-quotes and derives every fee limit from the quote and guardrails, so
// the worst case can never exceed max_cost_sat.
type Loop struct {
	C *loopclient.Client
	L ops.Limits
}

func routingCap(amt, ppm int64) int64 { return 10 + amt*ppm/1_000_000 }

// LoopOut implements LoopOps.
func (l *Loop) LoopOut(ctx context.Context, chanID string, amt, maxCost int64, label string) (string, int64, error) {
	conf := l.L.LoopSweepConfTarget
	if conf <= 0 {
		conf = 100
	}
	q, err := l.C.QuoteOut(ctx, amt, conf)
	if err != nil {
		return "", 0, err
	}
	routing := routingCap(amt, l.L.LoopMaxRoutingFeePPM)
	prepayRouting := routingCap(q.PrepayAmtSat, l.L.LoopMaxRoutingFeePPM)
	// Allow the sweep fee to rise up to 3x the quote before loopd waits.
	maxMiner := q.SweepFeeSat * 3
	worst := q.SwapFeeSat + maxMiner + routing + prepayRouting
	if worst > maxCost {
		return "", 0, fmt.Errorf("worst-case cost %d sat (swap %d + miner<=%d + routing<=%d+%d) exceeds max_cost_sat %d",
			worst, q.SwapFeeSat, maxMiner, routing, prepayRouting, maxCost)
	}
	id, err := l.C.LoopOut(ctx, loopclient.OutRequest{
		AmountSat: amt, ChanID: chanID, MaxSwapFee: q.SwapFeeSat, MaxPrepayAmt: q.PrepayAmtSat,
		MaxMinerFee: maxMiner, MaxSwapRoutingFee: routing, MaxPrepayRoutingFee: prepayRouting,
		SweepConfTarget: int32(conf), Label: label,
	})
	return id, q.ExpectedCost(), err
}

// LoopIn implements LoopOps.
func (l *Loop) LoopIn(ctx context.Context, chanID, lastHop string, amt, maxCost int64, label string) (string, int64, error) {
	q, err := l.C.QuoteIn(ctx, amt, lastHop)
	if err != nil {
		return "", 0, err
	}
	maxMiner := q.PublishFeeSat * 3
	if worst := q.SwapFeeSat + maxMiner; worst > maxCost {
		return "", 0, fmt.Errorf("worst-case cost %d sat (swap %d + miner<=%d) exceeds max_cost_sat %d",
			worst, q.SwapFeeSat, maxMiner, maxCost)
	}
	id, err := l.C.LoopIn(ctx, loopclient.InRequest{AmountSat: amt, LastHop: lastHop,
		MaxSwapFee: q.SwapFeeSat, MaxMinerFee: maxMiner, Label: label})
	return id, q.ExpectedCost(), err
}

// LoopQuoteResult is one attempted quote in a LoopDataReport.
type LoopQuoteResult struct {
	Direction string `json:"direction"`
	AmountSat int64  `json:"amount_sat"`
	Stored    bool   `json:"stored"`
	CostSat   int64  `json:"worst_cost_sat,omitempty"`
	CostPPM   int64  `json:"worst_cost_ppm,omitempty"`
	Error     string `json:"error,omitempty"`
}

// LoopDataReport summarizes one CollectLoopData run, so that `execute
// quotes` says what it stored and which quotes it could not get, instead
// of exiting silently.
type LoopDataReport struct {
	TS          int64             `json:"ts"`
	Terms       ops.LoopTerms     `json:"terms"`
	Quotes      []LoopQuoteResult `json:"quotes"`
	Stored      int               `json:"stored"`
	Failed      int               `json:"failed"`
	Skipped     []string          `json:"skipped,omitempty"`
	SwapsSynced int               `json:"swaps_synced"`
	// OwnerSwaps counts synced swaps the owner ran by hand (not started by
	// lnops); VoidedPredictions the predictions they made unmeasurable.
	OwnerSwaps        int   `json:"owner_swaps"`
	VoidedPredictions int64 `json:"voided_predictions"`
}

// CollectLoopData stores server terms and quotes for representative
// amounts, and records the cost of finished swaps. The report lists every
// attempted quote with its result; amounts outside the server terms or
// above loop_max_amount_sat are listed under Skipped.
func CollectLoopData(ctx context.Context, c *loopclient.Client, s *ops.Store, l ops.Limits, now time.Time) (LoopDataReport, error) {
	rep := LoopDataReport{TS: now.Unix()}
	t, err := c.Terms(ctx)
	if err != nil {
		return rep, fmt.Errorf("terms: %w", err)
	}
	rep.Terms = ops.LoopTerms{OutMinSat: t.OutMin, OutMaxSat: t.OutMax,
		InMinSat: t.InMin, InMaxSat: t.InMax, UpdatedAt: now.Unix()}
	if err := s.SetLoopTerms(rep.Terms); err != nil {
		return rep, err
	}
	conf := l.LoopSweepConfTarget
	if conf <= 0 {
		conf = 100
	}
	record := func(dir string, amt, worst int64, detail []byte, qerr error) {
		r := LoopQuoteResult{Direction: dir, AmountSat: amt}
		if qerr == nil {
			qerr = s.InsertLoopQuote(ops.LoopQuote{TS: now.Unix(), Direction: dir,
				AmountSat: amt, CostSat: worst, Detail: string(detail)})
		}
		if qerr != nil {
			r.Error = qerr.Error()
			rep.Failed++
		} else {
			r.Stored, r.CostSat = true, worst
			if amt > 0 {
				r.CostPPM = worst * 1_000_000 / amt
			}
			rep.Stored++
		}
		rep.Quotes = append(rep.Quotes, r)
	}
	for _, amt := range []int64{250_000, 500_000, 1_000_000, 2_000_000, 5_000_000} {
		if amt > l.LoopMaxAmountSat {
			rep.Skipped = append(rep.Skipped, fmt.Sprintf("%d: above loop_max_amount_sat %d", amt, l.LoopMaxAmountSat))
			continue
		}
		if amt >= t.OutMin && amt <= t.OutMax {
			q, err := c.QuoteOut(ctx, amt, conf)
			var worst int64
			var d []byte
			if err == nil {
				// Store the worst case the executor will enforce, so that
				// candidates and budgets are conservative.
				worst = q.SwapFeeSat + 3*q.SweepFeeSat + routingCap(amt, l.LoopMaxRoutingFeePPM) +
					routingCap(q.PrepayAmtSat, l.LoopMaxRoutingFeePPM)
				d, _ = json.Marshal(map[string]any{"quote": q, "expected_cost_sat": q.ExpectedCost()})
			}
			record("out", amt, worst, d, err)
		} else {
			rep.Skipped = append(rep.Skipped, fmt.Sprintf("out %d: outside server terms %d-%d", amt, t.OutMin, t.OutMax))
		}
		if amt >= t.InMin && amt <= t.InMax {
			q, err := c.QuoteIn(ctx, amt, "")
			var worst int64
			var d []byte
			if err == nil {
				worst = q.SwapFeeSat + 3*q.PublishFeeSat
				d, _ = json.Marshal(map[string]any{"quote": q, "expected_cost_sat": q.ExpectedCost()})
			}
			record("in", amt, worst, d, err)
		} else {
			rep.Skipped = append(rep.Skipped, fmt.Sprintf("in %d: outside server terms %d-%d", amt, t.InMin, t.InMax))
		}
	}
	swaps, err := c.ListSwaps(ctx)
	if err != nil {
		return rep, fmt.Errorf("list swaps: %w", err)
	}
	for _, sw := range swaps {
		if sw.State != "SUCCESS" && sw.State != "FAILED" {
			continue
		}
		if sw.CostSat == 0 && sw.State == "FAILED" {
			continue
		}
		kind := "loop_out"
		if strings.Contains(sw.Type, "IN") {
			kind = "loop_in"
		}
		chanID := ""
		if len(sw.OutgoingChans) > 0 {
			chanID = sw.OutgoingChans[0]
		}
		// Channels the swap moved: Loop Out the outgoing channels, Loop In
		// the channels with the last hop (none known: every channel).
		chans := sw.OutgoingChans
		if kind == "loop_in" {
			chans = nil
			if sw.LastHop != "" {
				chans, _ = s.ChannelsOfPeer(sw.LastHop)
				if chanID == "" && len(chans) == 1 {
					chanID = chans[0]
				}
			}
		}
		origin := ops.OriginOwner
		if strings.HasPrefix(sw.Label, "lnops:") {
			origin = ops.OriginAgent
		}
		stored, err := s.UpsertLiquidityCost(ops.LiquidityCost{Ref: "loop:" + sw.ID, TS: sw.LastUpdateNs / 1e9,
			Kind: kind, ChanID: chanID, AmountSat: sw.AmountSat, CostSat: sw.CostSat,
			Detail: "state=" + sw.State, Origin: origin})
		if err != nil {
			return rep, err
		}
		if stored == ops.OriginOwner {
			rep.OwnerSwaps++
			if sw.State == "SUCCESS" {
				n, err := s.VoidForOwnerAction(chans, sw.LastUpdateNs/1e9, "loop:"+sw.ID)
				if err != nil {
					return rep, err
				}
				rep.VoidedPredictions += n
			}
		}
		rep.SwapsSynced++
	}
	return rep, nil
}
