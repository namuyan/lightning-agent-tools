package executor

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/nodegrpc"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RebalanceSide is the live state of one channel of a rebalance.
type RebalanceSide struct {
	Known       bool
	Active      bool // connected and usable according to lnd
	Disabled    bool // either side's policy is disabled
	Critical    bool // health label
	LocalSat    int64
	CapacitySat int64
	FeePPM      int64
	Peer, Alias string
}

// ErrRebalanceFailed: lnd tried and gave up; nothing was paid. This is a
// normal outcome (no route with enough balance), not a fault of the node.
var ErrRebalanceFailed = errors.New("the payment failed, nothing was paid")

// ErrRebalanceInFlight: the result is not known yet. The payment may still
// succeed, so its worst-case cost stays reserved until collect sees the
// result.
var ErrRebalanceInFlight = errors.New("the payment is still in flight")

var errNotStarted = errors.New("payment not started")

// LndRebalancer pays ourselves in a circle through lnd's payment API: out
// through one channel, back in through another. lnd finds the route, splits
// and retries, and never pays more than the fee limit.
//
// Its macaroon can pay (rebalance.perms). lnd cannot restrict a macaroon to
// payments to ourselves, so this type only ever pays an invoice that it has
// just created itself, or sends a payment that cannot settle (probe.go).
type LndRebalancer struct {
	LN     lnrpc.LightningClient
	Router routerrpc.RouterClient
	// Timeout is how long lnd starts new attempts; Grace is how much longer
	// we wait for attempts already sent.
	Timeout, Grace time.Duration

	self string
}

// lnd may send some parts and then find no route for the rest within the fee
// limit. Our own node holds such an incomplete set for 2 minutes before it
// returns it, so the grace period must be longer than that.
const (
	rebalanceTimeout  = 2 * time.Minute
	rebalanceGrace    = 3 * time.Minute
	rebalanceMaxParts = 8
)

func (r *LndRebalancer) pubkey(ctx context.Context) (string, error) {
	if r.self == "" {
		gi, err := r.LN.GetInfo(ctx, &lnrpc.GetInfoRequest{})
		if err != nil {
			return "", err
		}
		r.self = gi.IdentityPubkey
	}
	return r.self, nil
}

// lastHop checks the pair of channels and returns the target's peer.
func (r *LndRebalancer) lastHop(ctx context.Context, from, to string) (string, error) {
	lc, err := r.LN.ListChannels(ctx, &lnrpc.ListChannelsRequest{})
	if err != nil {
		return "", err
	}
	peers, count := map[string]string{}, map[string]int{}
	for _, c := range lc.Channels {
		peers[strconv.FormatUint(c.ChanId, 10)] = c.RemotePubkey
		count[c.RemotePubkey]++
	}
	pf, pt := peers[from], peers[to]
	switch {
	case pf == "" || pt == "":
		return "", fmt.Errorf("channel %s or %s is not open", from, to)
	case pf == pt:
		return "", fmt.Errorf("both channels are with the same peer")
	case count[pt] > 1:
		return "", fmt.Errorf("there are %d channels with the target's peer: lnd cannot be told which one to come back through", count[pt])
	}
	return pt, nil
}

// Quote returns the fee in ppm of the cheapest known circular route.
func (r *LndRebalancer) Quote(ctx context.Context, from, to string, amt int64) (int64, error) {
	self, err := r.pubkey(ctx)
	if err != nil {
		return 0, err
	}
	hop, err := r.lastHop(ctx, from, to)
	if err != nil {
		return 0, err
	}
	return nodegrpc.QuoteRebalance(ctx, r.LN, self, from, to, hop, amt)
}

