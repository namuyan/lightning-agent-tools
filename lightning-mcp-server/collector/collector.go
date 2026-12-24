// Package collector implements the `collect` mode (PROJECT.md §4.2): it
// polls lnd with readonly.macaroon, writes ops.db, computes daily health
// scores and fee candidates, and raises alerts.
package collector

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
)

// Collector polls lnd and writes ops.db.
type Collector struct {
	LN     lnrpc.LightningClient
	Wallet walletrpc.WalletKitClient // optional (fee estimates)
	Router routerrpc.RouterClient    // optional (failed HTLC stream)
	Store  *ops.Store
	Queue  *ops.Queue

	Limits ops.Limits
	Health ops.HealthThresholds

	// DeriveHour is the local hour after which the daily derivation runs.
	DeriveHour int
	// MaintenanceFile marks planned downtime (excluded from uptime and
	// node_down alerts) while it exists.
	MaintenanceFile string
	// AlertCmd is executed (no shell) with the alert file path appended.
	AlertCmd string
	// NodeDownAfter is how many consecutive failed polls raise node_down.
	NodeDownAfter int

	Now  func() time.Time
	Logf func(format string, a ...any)

	failedPolls int
	ourPubkey   string
}

func (c *Collector) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Collector) logf(format string, a ...any) {
	if c.Logf != nil {
		c.Logf(format, a...)
	}
}

func (c *Collector) planned() bool {
	if c.MaintenanceFile == "" {
		return false
	}
	_, err := os.Stat(c.MaintenanceFile)
	return err == nil
}

// Jobs lists the job names accepted by RunJob.
var Jobs = []string{"node", "channels", "htlcs", "policies", "disabled", "closed", "forwards", "fees", "payments", "graph", "derive", "agent"}

// RunJob runs one job by name.
func (c *Collector) RunJob(ctx context.Context, name string, force bool) error {
	switch name {
	case "node":
		return c.Node(ctx)
	case "channels":
		return c.Channels(ctx)
	case "htlcs":
		return c.HTLCs(ctx)
	case "policies":
		return c.Policies(ctx)
	case "disabled":
		return c.Disabled(ctx)
	case "closed":
		return c.Closed(ctx)
	case "forwards":
		return c.Forwards(ctx)
	case "fees":
		return c.Fees(ctx)
	case "payments":
		return c.RebalanceCosts(ctx)
	case "graph":
		if force {
			_ = c.Store.SetMeta("last_graph", "")
		}
		return c.Graph(ctx)
	case "derive":
		return c.Derive(ctx, force)
	case "agent":
		c.AgentCheck()
		return nil
	}
	return fmt.Errorf("unknown job %q (want one of %s)", name, strings.Join(Jobs, ", "))
}

