package executor

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightningnetwork/lnd/lnrpc"
)

// LndNode implements Node with a restricted macaroon that allows only
// GetInfo, GetChanInfo and UpdateChannelPolicy.
type LndNode struct {
	LN lnrpc.LightningClient

	once   sync.Once
	pubkey string
	err    error
}

func (n *LndNode) ourPubkey(ctx context.Context) (string, error) {
	n.once.Do(func() {
		gi, err := n.LN.GetInfo(ctx, &lnrpc.GetInfoRequest{})
		if err != nil {
			n.err = err
			return
		}
		n.pubkey = gi.IdentityPubkey
	})
	return n.pubkey, n.err
}

// CurrentPolicy reads our side of the channel from the graph.
func (n *LndNode) CurrentPolicy(ctx context.Context, chanID string) (CurrentPolicy, error) {
	id, err := strconv.ParseUint(chanID, 10, 64)
	if err != nil {
		return CurrentPolicy{}, fmt.Errorf("bad chan_id %q", chanID)
	}
	me, err := n.ourPubkey(ctx)
	if err != nil {
		return CurrentPolicy{}, err
	}
	e, err := n.LN.GetChanInfo(ctx, &lnrpc.ChanInfoRequest{ChanId: id})
	if err != nil {
		return CurrentPolicy{}, err
	}
	pol := e.Node1Policy
	if e.Node2Pub == me {
		pol = e.Node2Policy
	} else if e.Node1Pub != me {
		return CurrentPolicy{}, fmt.Errorf("channel %s is not ours", chanID)
	}
	if pol == nil {
		return CurrentPolicy{}, fmt.Errorf("our policy for %s is not in the graph yet", chanID)
	}
	return CurrentPolicy{
		Known:              true,
		ChannelPoint:       e.ChanPoint,
		CapacitySat:        e.Capacity,
		FeePPM:             pol.FeeRateMilliMsat,
		BaseFeeMsat:        pol.FeeBaseMsat,
		InboundFeePPM:      int64(pol.InboundFeeRateMilliMsat),
		InboundBaseFeeMsat: int64(pol.InboundFeeBaseMsat),
		MaxHTLCMsat:        int64(pol.MaxHtlcMsat),
		TimeLockDelta:      int64(pol.TimeLockDelta),
	}, nil
}

func chanPoint(s string) (*lnrpc.ChannelPoint, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return nil, fmt.Errorf("bad channel point %q", s)
	}
	idx, err := strconv.ParseUint(parts[1], 10, 32)
	if err != nil {
		return nil, fmt.Errorf("bad channel point %q", s)
	}
	return &lnrpc.ChannelPoint{
		FundingTxid: &lnrpc.ChannelPoint_FundingTxidStr{FundingTxidStr: parts[0]},
		OutputIndex: uint32(idx),
	}, nil
}

func actionInt(p ops.Proposal, k string, def int64) int64 {
	if v, ok := p.Action[k].(float64); ok {
		return int64(math.Round(v))
	}
	if v, ok := p.Action[k].(int64); ok {
		return v
	}
	return def
}

// ApplyPolicy sends UpdateChannelPolicy for one channel. Every field is set
// explicitly from the current policy so that only the proposed value
// changes.
func (n *LndNode) ApplyPolicy(ctx context.Context, cur CurrentPolicy, p ops.Proposal) error {
	cp, err := chanPoint(cur.ChannelPoint)
	if err != nil {
		return err
	}
	fee := actionInt(p, "fee_ppm", cur.FeePPM)
	base := actionInt(p, "base_fee_msat", cur.BaseFeeMsat)
	inbound := actionInt(p, "inbound_fee_ppm", cur.InboundFeePPM)
	maxHTLC := actionInt(p, "max_htlc_msat", cur.MaxHTLCMsat)
	if fee < 0 || base < 0 || maxHTLC < 0 || cur.TimeLockDelta <= 0 {
		return fmt.Errorf("refusing to send invalid policy values")
	}
	req := &lnrpc.PolicyUpdateRequest{
		Scope:         &lnrpc.PolicyUpdateRequest_ChanPoint{ChanPoint: cp},
		BaseFeeMsat:   base,
		FeeRatePpm:    uint32(fee),
		TimeLockDelta: uint32(cur.TimeLockDelta),
		MaxHtlcMsat:   uint64(maxHTLC),
		InboundFee: &lnrpc.InboundFee{
			BaseFeeMsat: int32(cur.InboundBaseFeeMsat),
			FeeRatePpm:  int32(inbound),
		},
	}
	resp, err := n.LN.UpdateChannelPolicy(ctx, req)
	if err != nil {
		return err
	}
	if len(resp.FailedUpdates) > 0 {
		f := resp.FailedUpdates[0]
		return fmt.Errorf("update failed: %s %s", f.Reason.String(), f.UpdateError)
	}
	return nil
}