// Rebalance implements Rebalancer.
func (r *LndRebalancer) Rebalance(ctx context.Context, from, to string, amt, maxPPM int64,
	reserve func(hash string) error) (RebalanceResult, error) {

	var res RebalanceResult
	if amt <= 0 || maxPPM <= 0 {
		return res, fmt.Errorf("amount and fee limit must be positive")
	}
	fromID, err := strconv.ParseUint(from, 10, 64)
	if err != nil {
		return res, fmt.Errorf("bad chan_id %q", from)
	}
	self, err := r.pubkey(ctx)
	if err != nil {
		return res, err
	}
	peer, err := r.lastHop(ctx, from, to)
	if err != nil {
		return res, err
	}
	hop, err := hex.DecodeString(peer)
	if err != nil {
		return res, err
	}
	timeout, grace := r.Timeout, r.Grace
	if timeout == 0 {
		timeout = rebalanceTimeout
	}
	if grace == 0 {
		grace = rebalanceGrace
	}
	inv, err := r.LN.AddInvoice(ctx, &lnrpc.Invoice{Value: amt, Memo: "lnops rebalance",
		Expiry: int64((timeout + grace) / time.Second)})
	if err != nil {
		return res, fmt.Errorf("create invoice: %w", err)
	}
	res.Hash = hex.EncodeToString(inv.RHash)
	if err := reserve(res.Hash); err != nil {
		return res, fmt.Errorf("could not reserve the cost, not paying: %w", err)
	}

	// From here on the payment may be out: whatever happens to ctx, wait for
	// its final state (up to the grace period).
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout+grace)
	defer cancel()
	p, err := r.pay(pctx, &routerrpc.SendPaymentRequest{
		PaymentRequest: inv.PaymentRequest, TimeoutSeconds: int32(timeout / time.Second),
		FeeLimitMsat:    amt * maxPPM / 1000, // sat x ppm / 1e6 x 1000
		OutgoingChanIds: []uint64{fromID}, LastHopPubkey: hop,
		AllowSelfPayment: true, MaxParts: rebalanceMaxParts, NoInflightUpdates: true,
	}, inv.RHash)
	if errors.Is(err, errNotStarted) {
		return res, fmt.Errorf("%w: lnd refused it: %v", ErrRebalanceFailed, err)
	}
	if err != nil {
		return res, fmt.Errorf("%w (payment %s): %v", ErrRebalanceInFlight, res.Hash, err)
	}
	if p.Status == lnrpc.Payment_FAILED {
		return res, fmt.Errorf("%w: %s after %d attempts", ErrRebalanceFailed, p.FailureReason, len(p.Htlcs))
	}
	res.Parts = nodegrpc.RebalanceParts(p, self)
	return res, nil
}

// pay sends the payment and returns its final state. If the stream breaks,
// it asks lnd for the state again until ctx ends. A payment that lnd refused
// outright is reported as failed.
func (r *LndRebalancer) pay(ctx context.Context, req *routerrpc.SendPaymentRequest, hash []byte) (*lnrpc.Payment, error) {
	st, err := r.Router.SendPaymentV2(ctx, req)
	if err == nil {
		var p *lnrpc.Payment
		if p, err = finalPayment(st.Recv); err == nil {
			return p, nil
		}
	}
	first := err
	for ctx.Err() == nil {
		ts, err := r.Router.TrackPaymentV2(ctx, &routerrpc.TrackPaymentRequest{PaymentHash: hash, NoInflightUpdates: true})
		if err == nil {
			var p *lnrpc.Payment
			if p, err = finalPayment(ts.Recv); err == nil {
				return p, nil
			}
		}
		if status.Code(err) == codes.NotFound {
			// lnd has no such payment: it was refused before any attempt.
			return nil, fmt.Errorf("%w: %v", errNotStarted, first)
		}
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}
	return nil, first
}

func finalPayment(recv func() (*lnrpc.Payment, error)) (*lnrpc.Payment, error) {
	for {
		p, err := recv()
		if err != nil {
			return nil, err
		}
		if p.Status == lnrpc.Payment_SUCCEEDED || p.Status == lnrpc.Payment_FAILED {
			return p, nil
		}
	}
}

