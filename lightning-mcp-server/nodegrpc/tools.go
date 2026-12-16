package nodegrpc

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Registrar is the subset of *mcp.Server used here.
type Registrar interface {
	AddTool(tool *mcp.Tool, handler mcp.ToolHandler)
}

// Tools exposes read-only node_* tools over a direct gRPC connection.
// They exist for verification only (AGENT.md §3.2): the agent normally works
// from ops.db.
type Tools struct {
	LN lnrpc.LightningClient
}

func obj(props map[string]any, req ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(req) > 0 {
		s["required"] = req
	}
	return s
}

// Register adds the node_* tools.
func (t *Tools) Register(r Registrar) []string {
	defs := []struct {
		tool *mcp.Tool
		h    mcp.ToolHandler
	}{
		{&mcp.Tool{Name: "node_get_info", Description: "Live node status (version, height, sync, peers). Verification only.",
			InputSchema: obj(map[string]any{})}, t.getInfo},
		{&mcp.Tool{Name: "node_fee_report", Description: "Live fee policy of all our channels. Verification only.",
			InputSchema: obj(map[string]any{})}, t.feeReport},
		{&mcp.Tool{Name: "node_get_chan_info", Description: "Live channel edge with both policies. Verification only.",
			InputSchema: obj(map[string]any{"chan_id": map[string]any{"type": "string"}}, "chan_id")}, t.chanInfo},
		{&mcp.Tool{Name: "node_closed_channels", Description: "Closed channels with close type and initiator.",
			InputSchema: obj(map[string]any{"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 100}})}, t.closed},
		{&mcp.Tool{Name: "node_forwarding_history", Description: "Recent forwarding events (max 7 days, 200 events).",
			InputSchema: obj(map[string]any{"days": map[string]any{"type": "integer", "minimum": 1, "maximum": 7}})}, t.forwards},
		{&mcp.Tool{Name: "node_pending_htlcs", Description: "Pending HTLCs per channel with blocks to expiry.",
			InputSchema: obj(map[string]any{})}, t.pendingHTLCs},
	}
	var names []string
	for _, d := range defs {
		r.AddTool(d.tool, d.h)
		names = append(names, d.tool.Name)
	}
	return names
}

func args(req *mcp.CallToolRequest) map[string]any {
	out := map[string]any{}
	if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
		_ = json.Unmarshal(req.Params.Arguments, &out)
	}
	if out == nil {
		out = map[string]any{}
	}
	return out
}

func ok(v any) (*mcp.CallToolResult, error) {
	b, _ := json.MarshalIndent(v, "", "  ")
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil
}

func fail(format string, a ...any) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, a...)}}, IsError: true}, nil
}

func untrusted(s string) map[string]any {
	if len(s) > 64 {
		s = s[:64]
	}
	return map[string]any{"value": s, "untrusted": true}
}

func (t *Tools) getInfo(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	gi, err := t.LN.GetInfo(ctx, &lnrpc.GetInfoRequest{})
	if err != nil {
		return fail("getinfo failed: %v", err)
	}
	return ok(map[string]any{
		"version": gi.Version, "block_height": gi.BlockHeight,
		"synced_to_chain": gi.SyncedToChain, "synced_to_graph": gi.SyncedToGraph,
		"num_peers": gi.NumPeers, "num_active_channels": gi.NumActiveChannels,
		"num_inactive_channels": gi.NumInactiveChannels, "num_pending_channels": gi.NumPendingChannels,
	})
}

func (t *Tools) feeReport(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	fr, err := t.LN.FeeReport(ctx, &lnrpc.FeeReportRequest{})
	if err != nil {
		return fail("feereport failed: %v", err)
	}
	var rows []map[string]any
	for _, c := range fr.ChannelFees {
		rows = append(rows, map[string]any{
			"chan_id": strconv.FormatUint(c.ChanId, 10), "fee_ppm": c.FeePerMil,
			"base_fee_msat": c.BaseFeeMsat, "inbound_fee_ppm": c.InboundFeePerMil,
			"inbound_base_fee_msat": c.InboundBaseFeeMsat,
		})
	}
	return ok(map[string]any{"channels": rows, "day_fee_sum_sat": fr.DayFeeSum,
		"week_fee_sum_sat": fr.WeekFeeSum, "month_fee_sum_sat": fr.MonthFeeSum})
}

// PolicyMap converts a routing policy to a plain map.
func PolicyMap(p *lnrpc.RoutingPolicy) map[string]any {
	if p == nil {
		return nil
	}
	return map[string]any{
		"fee_ppm": p.FeeRateMilliMsat, "base_fee_msat": p.FeeBaseMsat,
		"inbound_fee_ppm": p.InboundFeeRateMilliMsat, "inbound_base_fee_msat": p.InboundFeeBaseMsat,
		"min_htlc_msat": p.MinHtlc, "max_htlc_msat": p.MaxHtlcMsat,
		"time_lock_delta": p.TimeLockDelta, "disabled": p.Disabled, "last_update": p.LastUpdate,
	}
}

