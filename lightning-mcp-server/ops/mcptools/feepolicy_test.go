package mcptools_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/executor"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops/mcptools"
)

type fakeFeeNode struct {
	fees     map[string]int64
	disabled string // chan id whose policy is disabled in the graph
	extra    string // a channel ops.db does not know yet
}

func (f *fakeFeeNode) FeeChannels(context.Context) ([]ops.FeeChannel, error) {
	out := []ops.FeeChannel{
		{ChanID: heavy, CapacitySat: 1_000_000, LocalSat: 900_000, RemoteSat: 100_000, FeePPM: f.fees[heavy]},
		{ChanID: ok1, CapacitySat: 1_000_000, LocalSat: 500_000, RemoteSat: 500_000, FeePPM: f.fees[ok1]},
		{ChanID: ok2, CapacitySat: 1_000_000, LocalSat: 50_000, RemoteSat: 950_000, FeePPM: f.fees[ok2]},
	}
	if f.extra != "" {
		out = append(out, ops.FeeChannel{ChanID: f.extra, CapacitySat: 1_000_000, LocalSat: 990_000, RemoteSat: 1, FeePPM: 200})
	}
	for i := range out {
		out[i].Disabled = out[i].ChanID == f.disabled
	}
	return out, nil
}

// lndLike is an executor.Node that also lists channels, like LndNode.
type lndLike struct{ *fakeFeeNode }

func (n lndLike) CurrentPolicy(_ context.Context, id string) (executor.CurrentPolicy, error) {
	return executor.CurrentPolicy{Known: true, ChannelPoint: id, FeePPM: n.fees[id]}, nil
}

func (n lndLike) ApplyPolicy(_ context.Context, cur executor.CurrentPolicy, p ops.Proposal) error {
	n.fees[cur.ChannelPoint] = p.Action["fee_ppm"].(int64)
	return nil
}

func (f *fakeFeeNode) Synced(context.Context) (bool, error) { return true, nil }

// fakeCharge plays charge-lnd: on a real run it sets the fees the config says.
type fakeCharge struct {
	node   *fakeFeeNode
	set    map[string]int64
	runs   int
	config string
}

func (c *fakeCharge) Run(_ context.Context, path string, check, dry bool) (string, error) {
	b, _ := os.ReadFile(path)
	c.config = string(b)
	if check {
		return "ok", nil
	}
	c.runs++
	if !dry {
		for k, v := range c.set {
			c.node.fees[k] = v
		}
	}
	return "done", nil
}

