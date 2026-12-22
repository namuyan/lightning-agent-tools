package collector

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strconv"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
)

// StreamFailedHTLCs subscribes to lnd's HTLC event stream and records
// failed forwards (reason = lnd FailureDetail, e.g. INSUFFICIENT_BALANCE).
// It reconnects until ctx is cancelled.
func (c *Collector) StreamFailedHTLCs(ctx context.Context) {
	if c.Router == nil {
		return
	}
	backoff := 5 * time.Second
	for ctx.Err() == nil {
		err := c.streamOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		c.logf("htlc stream ended: %v (retry in %s)", err, backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 5*time.Minute {
			backoff *= 2
		}
	}
}

func (c *Collector) streamOnce(ctx context.Context) error {
	stream, err := c.Router.SubscribeHtlcEvents(ctx, &routerrpc.SubscribeHtlcEventsRequest{})
	if err != nil {
		return err
	}
	// A failure downstream of our peer (ForwardFailEvent) carries no
	// amount; the ForwardEvent of the same HTLC did, so keep it until the
	// HTLC settles or fails.
	inflight := newInflight()
	for {
		ev, err := stream.Recv()
		if err == io.EOF {
			return fmt.Errorf("stream closed")
		}
		if err != nil {
			return err
		}
		if ev.EventType != routerrpc.HtlcEvent_FORWARD {
			continue
		}
		f := ops.FailedHTLC{
			TS:      time.Unix(0, int64(ev.TimestampNs)).Unix(),
			ChanIn:  strconv.FormatUint(ev.IncomingChannelId, 10),
			ChanOut: strconv.FormatUint(ev.OutgoingChannelId, 10),
		}
		key := htlcKey{ev.IncomingChannelId, ev.IncomingHtlcId}
		switch e := ev.Event.(type) {
		case *routerrpc.HtlcEvent_ForwardEvent:
			if e.ForwardEvent != nil && e.ForwardEvent.Info != nil {
				inflight.add(key, int64(e.ForwardEvent.Info.OutgoingAmtMsat/1000), time.Now())
			}
			continue
		case *routerrpc.HtlcEvent_SettleEvent:
			inflight.take(key)
			continue
		case *routerrpc.HtlcEvent_LinkFailEvent:
			lf := e.LinkFailEvent
			if lf == nil {
				continue
			}
			f.Reason = lf.FailureDetail.String()
			if lf.Info != nil {
				f.AmountSat = int64(lf.Info.OutgoingAmtMsat / 1000)
			}
		case *routerrpc.HtlcEvent_ForwardFailEvent:
			// Failed downstream of our peer; the amount comes from the
			// forward event (0 if it was before this stream started).
			f.Reason = "DOWNSTREAM_FAIL"
			f.AmountSat = inflight.take(key)
		default:
			continue
		}
		if f.TS == 0 {
			f.TS = c.now().Unix()
		}
		if err := c.Store.InsertFailedHTLC(f); err != nil {
			c.logf("store failed htlc: %v", err)
		}
	}
}

type htlcKey struct{ chanID, htlcID uint64 }

// inflight remembers the outgoing amount of forwarded HTLCs that have not
// resolved yet. It is bounded: old entries (an HTLC can stay pending for
// days) are dropped rather than kept forever.
type inflight struct {
	m map[htlcKey]inflightHTLC
}

type inflightHTLC struct {
	sat int64
	at  time.Time
}

const (
	inflightMax    = 20000
	inflightMaxAge = 24 * time.Hour
)

func newInflight() *inflight { return &inflight{m: map[htlcKey]inflightHTLC{}} }

func (f *inflight) add(k htlcKey, sat int64, now time.Time) {
	if len(f.m) >= inflightMax {
		for key, v := range f.m {
			if now.Sub(v.at) > inflightMaxAge {
				delete(f.m, key)
			}
		}
		if len(f.m) >= inflightMax {
			return
		}
	}
	f.m[k] = inflightHTLC{sat, now}
}

// take returns and forgets the amount of an HTLC (0 if unknown).
func (f *inflight) take(k htlcKey) int64 {
	v, ok := f.m[k]
	if !ok {
		return 0
	}
	delete(f.m, k)
	return v.sat
}

// RebalanceCosts reconciles circular rebalances (successful payments to
// ourselves) into liquidity_costs.
func (c *Collector) RebalanceCosts(ctx context.Context) error {
	if c.ourPubkey == "" {
		gi, err := c.LN.GetInfo(ctx, &lnrpc.GetInfoRequest{})
		if err != nil {
			return err
		}
		c.ourPubkey = gi.IdentityPubkey
	}
	offset, _ := strconv.ParseUint(c.Store.GetMeta("payments_index"), 10, 64)
	for page := 0; page < 100; page++ {
		resp, err := c.LN.ListPayments(ctx, &lnrpc.ListPaymentsRequest{
			IndexOffset: offset, MaxPayments: 500,
		})
		if err != nil {
			return err
		}
		for _, p := range resp.Payments {
			if p.Status != lnrpc.Payment_SUCCEEDED {
				continue
			}
			for _, h := range p.Htlcs {
				if h.Status != lnrpc.HTLCAttempt_SUCCEEDED || h.Route == nil || len(h.Route.Hops) < 2 {
					continue
				}
				last := h.Route.Hops[len(h.Route.Hops)-1]
				if last.PubKey != c.ourPubkey {
					continue // a normal payment, not a rebalance
				}
				first := h.Route.Hops[0]
				// The rebalanced channel is the one the payment came back in on.
				target := strconv.FormatUint(last.ChanId, 10)
				ts := h.ResolveTimeNs / 1e9
				from := strconv.FormatUint(first.ChanId, 10)
				// A rebalance into target right after lnops executed one is
				// the agent's; anything else was run by the owner.
				origin := ops.OriginOwner
				if c.Store.AgentStartedRebalance(target, ts) {
					origin = ops.OriginAgent
				}
				stored, err := c.Store.UpsertLiquidityCost(ops.LiquidityCost{
					Ref:       fmt.Sprintf("rebalance:%s:%d", p.PaymentHash, h.AttemptId),
					TS:        ts,
					Kind:      "rebalance",
					ChanID:    target,
					AmountSat: h.Route.TotalAmtMsat/1000 - h.Route.TotalFeesMsat/1000,
					CostSat:   (h.Route.TotalFeesMsat + 999) / 1000,
					Detail:    fmt.Sprintf("from=%s to=%s", from, target),
					Origin:    origin,
				})
				if err != nil {
					return err
				}
				if stored == ops.OriginOwner {
					if _, err := c.Store.VoidForOwnerAction([]string{from, target}, ts, "rebalance:"+p.PaymentHash); err != nil {
						return err
					}
				}
			}
		}
		if resp.LastIndexOffset > offset {
			offset = resp.LastIndexOffset
			_ = c.Store.SetMeta("payments_index", strconv.FormatUint(offset, 10))
		}
		if len(resp.Payments) < 500 {
			return nil
		}
	}
	return nil
}

// Graph stores a daily summary of the 300 largest nodes in the graph
// (candidate peers for new channels).
func (c *Collector) Graph(ctx context.Context) error {
	date := c.now().Format("2006-01-02")
	if c.Store.GetMeta("last_graph") == date {
		return nil
	}
	g, err := c.LN.DescribeGraph(ctx, &lnrpc.ChannelGraphRequest{})
	if err != nil {
		return err
	}
	type agg struct {
		n    ops.GraphNode
		fees []int64
	}
	nodes := map[string]*agg{}
	for _, n := range g.Nodes {
		a := &agg{n: ops.GraphNode{Pubkey: n.PubKey, Alias: n.Alias, LastUpdate: int64(n.LastUpdate),
			HasAddress: len(n.Addresses) > 0}}
		nodes[n.PubKey] = a
	}
	add := func(pub string, cap int64, p *lnrpc.RoutingPolicy) {
		a, ok := nodes[pub]
		if !ok {
			return
		}
		a.n.NumChannels++
		a.n.CapacitySat += cap
		if p != nil && !p.Disabled {
			a.fees = append(a.fees, p.FeeRateMilliMsat)
		}
	}
	for _, e := range g.Edges {
		add(e.Node1Pub, e.Capacity, e.Node1Policy)
		add(e.Node2Pub, e.Capacity, e.Node2Policy)
	}
	recent := c.now().Add(-14 * 24 * time.Hour).Unix()
	var list []ops.GraphNode
	for _, a := range nodes {
		if a.n.LastUpdate < recent || a.n.NumChannels == 0 {
			continue
		}
		if len(a.fees) > 0 {
			sort.Slice(a.fees, func(i, j int) bool { return a.fees[i] < a.fees[j] })
			a.n.MedianFeePPM = a.fees[len(a.fees)/2]
		}
		list = append(list, a.n)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CapacitySat > list[j].CapacitySat })
	if len(list) > 300 {
		list = list[:300]
	}
	if err := c.Store.SaveGraphNodes(date, list); err != nil {
		return err
	}
	return c.Store.SetMeta("last_graph", date)
}