func (t *Tools) chanInfo(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	s, _ := args(req)["chan_id"].(string)
	id, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return fail("chan_id must be a decimal channel id")
	}
	e, err := t.LN.GetChanInfo(ctx, &lnrpc.ChanInfoRequest{ChanId: id})
	if err != nil {
		return fail("getchaninfo failed: %v", err)
	}
	return ok(map[string]any{"chan_id": s, "capacity_sat": e.Capacity, "node1_pub": e.Node1Pub,
		"node2_pub": e.Node2Pub, "node1_policy": PolicyMap(e.Node1Policy), "node2_policy": PolicyMap(e.Node2Policy)})
}

// InitiatorString maps an lnrpc initiator to local/remote/both/unknown.
func InitiatorString(i lnrpc.Initiator) string {
	switch i {
	case lnrpc.Initiator_INITIATOR_LOCAL:
		return "local"
	case lnrpc.Initiator_INITIATOR_REMOTE:
		return "remote"
	case lnrpc.Initiator_INITIATOR_BOTH:
		return "both"
	}
	return "unknown"
}

func (t *Tools) closed(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	limit := 20
	if v, okv := args(req)["limit"].(float64); okv && v >= 1 && v <= 100 {
		limit = int(v)
	}
	cc, err := t.LN.ClosedChannels(ctx, &lnrpc.ClosedChannelsRequest{})
	if err != nil {
		return fail("closedchannels failed: %v", err)
	}
	var rows []map[string]any
	for i := len(cc.Channels) - 1; i >= 0 && len(rows) < limit; i-- {
		c := cc.Channels[i]
		rows = append(rows, map[string]any{
			"chan_id": strconv.FormatUint(c.ChanId, 10), "peer_pubkey": c.RemotePubkey,
			"capacity_sat": c.Capacity, "close_height": c.CloseHeight, "close_type": c.CloseType.String(),
			"open_initiator": InitiatorString(c.OpenInitiator), "close_initiator": InitiatorString(c.CloseInitiator),
		})
	}
	return ok(map[string]any{"closed": rows})
}

func (t *Tools) forwards(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	days := 1
	if v, okv := args(req)["days"].(float64); okv && v >= 1 && v <= 7 {
		days = int(v)
	}
	now := time.Now()
	fh, err := t.LN.ForwardingHistory(ctx, &lnrpc.ForwardingHistoryRequest{
		StartTime: uint64(now.Add(-time.Duration(days) * 24 * time.Hour).Unix()),
		EndTime:   uint64(now.Unix()), NumMaxEvents: 200, PeerAliasLookup: true,
	})
	if err != nil {
		return fail("forwardinghistory failed: %v", err)
	}
	var rows []map[string]any
	for _, f := range fh.ForwardingEvents {
		rows = append(rows, map[string]any{
			"time":    time.Unix(0, int64(f.TimestampNs)).UTC().Format(time.RFC3339),
			"chan_in": strconv.FormatUint(f.ChanIdIn, 10), "chan_out": strconv.FormatUint(f.ChanIdOut, 10),
			"amt_out_sat": f.AmtOut, "fee_msat": f.FeeMsat,
			"peer_in": untrusted(f.PeerAliasIn), "peer_out": untrusted(f.PeerAliasOut),
		})
	}
	return ok(map[string]any{"events": rows, "count": len(rows), "capped_at": 200})
}

func (t *Tools) pendingHTLCs(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	gi, err := t.LN.GetInfo(ctx, &lnrpc.GetInfoRequest{})
	if err != nil {
		return fail("getinfo failed: %v", err)
	}
	lc, err := t.LN.ListChannels(ctx, &lnrpc.ListChannelsRequest{})
	if err != nil {
		return fail("listchannels failed: %v", err)
	}
	var rows []map[string]any
	for _, c := range lc.Channels {
		for _, h := range c.PendingHtlcs {
			rows = append(rows, map[string]any{
				"chan_id": strconv.FormatUint(c.ChanId, 10), "incoming": h.Incoming,
				"amount_sat": h.Amount, "hash_lock": hex.EncodeToString(h.HashLock),
				"expiration_height": h.ExpirationHeight,
				"blocks_to_expiry":  int64(h.ExpirationHeight) - int64(gi.BlockHeight),
			})
		}
	}
	return ok(map[string]any{"block_height": gi.BlockHeight, "pending_htlcs": rows, "count": len(rows)})
}
