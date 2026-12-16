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

// CollectLoopData stores server terms and quotes for representative
// amounts, and reconciles finished swaps into liquidity_costs. It runs as
// the executor user because only it holds the loop macaroon.
func CollectLoopData(ctx context.Context, c *loopclient.Client, s *ops.Store, l ops.Limits, now time.Time) error {
	t, err := c.Terms(ctx)
	if err != nil {
		return fmt.Errorf("terms: %w", err)
	}
	if err := s.SetLoopTerms(ops.LoopTerms{OutMinSat: t.OutMin, OutMaxSat: t.OutMax,
		InMinSat: t.InMin, InMaxSat: t.InMax, UpdatedAt: now.Unix()}); err != nil {
		return err
	}
	conf := l.LoopSweepConfTarget
	if conf <= 0 {
		conf = 100
	}
	for _, amt := range []int64{250_000, 500_000, 1_000_000, 2_000_000, 5_000_000} {
		if amt > l.LoopMaxAmountSat {
			continue
		}
		if amt >= t.OutMin && amt <= t.OutMax {
			if q, err := c.QuoteOut(ctx, amt, conf); err == nil {
				// Store the worst case the executor will enforce, so that
				// candidates and budgets are conservative.
				worst := q.SwapFeeSat + 3*q.SweepFeeSat + routingCap(amt, l.LoopMaxRoutingFeePPM) +
					routingCap(q.PrepayAmtSat, l.LoopMaxRoutingFeePPM)
				d, _ := json.Marshal(map[string]any{"quote": q, "expected_cost_sat": q.ExpectedCost()})
				_ = s.InsertLoopQuote(ops.LoopQuote{TS: now.Unix(), Direction: "out", AmountSat: amt, CostSat: worst, Detail: string(d)})
			}
		}
		if amt >= t.InMin && amt <= t.InMax {
			if q, err := c.QuoteIn(ctx, amt, ""); err == nil {
				worst := q.SwapFeeSat + 3*q.PublishFeeSat
				d, _ := json.Marshal(map[string]any{"quote": q, "expected_cost_sat": q.ExpectedCost()})
				_ = s.InsertLoopQuote(ops.LoopQuote{TS: now.Unix(), Direction: "in", AmountSat: amt, CostSat: worst, Detail: string(d)})
			}
		}
	}
	swaps, err := c.ListSwaps(ctx)
	if err != nil {
		return fmt.Errorf("list swaps: %w", err)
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
		if err := s.UpsertLiquidityCost(ops.LiquidityCost{Ref: "loop:" + sw.ID, TS: sw.LastUpdateNs / 1e9,
			Kind: kind, ChanID: chanID, AmountSat: sw.AmountSat, CostSat: sw.CostSat,
			Detail: "state=" + sw.State}); err != nil {
			return err
		}
	}
	return nil
}