// Run polls on fixed intervals until ctx is cancelled.
func (c *Collector) Run(ctx context.Context) error {
	type sched struct {
		name  string
		every time.Duration
		next  time.Time
	}
	start := c.now()
	jobs := []*sched{
		{"node", time.Minute, start},
		{"htlcs", 5 * time.Minute, start},
		{"channels", 15 * time.Minute, start},
		{"forwards", 15 * time.Minute, start},
		{"policies", time.Hour, start},
		{"disabled", 10 * time.Minute, start},
		{"closed", time.Hour, start},
		{"fees", time.Hour, start},
		{"payments", 15 * time.Minute, start},
		{"graph", time.Hour, start.Add(time.Minute)},
		{"derive", 10 * time.Minute, start.Add(3 * time.Minute)},
		{"agent", 30 * time.Minute, start.Add(5 * time.Minute)},
	}
	go c.StreamFailedHTLCs(ctx)
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		now := c.now()
		for _, j := range jobs {
			if now.Before(j.next) {
				continue
			}
			j.next = now.Add(j.every)
			jctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			if err := c.RunJob(jctx, j.name, false); err != nil {
				c.logf("job %s: %v", j.name, err)
			}
			cancel()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

func cid(v uint64) string { return strconv.FormatUint(v, 10) }

// Node records node liveness and raises node_down / node_unsynced.
func (c *Collector) Node(ctx context.Context) error {
	ts := c.now().Unix()
	planned := c.planned()
	gi, err := c.LN.GetInfo(ctx, &lnrpc.GetInfoRequest{})
	if err != nil {
		c.failedPolls++
		_ = c.Store.InsertNodeUptime(ts, false, false, false, 0, 0, "", planned)
		limit := c.NodeDownAfter
		if limit <= 0 {
			limit = 3
		}
		if c.failedPolls >= limit && !planned {
			c.alert("node_down", "node_down", "", fmt.Sprintf("lnd did not answer getinfo %d times in a row: %v", c.failedPolls, err), nil)
		}
		return err
	}
	c.failedPolls = 0
	c.ourPubkey = gi.IdentityPubkey
	_ = c.Store.SetMeta("our_pubkey", gi.IdentityPubkey)
	if err := c.Store.InsertNodeUptime(ts, true, gi.SyncedToChain, gi.SyncedToGraph,
		int64(gi.BlockHeight), int64(gi.NumPeers), gi.Version, planned); err != nil {
		return err
	}
	if !gi.SyncedToChain && !planned {
		// Only alert if unsynced for 10 minutes.
		var n int
		_ = c.Store.DB.QueryRow(`SELECT COUNT(*) FROM node_uptime WHERE ts >= ? AND online=1 AND synced_chain=0`,
			ts-600).Scan(&n)
		if n >= 10 {
			c.alert("node_unsynced", "node_unsynced", "", "lnd has not been synced to chain for 10 minutes", nil)
		}
	}
	return nil
}

// Channels records channel balances and peer liveness.
func (c *Collector) Channels(ctx context.Context) error {
	ts := c.now().Unix()
	lc, err := c.LN.ListChannels(ctx, &lnrpc.ListChannelsRequest{PeerAliasLookup: true})
	if err != nil {
		return err
	}
	lp, err := c.LN.ListPeers(ctx, &lnrpc.ListPeersRequest{})
	if err != nil {
		return err
	}
	connected := map[string]bool{}
	for _, p := range lp.Peers {
		connected[p.PubKey] = true
	}
	var rows []ops.ChannelState
	online := map[string]bool{}
	for _, ch := range lc.Channels {
		rows = append(rows, ops.ChannelState{
			TS: ts, ChanID: cid(ch.ChanId), ChannelPoint: ch.ChannelPoint,
			PeerPubkey: ch.RemotePubkey, PeerAlias: ch.PeerAlias,
			CapacitySat: ch.Capacity, LocalSat: ch.LocalBalance, RemoteSat: ch.RemoteBalance,
			Active: ch.Active, Private: ch.Private,
		})
		online[ch.RemotePubkey] = connected[ch.RemotePubkey]
	}
	if err := c.Store.InsertChannelSnapshots(rows); err != nil {
		return err
	}
	return c.Store.InsertPeerUptime(ts, online)
}

// HTLCs tracks pending HTLCs and alerts on stuck or soon-expiring ones.
func (c *Collector) HTLCs(ctx context.Context) error {
	ts := c.now().Unix()
	gi, err := c.LN.GetInfo(ctx, &lnrpc.GetInfoRequest{})
	if err != nil {
		return err
	}
	lc, err := c.LN.ListChannels(ctx, &lnrpc.ListChannelsRequest{})
	if err != nil {
		return err
	}
	var rows []ops.HTLCRow
	for _, ch := range lc.Channels {
		for _, h := range ch.PendingHtlcs {
			rows = append(rows, ops.HTLCRow{ChanID: cid(ch.ChanId), HashLock: hex.EncodeToString(h.HashLock),
				Incoming: h.Incoming, AmountSat: h.Amount, ExpirationHeight: int64(h.ExpirationHeight)})
		}
	}
	if err := c.Store.UpsertHTLCs(ts, rows); err != nil {
		return err
	}
	for _, h := range rows {
		left := h.ExpirationHeight - int64(gi.BlockHeight)
		var first int64
		_ = c.Store.DB.QueryRow(`SELECT first_seen FROM htlc_seen WHERE chan_id=? AND hash_lock=? AND incoming=?`,
			h.ChanID, h.HashLock, map[bool]int{true: 1, false: 0}[h.Incoming]).Scan(&first)
		if left < int64(c.Health.CriticalExpiryBlks) || (first > 0 && ts-first >= 3600) {
			key := h.HashLock
			if len(key) > 16 {
				key = key[:16]
			}
			c.alert("htlc:"+h.ChanID+":"+key, "stuck_htlc", h.ChanID,
				fmt.Sprintf("pending HTLC of %d sat on channel %s: %d blocks to expiry, pending for %d min",
					h.AmountSat, h.ChanID, left, (ts-first)/60),
				map[string]any{"amount_sat": h.AmountSat, "blocks_to_expiry": left})
		}
	}
	return nil
}

// Policies records our and the peer's routing policy for every channel.
func (c *Collector) Policies(ctx context.Context) error {
	ts := c.now().Unix()
	if c.ourPubkey == "" {
		gi, err := c.LN.GetInfo(ctx, &lnrpc.GetInfoRequest{})
		if err != nil {
			return err
		}
		c.ourPubkey = gi.IdentityPubkey
	}
	lc, err := c.LN.ListChannels(ctx, &lnrpc.ListChannelsRequest{})
	if err != nil {
		return err
	}
	var rows []ops.PolicyRow
	for _, ch := range lc.Channels {
		e, err := c.LN.GetChanInfo(ctx, &lnrpc.ChanInfoRequest{ChanId: ch.ChanId})
		if err != nil {
			c.logf("getchaninfo %d: %v", ch.ChanId, err)
			continue
		}
		local, remote := e.Node1Policy, e.Node2Policy
		if e.Node2Pub == c.ourPubkey {
			local, remote = e.Node2Policy, e.Node1Policy
		}
		for side, p := range map[string]*lnrpc.RoutingPolicy{"local": local, "remote": remote} {
			if p == nil {
				continue
			}
			rows = append(rows, ops.PolicyRow{ChanID: cid(ch.ChanId), Side: side, Policy: ops.Policy{
				FeePPM: p.FeeRateMilliMsat, BaseFeeMsat: p.FeeBaseMsat,
				InboundFeePPM: int64(p.InboundFeeRateMilliMsat), InboundBaseFeeMsat: int64(p.InboundFeeBaseMsat),
				MinHTLCMsat: p.MinHtlc, MaxHTLCMsat: int64(p.MaxHtlcMsat),
				TimeLockDelta: int64(p.TimeLockDelta), Disabled: p.Disabled, LastUpdate: int64(p.LastUpdate),
			}})
		}
	}
	// Compare our side with the last snapshot before storing the new one.
	type change struct {
		chanID, what string
		from         int64
	}
	var changes []change
	for _, r := range rows {
		if r.Side != "local" {
			continue
		}
		prev, ok := c.Store.LatestPolicy(r.ChanID, "local")
		if !ok {
			continue
		}
		if d := policyDiff(prev, r.Policy); d != "" {
			changes = append(changes, change{r.ChanID, d, prev.TS})
		}
	}
	if err := c.Store.InsertPolicies(ts, rows); err != nil {
		return err
	}
	// A change that lnops did not make (no executed fee change, charge-lnd
	// run or experiment in the ledger since the last snapshot) was made by
	// the owner or another tool (lncli, LNDg, Alby Hub, a forgotten cron
	// job). It voids the agent's predictions on that channel and is
	// reported once, so that a second fee manager does not go unnoticed.
	for _, ch := range changes {
		if c.Store.PolicyChangeExplained(ch.chanID, ch.from-600, ts) {
			continue
		}
		n, err := c.Store.VoidForOwnerAction([]string{ch.chanID}, ts, "fee changed outside lnops")
		if err != nil {
			c.logf("void predictions for %s: %v", ch.chanID, err)
		}
		c.alert(fmt.Sprintf("feechange:%s:%d", ch.chanID, ts), "fee_changed_outside", ch.chanID,
			fmt.Sprintf("Our policy changed outside lnops: %s. Made by hand or by another tool (lncli, LNDg, Alby Hub, cron)? Predictions voided: %d.", ch.what, n), nil)
	}
	return nil
}

// policyDiff describes the fee fields that differ between two snapshots of
// our policy ("" when none do).
func policyDiff(a, b ops.Policy) string {
	var d []string
	add := func(name string, x, y int64) {
		if x != y {
			d = append(d, fmt.Sprintf("%s %d -> %d", name, x, y))
		}
	}
	add("fee_ppm", a.FeePPM, b.FeePPM)
	add("base_fee_msat", a.BaseFeeMsat, b.BaseFeeMsat)
	add("inbound_fee_ppm", a.InboundFeePPM, b.InboundFeePPM)
	add("inbound_base_fee_msat", a.InboundBaseFeeMsat, b.InboundBaseFeeMsat)
	return strings.Join(d, ", ")
}

// Closed records closed channels and alerts on closes started by the peer.
func (c *Collector) Closed(ctx context.Context) error {
	ts := c.now().Unix()
	cc, err := c.LN.ClosedChannels(ctx, &lnrpc.ClosedChannelsRequest{})
	if err != nil {
		return err
	}
	// On the very first run, record history without alerting.
	firstRun := c.Store.GetMeta("closed_seeded") == ""
	for _, ch := range cc.Channels {
		row := ops.ClosedChannel{
			ChanID: cid(ch.ChanId), PeerPubkey: ch.RemotePubkey, CapacitySat: ch.Capacity,
			CloseHeight: int64(ch.CloseHeight), CloseType: ch.CloseType.String(),
			OpenInitiator: initiator(ch.OpenInitiator), CloseInitiator: initiator(ch.CloseInitiator),
			FirstSeen: ts,
		}
		isNew, err := c.Store.UpsertClosed(row)
		if err != nil {
			return err
		}
		if isNew && !firstRun && (row.CloseInitiator == "remote" || ch.CloseType == lnrpc.ChannelCloseSummary_REMOTE_FORCE_CLOSE) {
			c.alert("close:"+row.ChanID, "remote_close", row.ChanID,
				fmt.Sprintf("peer closed channel %s (%s, %d sat)", row.ChanID, row.CloseType, row.CapacitySat),
				map[string]any{"close_type": row.CloseType, "peer_pubkey": row.PeerPubkey})
		}
	}
	if firstRun {
		_ = c.Store.SetMeta("closed_seeded", strconv.FormatInt(ts, 10))
	}
	return nil
}

func initiator(i lnrpc.Initiator) string {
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

// Forwards fetches forwarding events since the last stored one.
func (c *Collector) Forwards(ctx context.Context) error {
	last := c.Store.LastForwardTSNs()
	start := uint64(0)
	if last > 0 {
		start = uint64(last/1e9) - 1
	} else {
		start = uint64(c.now().AddDate(0, 0, -90).Unix())
	}
	end := uint64(c.now().Unix() + 60)
	var offset uint32
	for page := 0; page < 200; page++ {
		fh, err := c.LN.ForwardingHistory(ctx, &lnrpc.ForwardingHistoryRequest{
			StartTime: start, EndTime: end, IndexOffset: offset, NumMaxEvents: 5000,
		})
		if err != nil {
			return err
		}
		var rows []ops.Forward
		for _, f := range fh.ForwardingEvents {
			tsns := int64(f.TimestampNs)
			if tsns == 0 {
				tsns = int64(f.Timestamp) * 1e9
			}
			rows = append(rows, ops.Forward{TSNs: tsns, ChanIn: cid(f.ChanIdIn), ChanOut: cid(f.ChanIdOut),
				AmtInMsat: int64(f.AmtInMsat), AmtOutMsat: int64(f.AmtOutMsat), FeeMsat: int64(f.FeeMsat)})
		}
		if err := c.Store.InsertForwards(rows); err != nil {
			return err
		}
		if len(fh.ForwardingEvents) < 5000 {
			return nil
		}
		offset = fh.LastOffsetIndex
	}
	return nil
}

// Fees records the wallet balance and on-chain fee estimates (the
// estimates need the WalletKit client).
func (c *Collector) Fees(ctx context.Context) error {
	ts := c.now().Unix()
	// A failed balance read must not stop the fee estimates; after 2 days
	// without a balance the candidates stop filtering on it.
	if wb, err := c.LN.WalletBalance(ctx, &lnrpc.WalletBalanceRequest{}); err != nil {
		c.logf("fees: wallet balance: %v", err)
	} else if err := c.Store.SetOnchainBalance(ops.OnchainBalance{ConfirmedSat: wb.ConfirmedBalance,
		UnconfirmedSat: wb.UnconfirmedBalance, ReservedAnchor: wb.ReservedBalanceAnchorChan, UpdatedAt: ts}); err != nil {
		return err
	}
	if c.Wallet == nil {
		return nil
	}
	for _, conf := range []int32{2, 6, 144} {
		r, err := c.Wallet.EstimateFee(ctx, &walletrpc.EstimateFeeRequest{ConfTarget: conf})
		if err != nil {
			return err
		}
		// sat/kw → sat/vB
		if err := c.Store.InsertFeeEstimate(ts, int(conf), float64(r.SatPerKw)*4/1000); err != nil {
			return err
		}
	}
	return nil
}

// Derive runs the daily health scoring and candidate generation once per
// local day, after DeriveHour (or immediately with force).
func (c *Collector) Derive(ctx context.Context, force bool) error {
	now := c.now()
	date := now.Format("2006-01-02")
	if !force {
		if now.Hour() < c.DeriveHour || c.Store.GetMeta("last_derive") == date {
			return nil
		}
	}
	l := c.Limits
	if c.Queue != nil && c.Queue.StateDir != "" {
		if _, err := os.Stat(ops.FeePolicyStatePath(c.Queue.StateDir)); err == nil {
			l.FeePolicyActive = true
		}
	}
	res, err := c.Store.Derive(now, date, c.Health, l, force, c.quoter(ctx))
	if err != nil {
		return err
	}
	_ = c.Store.SetMeta("last_derive", date)
	c.logf("derive %s: %d channels %v, %d candidates (kept=%v)", date, res.Channels, res.Labels,
		res.CandidatesSaved, res.CandidatesKept)
	for _, ev := range res.ExperimentEvents {
		c.alert("exp:"+ev, "experiment", "", ev, nil)
	}
	for _, id := range res.NewCritical {
		c.alert("critical:"+id+":"+date, "critical_channel", id,
			fmt.Sprintf("channel %s became critical", id), nil)
	}
	if b, err := c.Store.Budget(c.Limits.FixedMarginSat); err == nil && b.RemainingSat <= 0 && b.Spent30dSat > 0 {
		c.alert("budget:"+date, "budget_exhausted", "",
			fmt.Sprintf("liquidity budget used up: spent %d of %d sat", b.Spent30dSat, b.MonthBudgetSat), nil)
	}
	return nil
}

// alert writes an alert file (deduplicated for 6 hours per key) and runs
// AlertCmd.
// AgentCheck raises agent_missed when the agent's last daily or weekly run
// is overdue (the Muse schedule stopped or cannot reach the endpoint).
// Nothing is raised before the agent ever finished a run.
func (c *Collector) AgentCheck() {
	now := c.now()
	checks := []struct {
		job string
		max time.Duration
	}{
		{"daily", time.Duration(c.Limits.AgentDailyMaxHours) * time.Hour},
		{"weekly", time.Duration(c.Limits.AgentWeeklyMaxDays) * 24 * time.Hour},
	}
	for _, ch := range checks {
		if late, msg := ops.AgentOverdue(c.Queue.LastRun(ch.job), now, ch.max); late {
			c.alert("agent_missed:"+ch.job, "agent_missed", "", msg, map[string]any{"job": ch.job})
		}
	}
}

func (c *Collector) alert(key, kind, chanID, msg string, data map[string]any) {
	now := c.now()
	mk := "alert:" + key
	if v := c.Store.GetMeta(mk); v != "" {
		if t, err := strconv.ParseInt(v, 10, 64); err == nil && now.Unix()-t < 6*3600 {
			return
		}
	}
	_ = c.Store.SetMeta(mk, strconv.FormatInt(now.Unix(), 10))
	sum := sha256.Sum256([]byte(key))
	a := ops.Alert{ID: fmt.Sprintf("%s-%s-%x", now.UTC().Format("20060102T150405"), kind, sum[:4]),
		TS: now.UTC(), Kind: kind, ChanID: chanID, Message: msg, Data: data}
	path, err := c.Queue.SaveAlert(a)
	if err != nil {
		c.logf("alert save failed: %v", err)
		return
	}
	c.logf("ALERT %s: %s", kind, msg)
	if c.AlertCmd == "" {
		return
	}
	parts := strings.Fields(c.AlertCmd)
	cmd := exec.Command(parts[0], append(parts[1:], path)...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Start(); err != nil {
		c.logf("alert command failed: %v", err)
		return
	}
	go func() { _ = cmd.Wait() }()
}
