package nodegrpc

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightningnetwork/lnd/lnrpc"
	"google.golang.org/protobuf/encoding/protowire"
)

// queryRoutesOutgoingChanIDs is the field number of
// QueryRoutesRequest.outgoing_chan_ids in lnd >= 0.21. The lnrpc version in
// go.mod only knows the older outgoing_chan_id (14), which newer lnd ignores
// without an error, so the new field is added by hand (see QuoteRebalance).
const queryRoutesOutgoingChanIDs = 20

// ErrNoRoute: lnd answered, and knows no route.
var ErrNoRoute = errors.New("no circular route")

// QuoteRebalance asks lnd for the cheapest known circular route that leaves
// through channel from and comes back through channel to (whose peer is
// lastHop), and returns its fee in ppm of amtSat, rounded up. Nothing is
// sent. The route is known from the graph and from past payments; whether it
// has enough balance shows only when paying.
func QuoteRebalance(ctx context.Context, ln lnrpc.LightningClient, self, from, to, lastHop string, amtSat int64) (int64, error) {
	fromID, err := strconv.ParseUint(from, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("bad chan_id %q", from)
	}
	hop, err := hex.DecodeString(lastHop)
	if err != nil || len(hop) != 33 {
		return 0, fmt.Errorf("bad last hop pubkey")
	}
	if amtSat <= 0 {
		return 0, fmt.Errorf("amount must be positive")
	}
	req := &lnrpc.QueryRoutesRequest{
		PubKey: self, AmtMsat: amtSat * 1000, UseMissionControl: true,
		OutgoingChanId: fromID, LastHopPubkey: hop,
		FeeLimit: &lnrpc.FeeLimit{Limit: &lnrpc.FeeLimit_FixedMsat{FixedMsat: amtSat * 1000}},
	}
	var ids, field []byte
	ids = protowire.AppendVarint(ids, fromID)
	field = protowire.AppendTag(field, queryRoutesOutgoingChanIDs, protowire.BytesType)
	field = protowire.AppendBytes(field, ids)
	req.ProtoReflect().SetUnknown(field)

	resp, err := ln.QueryRoutes(ctx, req)
	if err != nil {
		// lnd has no status code for this; the texts are those of its
		// noRouteError (routing/payment_session.go).
		if m := err.Error(); strings.Contains(m, "unable to find a path to destination") ||
			strings.Contains(m, "insufficient local balance") {
			return 0, fmt.Errorf("%w: %v", ErrNoRoute, err)
		}
		return 0, err
	}
	if len(resp.Routes) == 0 || len(resp.Routes[0].Hops) < 2 {
		return 0, ErrNoRoute
	}
	r := resp.Routes[0]
	// Never trust a quote for another path: check both ends.
	if first := strconv.FormatUint(r.Hops[0].ChanId, 10); first != from {
		return 0, fmt.Errorf("lnd returned a route through channel %s instead of %s", first, from)
	}
	if last := strconv.FormatUint(r.Hops[len(r.Hops)-1].ChanId, 10); last != to {
		return 0, fmt.Errorf("lnd returned a route back through channel %s instead of %s", last, to)
	}
	return (r.TotalFeesMsat*1000 + amtSat - 1) / amtSat, nil
}

// RebalanceParts returns the settled parts of a payment that came back to
// ourselves (empty for a normal payment).
func RebalanceParts(p *lnrpc.Payment, self string) []ops.RebalancePart {
	if p == nil || p.Status != lnrpc.Payment_SUCCEEDED {
		return nil
	}
	var out []ops.RebalancePart
	for _, h := range p.Htlcs {
		if h.Status != lnrpc.HTLCAttempt_SUCCEEDED || h.Route == nil || len(h.Route.Hops) < 2 {
			continue
		}
		first, last := h.Route.Hops[0], h.Route.Hops[len(h.Route.Hops)-1]
		if last.PubKey != self {
			continue // a normal payment, not a rebalance
		}
		out = append(out, ops.RebalancePart{
			Ref: fmt.Sprintf("rebalance:%s:%d", p.PaymentHash, h.AttemptId),
			TS:  h.ResolveTimeNs / 1e9,
			// The rebalanced channel is the one the payment came back in on.
			From:      strconv.FormatUint(first.ChanId, 10),
			To:        strconv.FormatUint(last.ChanId, 10),
			AmountSat: h.Route.TotalAmtMsat/1000 - h.Route.TotalFeesMsat/1000,
			CostSat:   (h.Route.TotalFeesMsat + 999) / 1000,
		})
	}
	return out
}