func TestFeePolicyEndToEnd(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	dbPath := seed(t, dir, now)
	ro, err := ops.Open(dbPath, true)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	rw, err := ops.Open(dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	q := &ops.Queue{ProposalDir: filepath.Join(dir, "proposals"), StateDir: filepath.Join(dir, "state")}
	svc, err := mcptools.New(mcptools.Config{Store: ro, Queue: q, KB: ops.NewKB(filepath.Join(dir, "kb")),
		Limits: ops.DefaultLimits(), Now: func() time.Time { return now }, RequireApproval: true})
	if err != nil {
		t.Fatal(err)
	}
	r := registry{}
	svc.Register(r)

	fp, isErr := call(t, r, "ops_get_fee_policy", map[string]any{})
	if isErr || fp["active"] != false {
		t.Fatalf("no policy yet: %v", fp)
	}
	if _, isErr := call(t, r, "ops_get_briefing", map[string]any{"job": "daily"}); isErr {
		t.Fatal("briefing")
	}
	policy := map[string]any{
		"bands": []any{
			map[string]any{"name": "empty", "max_local_balance_sat": 100000, "fee_ppm": 2000},
			map[string]any{"name": "full", "min_ratio": 0.8, "fee_ppm": 100},
		},
		"default":           map[string]any{"strategy": "proportional", "min_fee_ppm": 500, "max_fee_ppm": 1500},
		"min_fee_ppm_delta": 100,
	}
	prop := map[string]any{"type": "fee_policy_update", "target": map[string]any{},
		"action":          map[string]any{"policy": policy},
		"rationale":       "Two channels drained in 20 minutes at 3000 ppm; empty band 2000 ppm, full band 100 ppm.",
		"summary_ja":      "空のチャネルは 2000 ppm、9割以上は 100 ppm にする表です。",
		"evidence":        []any{map[string]any{"source": "ops_get_fee_policy"}},
		"expected_effect": "fewer drains", "review_after_days": 7,
		"prediction": map[string]any{"chan_id": ok2, "metric": "local_ratio", "op": "at_least", "value": 0.05, "by_days": 7, "confidence": "low"}}
	chk, isErr := call(t, r, "ops_check_fee_policy", map[string]any{"policy": policy})
	if isErr || chk["ok"] != true || chk["replaces"] != "none" {
		t.Fatalf("check: %v", chk)
	}
	if sim, _ := chk["simulation"].([]any); len(sim) != 3 {
		t.Fatalf("check simulation: %v", chk)
	}
	if pend, _ := q.PendingProposals(); len(pend) != 0 {
		t.Fatal("check must not queue anything")
	}
	card, isErr := call(t, r, "ops_get_channel", map[string]any{"chan_id": heavy})
	if isErr || card["detail"] != "summary" || card["our_policy_history"] != nil {
		t.Fatalf("summary card: %v", card)
	}
	if full, _ := call(t, r, "ops_get_channel", map[string]any{"chan_id": heavy, "detail": "full"}); full["detail"] != "full" {
		t.Fatalf("full card: %v", full)
	}
	res, isErr := call(t, r, "ops_submit_proposal", map[string]any{"proposal": prop})
	if isErr {
		t.Fatalf("submit: %v", res["error"])
	}
	if sim, _ := res["simulation"].([]any); len(sim) != 3 || res["risk"] == nil {
		t.Fatalf("simulation and risk expected: %v", res)
	}

	// Bad tables are refused with the reason.
	bad := map[string]any{"bands": []any{}, "default": map[string]any{"fee_ppm": 9000}, "min_fee_ppm_delta": 100}
	prop2 := map[string]any{}
	for k, v := range prop {
		prop2[k] = v
	}
	prop2["action"] = map[string]any{"policy": bad}
	if res, isErr := call(t, r, "ops_submit_proposal", map[string]any{"proposal": prop2}); !isErr ||
		!strings.Contains(res["error"].(string), "outside the allowed range") {
		t.Fatalf("over the fee limit must be refused: %v", res)
	}

	g := executor.DefaultGuardrails()
	g.DryRun = false
	ex := &executor.Executor{G: g, Store: rw, Queue: q, Flags: q, Node: &fakeNode{},
		ApprovalsDir: filepath.Join(dir, "approvals"), FeePolicyFile: filepath.Join(dir, "approvals", "fee_policy.json"),
		Now: func() time.Time { return now }}
	ctx := context.Background()
	rep, _ := ex.RunOnce(ctx)
	if rep.Verdicts["pending_approval"] != 1 {
		t.Fatalf("a fee policy always waits for approval: %+v", rep)
	}
	pend, _ := ex.ListPending()
	if len(pend) != 1 {
		t.Fatalf("pending: %+v", pend)
	}
	id := pend[0].ID
	flags, _ := filepath.Glob(filepath.Join(dir, "state", "flags", "*.json"))
	found := false
	for _, f := range flags {
		var fl ops.Flag
		if ops.ReadJSON(f, &fl) == nil && fl.ProposalID == id && strings.Contains(fl.Details, "今の残高での試算") {
			found = true
		}
	}
	if !found {
		t.Fatal("approval message with the simulation expected")
	}
	if res, err := ex.Approve(ctx, id); err != nil || res != "executed" {
		t.Fatalf("approve: %v %v", res, err)
	}
	if _, err := os.Stat(ex.FeePolicyFile); err != nil {
		t.Fatal("policy not stored")
	}
	if fp, _ := call(t, r, "ops_get_fee_policy", map[string]any{}); fp["active"] != true {
		t.Fatalf("policy must be active for the agent: %v", fp)
	}

	// A proposal made against the old (no) policy is now stale.
	old := pend[0]
	old.ID = "stale-1"
	if _, err := q.SubmitProposal(old); err != nil {
		t.Fatal(err)
	}
	rep, _ = ex.RunOnce(ctx)
	if rep.Verdicts["rejected"] != 1 {
		t.Fatalf("stale policy proposal must be rejected: %+v", rep)
	}

	// charge-lnd run: ok2 (5% local) goes to the empty band (2000 ppm).
	node := &fakeFeeNode{fees: map[string]int64{heavy: 100, ok1: 1000, ok2: 300}}
	charge := &fakeCharge{node: node, set: map[string]int64{ok2: 2000}}
	runner := &executor.FeePolicyRunner{E: ex, Node: node, Charge: charge}
	run, err := runner.Run(ctx)
	if err != nil || run.Error != "" || run.Skipped != "" {
		t.Fatalf("run: %+v %v", run, err)
	}
	if len(run.Changes) != 1 || run.Changes[0].ChanID != ok2 || run.Changes[0].FeeNew != 2000 || run.Changes[0].Band != "empty" {
		t.Fatalf("changes: %+v", run.Changes)
	}
	if !strings.Contains(charge.config, "[empty]") || !strings.Contains(charge.config, "[default]") {
		t.Fatalf("config: %s", charge.config)
	}
	led, _ := rw.Ledger(0, 50)
	got := false
	for _, e := range led {
		if strings.HasPrefix(e.ProposalID, "fpr-") && e.ChanID == ok2 && e.Verdict == "executed" {
			got = true
		}
	}
	if !got {
		t.Fatal("charge-lnd change must be in the ledger")
	}

	// A disabled channel is hidden from charge-lnd (it would die on it) and
	// still gets its fee.
	node.disabled, node.fees[ok1], charge.set = ok1, 5000, nil
	ex.Node = lndLike{node}
	run, err = runner.Run(ctx)
	if err != nil || run.Error != "" || len(run.Changes) != 1 || run.Changes[0].ChanID != ok1 || run.Changes[0].FeeNew != 1000 {
		t.Fatalf("disabled channel: %+v %v", run, err)
	}
	if !strings.Contains(charge.config, "[lnops-ignore]\nchan.id = "+ok1+"\n") {
		t.Fatalf("charge-lnd must skip the disabled channel: %s", charge.config)
	}

	// The owner's table with an override for a channel opened minutes ago:
	// refused (and the owner told) without lnd, accepted when lnd lists it.
	const fresh = "1078915576029642753"
	raw := []byte(`{"bands":[],"default":{"fee_ppm":500},"min_fee_ppm_delta":100,"overrides":[{"chan_id":"` + fresh + `","fee_ppm":300}]}`)
	rec, _, err := ops.LoadFeePolicy(ex.FeePolicyFile)
	if err != nil {
		t.Fatal(err)
	}
	submit := func(id string) executor.Report {
		p, err := executor.NewHumanFeePolicyProposal(raw, id, rec.SHA, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := q.SubmitProposal(p); err != nil {
			t.Fatal(err)
		}
		rep, _ := ex.RunOnce(ctx)
		return rep
	}
	ex.Node = &fakeNode{}
	if rep := submit("own-1"); rep.Verdicts["rejected"] != 1 {
		t.Fatalf("unknown channel: %+v", rep)
	}
	flags, _ = filepath.Glob(filepath.Join(dir, "state", "flags", "*.json"))
	told := false
	for _, f := range flags {
		var fl ops.Flag
		if ops.ReadJSON(f, &fl) == nil && strings.Contains(fl.Subject, "own-1") && strings.Contains(fl.Details, fresh) {
			told = true
		}
	}
	if !told {
		t.Fatal("the owner must be told that his proposal was refused")
	}
	node.extra = fresh
	ex.Node = lndLike{node}
	if rep := submit("own-2"); rep.Verdicts["pending_approval"] != 1 {
		t.Fatalf("a channel lnd lists must be accepted: %+v", rep)
	}

	// HALT stops the runs.
	ex.HaltFile = filepath.Join(dir, "HALT")
	_ = os.WriteFile(ex.HaltFile, []byte("x"), 0o600)
	if run, _ := runner.Run(ctx); run.Skipped == "" || charge.runs != 2 {
		t.Fatalf("HALT must skip: %+v runs=%d", run, charge.runs)
	}
}