// rebalanceContext reads both channels live and gathers the figures for the
// guide limits.
func (e *Executor) rebalanceContext(ctx context.Context, p ops.Proposal, ec *EvalContext) error {
	from, to := strAct(p, "from_chan"), strAct(p, "to_chan")
	var err error
	if ec.Target, err = e.Node.CurrentPolicy(ctx, to); err != nil {
		return fmt.Errorf("read policy of to_chan: %w", err)
	}
	n, ok := e.Node.(RebalanceNode)
	if !ok {
		return nil // evalRebalance refuses: channel state unknown
	}
	if ec.From, err = n.RebalanceSide(ctx, from); err != nil {
		return fmt.Errorf("read from_chan: %w", err)
	}
	if ec.To, err = n.RebalanceSide(ctx, to); err != nil {
		return fmt.Errorf("read to_chan: %w", err)
	}
	if _, health, err := e.Store.LatestHealth(); err == nil {
		ec.From.Critical = health[from].Result.Label == ops.HealthCritical
		ec.To.Critical = health[to].Result.Label == ops.HealthCritical
		ec.Outflow30dSat = health[to].Metrics.Flow30dOutSat
	}
	ec.Rebalances, _ = e.Store.RebalanceRecord(to, ec.Now)
	ec.Probes, _ = e.Store.ProbeSummary(to, ec.Now, e.G.Limits.ProbeFreshMin)

	amt, ok1, _ := num(p.Action, "amount_sat")
	if !ok1 || amt <= 0 {
		return nil
	}
	if e.Rebalancer != nil {
		qctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		q, err := e.Rebalancer.Quote(qctx, from, to, amt)
		if err == nil {
			ec.QuotePPM, ec.Quoted = q, true
			return nil
		}
		e.logf("quote for %s: %v", p.ID, err)
	}
	// Fall back to the quote the candidate was made with.
	for _, ev := range p.Evidence {
		if q, ok, err := num(ev.Values, "quote_ppm"); ev.Source == "candidate" && ok && err == nil && q >= 0 {
			ec.QuotePPM, ec.Quoted = q, true
		}
	}
	return nil
}

func (ec EvalContext) rebalanceFigures(amt, maxPPM int64) ops.RebalanceFigures {
	f := ops.RebalanceFigures{AmountSat: amt, MaxPPM: maxPPM, QuotePPM: ec.QuotePPM, Quoted: ec.Quoted,
		SourceFeePPM: ec.From.FeePPM, TargetFeePPM: ec.Target.FeePPM,
		SourceLocalSat: ec.From.LocalSat, SourceCapacitySat: ec.From.CapacitySat, SourceAlias: ec.From.Alias,
		TargetLocalSat: ec.To.LocalSat, TargetCapacitySat: ec.To.CapacitySat, TargetAlias: ec.To.Alias,
		Outflow30dSat: ec.Outflow30dSat, Record: ec.Rebalances, Probes: ec.Probes}
	if !f.Quoted {
		f.QuotePPM = maxPPM // assume the worst
	}
	return f
}

