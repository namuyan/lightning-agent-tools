package executor

import (
	"context"
	"encoding/hex"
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
		Disabled:           pol.Disabled,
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

// txidString renders lnd's little-endian txid bytes as the usual hex string.
func txidString(b []byte) string {
	r := make([]byte, len(b))
	for i := range b {
		r[len(b)-1-i] = b[i]
	}
	return hex.EncodeToString(r)
}

func (n *LndNode) ensureConnected(ctx context.Context, pubkey string) error {
	peers, err := n.LN.ListPeers(ctx, &lnrpc.ListPeersRequest{})
	if err != nil {
		return err
	}
	for _, p := range peers.Peers {
		if p.PubKey == pubkey {
			return nil
		}
	}
	info, err := n.LN.GetNodeInfo(ctx, &lnrpc.NodeInfoRequest{PubKey: pubkey})
	if err != nil {
		return fmt.Errorf("node %s not in graph: %w", pubkey, err)
	}
	var lastErr error = fmt.Errorf("node has no address")
	for _, a := range info.GetNode().GetAddresses() {
		_, lastErr = n.LN.ConnectPeer(ctx, &lnrpc.ConnectPeerRequest{
			Addr: &lnrpc.LightningAddress{Pubkey: pubkey, Host: a.Addr}, Timeout: 30,
		})
		if lastErr == nil || strings.Contains(lastErr.Error(), "already connected") {
			return nil
		}
	}
	return fmt.Errorf("could not connect to %s: %w", pubkey, lastErr)
}

// OpenChannel implements ChannelOps. It returns the funding txid and the
// on-chain fee from the wallet (0 if not found yet).
func (n *LndNode) OpenChannel(ctx context.Context, pubkey string, amt, satPerVB int64) (string, int64, error) {
	pk, err := hex.DecodeString(pubkey)
	if err != nil || len(pk) != 33 {
		return "", 0, fmt.Errorf("bad pubkey")
	}
	if err := n.ensureConnected(ctx, pubkey); err != nil {
		return "", 0, err
	}
	cp, err := n.LN.OpenChannelSync(ctx, &lnrpc.OpenChannelRequest{
		NodePubkey: pk, LocalFundingAmount: amt, SatPerVbyte: uint64(satPerVB), Private: false,
	})
	if err != nil {
		return "", 0, err
	}
	txid := cp.GetFundingTxidStr()
	if txid == "" {
		txid = txidString(cp.GetFundingTxidBytes())
	}
	var fee int64
	if txs, err := n.LN.GetTransactions(ctx, &lnrpc.GetTransactionsRequest{StartHeight: 0, EndHeight: -1}); err == nil {
		for _, t := range txs.Transactions {
			if t.TxHash == txid {
				fee = t.TotalFees
			}
		}
	}
	return txid, fee, nil
}

// CloseChannel implements ChannelOps (cooperative only; never forced). It
// returns once the closing transaction is broadcast.
func (n *LndNode) CloseChannel(ctx context.Context, channelPoint string, satPerVB int64) (string, error) {
	cp, err := chanPoint(channelPoint)
	if err != nil {
		return "", err
	}
	stream, err := n.LN.CloseChannel(ctx, &lnrpc.CloseChannelRequest{
		ChannelPoint: cp, Force: false, SatPerVbyte: uint64(satPerVB),
	})
	if err != nil {
		return "", err
	}
	for {
		upd, err := stream.Recv()
		if err != nil {
			return "", err
		}
		switch u := upd.Update.(type) {
		case *lnrpc.CloseStatusUpdate_ClosePending:
			return txidString(u.ClosePending.Txid), nil
		case *lnrpc.CloseStatusUpdate_ChanClose:
			return txidString(u.ChanClose.ClosingTxid), nil
		}
	}
}
