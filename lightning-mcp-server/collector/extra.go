package collector

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"strconv"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/nodegrpc"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
			f.Reason = linkFailReason(lf)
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

// linkFailReason is lnd's failure detail, or, when it gives none, the failure
// code sent back to the sender (for example FEE_INSUFFICIENT right after we
// raised a fee).
func linkFailReason(lf *routerrpc.LinkFailEvent) string {
	if lf.FailureDetail == routerrpc.FailureDetail_NO_DETAIL && lf.WireFailure != lnrpc.Failure_RESERVED {
		return lf.WireFailure.String()
	}
	return lf.FailureDetail.String()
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
	c.settleInflight(ctx)
	offset, _ := strconv.ParseUint(c.Store.GetMeta("payments_index"), 10, 64)
	for page := 0; page < 100; page++ {
		resp, err := c.LN.ListPayments(ctx, &lnrpc.ListPaymentsRequest{
			IndexOffset: offset, MaxPayments: 500,
		})
		if err != nil {
			return err
		}
		for _, p := range resp.Payments {
			if err := c.recordRebalance(p, ""); err != nil {
				return err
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

// recordRebalance stores the cost of a payment that came back to us. origin
// "" means: work out who started it.
func (c *Collector) recordRebalance(p *lnrpc.Payment, origin string) error {
	for _, part := range nodegrpc.RebalanceParts(p, c.ourPubkey) {
		o := origin
		if o == "" {
			// A rebalance into the target right after lnops executed one is
			// the agent's; anything else was run by the owner.
			o = ops.OriginOwner
			if c.Store.AgentStartedRebalance(part.To, part.TS) {
				o = ops.OriginAgent
			}
		}
		stored, err := c.Store.RecordRebalance(part, o)
		if err != nil {
			return err
		}
		if stored == ops.OriginOwner {
			if _, err := c.Store.VoidForOwnerAction([]string{part.From, part.To}, part.TS, "rebalance:"+p.PaymentHash); err != nil {
				return err
			}
		}
	}
	return nil
}

// settleInflight looks up rebalances whose result the executor did not see
// (the payment outlived its wait, or the process died) and replaces the
// reserved worst-case cost with the actual one.
func (c *Collector) settleInflight(ctx context.Context) {
	open, err := c.Store.InflightRebalances()
	if err != nil {
		c.logf("rebalances in flight: %v", err)
		return
	}
	if c.Router == nil {
		return
	}
	for _, r := range open {
		result := ""
		p, err := c.lookupPayment(ctx, r.Hash)
		switch {
		case status.Code(err) == codes.NotFound:
			// lnd never got the payment (we died in between). Leave a fresh
			// reservation alone: the executor may be about to pay.
			if c.now().Unix()-r.TS < 3600 {
				continue
			}
		case err != nil:
			c.logf("rebalance %s: %v", r.Hash, err)
			continue
		case p.Status == lnrpc.Payment_SUCCEEDED:
			if err := c.recordRebalance(p, r.Origin); err != nil {
				c.logf("rebalance %s: %v", r.Hash, err)
				continue
			}
			result = "結果待ちだったリバランスが成功しました。実費を記録しました。"
		case p.Status != lnrpc.Payment_FAILED:
			continue // still in flight
		default:
			result = "結果待ちだったリバランスは失敗で終わりました。費用はかかっていません。"
		}
		if err := c.Store.ReleaseRebalance(r.Hash); err != nil {
			c.logf("rebalance %s: %v", r.Hash, err)
			continue
		}
		c.logf("rebalance %s: reservation released (%s)", r.Hash, result)
		if result != "" && c.Queue != nil {
			c.alert("rebalance:"+r.Hash, "rebalance_result", "", result+"\npayment: "+r.Hash, nil)
		}
	}
}

func (c *Collector) lookupPayment(ctx context.Context, hash string) (*lnrpc.Payment, error) {
	h, err := hex.DecodeString(hash)
	if err != nil {
		return nil, err
	}
	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// The first message is the current state.
	st, err := c.Router.TrackPaymentV2(tctx, &routerrpc.TrackPaymentRequest{PaymentHash: h})
	if err != nil {
		return nil, err
	}
	return st.Recv()
}

// quoter prices circular rebalances with lnd's route finding (readonly).
func (c *Collector) quoter(ctx context.Context) ops.RebalanceQuoter {
	if c.ourPubkey == "" {
		gi, err := c.LN.GetInfo(ctx, &lnrpc.GetInfoRequest{})
		if err != nil {
			// No quote, no rebalance candidates today.
			c.logf("rebalance quotes: %v", err)
			return func(_, _ ops.ChannelMetrics, _ int64) (int64, bool) { return 0, false }
		}
		c.ourPubkey = gi.IdentityPubkey
	}
	return func(from, to ops.ChannelMetrics, amt int64) (int64, bool) {
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		ppm, err := nodegrpc.QuoteRebalance(qctx, c.LN, c.ourPubkey, from.ChanID, to.ChanID, to.PeerPubkey, amt)
		if err != nil {
			c.logf("rebalance quote %s -> %s, %d sat: %v", from.ChanID, to.ChanID, amt, err)
			return 0, false
		}
		return ppm, true
	}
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