// applyRebalance pays and records the actual cost at once, so that the next
// proposal already sees it in the budget.
func (e *Executor) applyRebalance(ctx context.Context, p ops.Proposal, ec EvalContext, fail func(string, error) string) string {
	from, to := strAct(p, "from_chan"), strAct(p, "to_chan")
	amt, _, _ := num(p.Action, "amount_sat")
	ppm, _, _ := num(p.Action, "max_fee_ppm")
	origin, maxCost := originOf(p), (amt*ppm+999_999)/1_000_000
	// Mark the start first: the collector may see the payment before the
	// rows below exist, and must not count it as the owner's.
	if origin == ops.OriginAgent {
		e.Store.MarkAgentRebalance(to, e.now().Unix())
	}
	res, err := e.Rebalancer.Rebalance(ctx, from, to, amt, ppm, func(hash string) error {
		return e.Store.ReserveRebalance(hash, to, amt, maxCost, e.now().Unix(), origin)
	})
	route := fmt.Sprintf("%s → %s、%d sat、上限 %d ppm（%d sat）", from, to, amt, ppm, maxCost)
	switch {
	case errors.Is(err, ErrRebalanceInFlight):
		// Not a fault to count towards HALT, but nothing may assume that it
		// did not happen: the reservation stays.
		e.ledger(p, "error", "rebalance still in flight; collect records the result", err.Error(), amt, 0)
		e.notify("warning", "リバランスの結果がまだ出ていません: "+p.ID,
			route+"\n支払いは途中です。結果が出たら自動で費用に記録します。それまで上限の額を予算から差し引いておきます。\n"+err.Error())
		return "error"
	case err != nil:
		if res.Hash != "" {
			if rerr := e.Store.ReleaseRebalance(res.Hash); rerr != nil {
				e.logf("release %s: %v", res.Hash, rerr)
			}
		}
		if !errors.Is(err, ErrRebalanceFailed) {
			return fail("rebalance not started", err)
		}
		e.ledger(p, "error", "rebalance failed, nothing paid", err.Error(), amt, 0)
		e.notify("info", "リバランスは通りませんでした: "+p.ID, route+"\n費用はかかっていません。\n"+err.Error())
		return "error"
	}
	var moved, cost int64
	stored := true
	for _, part := range res.Parts {
		moved, cost = moved+part.AmountSat, cost+part.CostSat
		if _, err := e.Store.RecordRebalance(part, origin); err != nil {
			stored = false
			e.logf("record %s: %v", part.Ref, err)
		}
	}
	if stored && len(res.Parts) > 0 {
		if err := e.Store.ReleaseRebalance(res.Hash); err != nil {
			e.logf("release %s: %v", res.Hash, err)
		}
	}
	quote := "no quote"
	if ec.Quoted {
		quote = fmt.Sprintf("quote %d ppm", ec.QuotePPM)
	}
	paid := cost * 1_000_000 / amt
	e.ledger(p, "executed", "rebalance settled", fmt.Sprintf("paid %d sat (%d ppm, %s, ceiling %d ppm) in %d parts, payment %s",
		cost, paid, quote, ppm, len(res.Parts), res.Hash), moved, cost)
	e.notify("info", "リバランス完了: "+p.ID, fmt.Sprintf("%s\n実費 %d sat（%d ppm）、%d 分割", route, cost, paid, len(res.Parts)))
	return "executed"
}

// RebalanceSide implements RebalanceNode.
func (n *LndNode) RebalanceSide(ctx context.Context, chanID string) (RebalanceSide, error) {
	id, err := strconv.ParseUint(chanID, 10, 64)
	if err != nil {
		return RebalanceSide{}, fmt.Errorf("bad chan_id %q", chanID)
	}
	lc, err := n.LN.ListChannels(ctx, &lnrpc.ListChannelsRequest{PeerAliasLookup: true})
	if err != nil {
		return RebalanceSide{}, err
	}
	for _, c := range lc.Channels {
		if c.ChanId != id {
			continue
		}
		cur, err := n.CurrentPolicy(ctx, chanID)
		if err != nil {
			return RebalanceSide{}, err
		}
		e, err := n.LN.GetChanInfo(ctx, &lnrpc.ChanInfoRequest{ChanId: id})
		if err != nil {
			return RebalanceSide{}, err
		}
		return RebalanceSide{Known: true, Active: c.Active,
			Disabled:    e.Node1Policy == nil || e.Node2Policy == nil || e.Node1Policy.Disabled || e.Node2Policy.Disabled,
			LocalSat:    c.LocalBalance,
			CapacitySat: c.Capacity, FeePPM: cur.FeePPM, Peer: c.RemotePubkey, Alias: c.PeerAlias}, nil
	}
	return RebalanceSide{}, fmt.Errorf("channel %s is not open", chanID)
}
