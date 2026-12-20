package mcptools_test

import (
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

// Liquidity actions the owner runs by hand (a Loop or rebalance lnops did
// not start) count in the 90-day net but not against the agent's budget,
// and void the agent's predictions whose period they fall into.
func TestOwnerLiquidityActions(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	rw, err := ops.Open(seed(t, dir, now), false)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()

	// The agent's swap is recorded by the executor first (estimate), then
	// synced from loopd: it stays the agent's.
	if o, err := rw.UpsertLiquidityCost(ops.LiquidityCost{Ref: "loop:a", TS: now.Unix() - 600, Kind: "loop_out",
		ChanID: heavy, AmountSat: 400_000, CostSat: 750, Estimated: true, Origin: ops.OriginAgent}); err != nil || o != ops.OriginAgent {
		t.Fatalf("agent estimate: %q %v", o, err)
	}
	if o, err := rw.UpsertLiquidityCost(ops.LiquidityCost{Ref: "loop:a", TS: now.Unix() - 600, Kind: "loop_out",
		ChanID: heavy, AmountSat: 400_000, CostSat: 800, Origin: ops.OriginOwner}); err != nil || o != ops.OriginAgent {
		t.Fatalf("sync must keep the agent's origin: %q %v", o, err)
	}

	// Predictions: one open on heavy, one open on ok1, one waiting for approval on heavy.
	start := now.Add(-time.Hour).Unix()
	open := func(id, ch, decision, verdict string, ts int64) {
		t.Helper()
		p := ops.Proposal{ID: id, Type: ops.ActionFeeUpdate, Decision: decision, Target: ops.Target{ChanID: ch},
			Prediction: &ops.Prediction{Metric: "local_ratio", Op: ops.PredAtMost, Value: 0.95, ByDays: 7, Confidence: "low"}}
		if err := rw.TrackPrediction(p, verdict, ts); err != nil {
			t.Fatal(err)
		}
	}
	open("p-heavy", heavy, ops.DecisionSkip, "skipped", start)
	open("p-ok1", ok1, ops.DecisionSkip, "skipped", start)
	open("p-pend", heavy, ops.DecisionAccept, "pending_approval", start)

	// The owner's Loop Out on heavy, after the predictions opened.
	owner := ops.LiquidityCost{Ref: "loop:b", TS: now.Unix() - 60, Kind: "loop_out", ChanID: heavy,
		AmountSat: 2_000_000, CostSat: 6_000, Origin: ops.OriginOwner}
	if o, err := rw.UpsertLiquidityCost(owner); err != nil || o != ops.OriginOwner {
		t.Fatalf("owner swap: %q %v", o, err)
	}
	n, err := rw.VoidForOwnerAction([]string{heavy}, owner.TS, owner.Ref)
	if err != nil || n != 1 {
		t.Fatalf("void: %d %v", n, err)
	}
	if n, _ := rw.VoidForOwnerAction([]string{heavy}, owner.TS, owner.Ref); n != 0 {
		t.Fatalf("voiding again must change nothing, got %d", n)
	}
	got := map[string]string{}
	rows, _ := rw.Predictions("", "", 0, 10)
	for _, r := range rows {
		got[r.ProposalID] = r.Status
	}
	if got["p-heavy"] != ops.PredVoid || got["p-ok1"] != ops.PredOpen || got["p-pend"] != ops.PredPending {
		t.Fatalf("predictions after the owner's swap: %v", got)
	}

	b, err := rw.Budget(10_000)
	if err != nil {
		t.Fatal(err)
	}
	if b.Spent30dSat != 800 || b.OwnerSpent30dSat != 6_000 || b.OwnerCost90dSat != 6_000 ||
		b.Cost90dSat != 6_800 || b.RemainingSat != b.MonthBudgetSat-800 || b.Net90dSat != b.Income90dSat-6_800 {
		t.Fatalf("budget: %+v", b)
	}

	// A Loop In with a last hop maps to that peer's channel.
	if ch, err := rw.ChannelsOfPeer("02ok"); err != nil || len(ch) != 1 || ch[0] != ok1 {
		t.Fatalf("channels of peer: %v %v", ch, err)
	}

	// Rebalances: lnops marks its own before running the rebalancer.
	if rw.AgentStartedRebalance(ok2, now.Unix()) {
		t.Fatal("no rebalance was started")
	}
	rw.MarkAgentRebalance(ok2, now.Unix()-30)
	if !rw.AgentStartedRebalance(ok2, now.Unix()) || rw.AgentStartedRebalance(ok1, now.Unix()) {
		t.Fatal("the marked rebalance must count as the agent's, on that channel only")
	}

	// A fee change on our side is explained by an executed fee change in the
	// ledger (proposal or charge-lnd run); anything else came from outside.
	ts := now.Unix()
	if rw.PolicyChangeExplained(ok1, ts-3600, ts) {
		t.Fatal("no fee change was executed")
	}
	if err := rw.InsertLedger(ops.LedgerEntry{TS: ts - 1800, ProposalID: "fpr-x-" + ok1, Type: ops.ActionFeeUpdate,
		ChanID: ok1, Verdict: "dry_run"}, 0); err != nil {
		t.Fatal(err)
	}
	if rw.PolicyChangeExplained(ok1, ts-3600, ts) {
		t.Fatal("a dry-run row changes nothing on the node")
	}
	if err := rw.InsertLedger(ops.LedgerEntry{TS: ts - 1200, ProposalID: "fpr-y-" + ok1, Type: ops.ActionFeeUpdate,
		ChanID: ok1, Verdict: "executed"}, 0); err != nil {
		t.Fatal(err)
	}
	if !rw.PolicyChangeExplained(ok1, ts-3600, ts) || rw.PolicyChangeExplained(ok2, ts-3600, ts) {
		t.Fatal("the executed charge-lnd change must explain ok1 only")
	}
}
