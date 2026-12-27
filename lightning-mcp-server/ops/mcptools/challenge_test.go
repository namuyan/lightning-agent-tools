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

type slotEnv struct {
	r   registry
	q   *ops.Queue
	rw  *ops.Store
	ex  *executor.Executor
	now time.Time
	dry bool
}

func newSlotEnv(t *testing.T) *slotEnv {
	t.Helper()
	e := &slotEnv{now: time.Now(), dry: true, r: registry{}}
	dir := t.TempDir()
	dbPath := seed(t, dir, e.now)
	ro, err := ops.Open(dbPath, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ro.Close() })
	if e.rw, err = ops.Open(dbPath, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.rw.Close() })
	e.q = &ops.Queue{ProposalDir: filepath.Join(dir, "proposals"), StateDir: filepath.Join(dir, "state")}
	svc, err := mcptools.New(mcptools.Config{Store: ro, Queue: e.q, KB: ops.NewKB(filepath.Join(dir, "kb")), Limits: ops.DefaultLimits(),
		RequireApproval: true, DryRun: func() bool { return e.dry }, Now: func() time.Time { return e.now }})
	if err != nil {
		t.Fatal(err)
	}
	svc.Register(e.r)
	node := lndLike{&fakeFeeNode{fees: map[string]int64{heavy: 400, ok1: 200, ok2: 200}}}
	no := false
	g := executor.DefaultGuardrails()
	g.FeePolicyDryRun = &no
	e.ex = &executor.Executor{G: g, Store: e.rw, Queue: e.q, Flags: &ops.Queue{StateDir: e.q.StateDir},
		ApprovalsDir: filepath.Join(dir, "approvals"), FeePolicyFile: filepath.Join(dir, "fee_policy.json"), Node: node,
		Now: func() time.Time { return e.now }}
	return e
}

func todoKinds(b map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, t := range b["todo"].([]any) {
		m := t.(map[string]any)
		out[m["kind"].(string)] = m
	}
	return out
}

func pred(op string, v float64) map[string]any {
	return map[string]any{"chan_id": ok1, "metric": "fwd_out_sat", "op": op, "value": v, "by_days": 7, "confidence": "low"}
}

func inboundIdea() map[string]any {
	return map[string]any{"type": "inbound_fee_update", "challenge": true, "target": map[string]any{"chan_id": ok1},
		"action": map[string]any{"inbound_fee_ppm": -50}, "rationale": "sold 99000 sat in 30 days, fee 200 ppm", "summary_ja": "割引を試す案です。",
		"evidence": []any{map[string]any{"source": "facts"}}, "expected_effect": "more inflow", "review_after_days": 7,
		"prediction": pred("at_least", 300000), "prediction_if_nothing": pred("at_most", 100000)}
}

func (e *slotEnv) weekly(t *testing.T) (string, map[string]any) {
	t.Helper()
	b, isErr := call(t, e.r, "ops_get_briefing", map[string]any{"job": "weekly"})
	if isErr {
		t.Fatalf("briefing: %v", b["error"])
	}
	return b["run_id"].(string), b
}

// advance moves the clock and lets the collector report fresh data.
func (e *slotEnv) advance(t *testing.T, d time.Duration) {
	t.Helper()
	e.now = e.now.Add(d)
	ts := e.now.Unix()
	if err := e.rw.InsertNodeUptime(ts, true, true, true, 880000, 5, "x", false); err != nil {
		t.Fatal(err)
	}
	var cs []ops.ChannelState
	for _, id := range []string{heavy, ok1, ok2} {
		cs = append(cs, ops.ChannelState{TS: ts, ChanID: id, PeerPubkey: "02" + id, CapacitySat: 1_000_000, LocalSat: 500_000, RemoteSat: 500_000, Active: true})
	}
	if err := e.rw.InsertChannelSnapshots(cs); err != nil {
		t.Fatal(err)
	}
}

func (e *slotEnv) flags(t *testing.T) string {
	t.Helper()
	var all string
	ps, _ := filepath.Glob(filepath.Join(e.q.StateDir, "flags", "*.json"))
	for _, p := range ps {
		var f ops.Flag
		if err := ops.ReadJSON(p, &f); err != nil {
			t.Fatal(err)
		}
		all += f.Subject + "\n" + f.Details + "\n"
	}
	return all
}

func wantErr(t *testing.T, e *slotEnv, p map[string]any, want string) {
	t.Helper()
	res, isErr := call(t, e.r, "ops_submit_proposal", map[string]any{"proposal": p})
	if !isErr || !strings.Contains(res["error"].(string), want) {
		t.Fatalf("want error %q, got %v", want, res)
	}
}

func TestChallengeOnlyInScheduledWeeklyDryRun(t *testing.T) {
	e := newSlotEnv(t)
	_, b := e.weekly(t)
	item, ok := todoKinds(b)["challenge"]
	if !ok {
		t.Fatal("no challenge item in a weekly dry-run")
	}
	facts := item["facts"].(map[string]any)
	if n := len(facts["channels"].([]any)); n != 3 || facts["fee_table_allowed"] != true {
		t.Fatalf("facts: %v", facts)
	}
	for _, c := range facts["channels"].([]any) {
		c := c.(map[string]any)
		if c["chan_id"] == ok1 {
			from := c["out_30d_came_from"].([]any)[0].(map[string]any)
			if from["chan_in"] != "x" || from["still_open"] != false || from["sat"].(float64) != 99000 {
				t.Fatalf("source: %v", from)
			}
		}
	}
	if b, _ := call(t, e.r, "ops_get_briefing", map[string]any{"job": "daily"}); todoKinds(b)["challenge"] != nil {
		t.Fatal("challenge in daily")
	}
	if b, _ := call(t, e.r, "ops_get_briefing", map[string]any{"job": "weekly", "chat": true}); todoKinds(b)["challenge"] != nil || b["chat"] != true {
		t.Fatal("challenge in a chat")
	}
	wantErr(t, e, inboundIdea(), "no \"challenge\" todo item")
	e.dry = false
	if _, b := e.weekly(t); todoKinds(b)["challenge"] != nil {
		t.Fatal("challenge after dry-run")
	}
}

func TestChallengeProposalLearnsInDryRun(t *testing.T) {
	e := newSlotEnv(t)
	run, _ := e.weekly(t)
	bad := inboundIdea()
	delete(bad, "prediction_if_nothing")
	wantErr(t, e, bad, "prediction_if_nothing is required")
	bad = inboundIdea()
	bad["prediction_if_nothing"].(map[string]any)["by_days"] = 9
	wantErr(t, e, bad, "same chan_id, metric and by_days")
	bad = inboundIdea()
	bad["type"], bad["action"] = "open_channel", map[string]any{"amount_sat": 1}
	wantErr(t, e, bad, "cannot be used in the challenge slot")
	bad = inboundIdea()
	delete(bad, "challenge")
	wantErr(t, e, bad, "only for the weekly challenge item")

	// No entry yet: ops_end_run reminds once and keeps the run open.
	end := map[string]any{"run_id": run, "summary": "s", "diary_ja": "本文"}
	res, isErr := call(t, e.r, "ops_end_run", end)
	if isErr || !strings.Contains(toText(res["warnings"]), "challenge") {
		t.Fatalf("no reminder: %v", res)
	}
	res, isErr = call(t, e.r, "ops_submit_proposal", map[string]any{"proposal": inboundIdea(), "run_id": run})
	if isErr {
		t.Fatalf("submit: %v", res)
	}
	id := res["id"].(string)
	wantErr(t, e, inboundIdea(), "already has its challenge entry")
	if res, _ = call(t, e.r, "ops_end_run", end); res["warnings"] != nil {
		t.Fatalf("second end: %v", res)
	}
	d := ops.NewDiary(e.q.StateDir)
	entry, _ := d.Entry(run)
	if md := d.EntryMarkdown(entry); !strings.Contains(md, "挑戦枠") || !strings.Contains(md, "何もしない場合の予測") {
		t.Fatalf("the diary misses the late entry:\n%s", md)
	}

	if rep, err := e.ex.RunOnce(context.Background()); err != nil || rep.Verdicts["pending_approval"] != 1 {
		t.Fatalf("%v %+v", err, rep)
	}
	if f := e.flags(t); !strings.Contains(f, "承認しても記録だけ") || !strings.Contains(f, "何もしない場合の予測") {
		t.Fatalf("telegram text: %s", f)
	}
	if v, err := e.ex.Approve(context.Background(), id); err != nil || v != "dry_run" {
		t.Fatalf("approve: %v %v", v, err)
	}
	later := e.now.Add(8 * 24 * time.Hour)
	if err := e.rw.InsertForwards([]ops.Forward{{TSNs: e.now.Add(48 * time.Hour).UnixNano(), ChanIn: "x", ChanOut: ok1,
		AmtInMsat: 200_000_000, AmtOutMsat: 200_000_000, FeeMsat: 1}}); err != nil {
		t.Fatal(err)
	}
	if n, err := e.rw.GradePredictions(later); err != nil || n != 1 {
		t.Fatalf("graded %d %v", n, err)
	}
	ps, err := e.rw.BuildPredictionSummary(later)
	if err != nil {
		t.Fatal(err)
	}
	c := ps.Challenge
	if c == nil || c.IfNothing.Graded != 1 || c.IfNothing.Hit != 0 || c.IfDone.Graded != 0 || len(c.RecentGraded) != 1 {
		t.Fatalf("challenge summary: %+v", c)
	}
	if r := c.RecentGraded[0]; r["proposal"] != id || r["if"] != "nothing" || r["actual"] != 200000.0 {
		t.Fatalf("row: %v", r)
	}
	if ps.Scorecard30d.Overall.Graded != 0 || ps.Scorecard30d.Void != 0 || len(ps.RecentGraded) != 0 {
		t.Fatalf("a miss in the slot must not reach the scorecard: %+v", ps.Scorecard30d)
	}
	e.advance(t, 8*24*time.Hour)
	run, b := e.weekly(t)
	k := todoKinds(b)
	if !strings.Contains(k["prediction_review"]["note"].(string), "gap between forecast and result") {
		t.Fatal("the lesson is not asked for")
	}
	if past := k["challenge"]["facts"].(map[string]any)["past_entries"].([]any); len(past) != 1 || past[0].(map[string]any)["outcome"] != "dry_run" {
		t.Fatalf("past: %v", past)
	}

	// Without an idea: a note, no approval, not counted.
	skip := map[string]any{"challenge": true, "decision": "skip", "rationale": "2 ideas, both below 1000 sat", "alternatives_considered": []any{"inbound -50 on ok1"},
		"prediction_if_nothing": pred("at_most", 1000)}
	res, isErr = call(t, e.r, "ops_submit_proposal", map[string]any{"proposal": skip, "run_id": run})
	if isErr || int(res["proposals_left"].(float64)) != ops.DefaultLimits().MaxProposals(ops.JobWeekly) {
		t.Fatalf("skip: %v", res)
	}
	if rep, _ := e.ex.RunOnce(context.Background()); rep.Verdicts["skipped"] != 1 {
		t.Fatalf("skip verdict: %+v", rep)
	}
	if ps, _ := e.ex.ListPending(); len(ps) != 0 {
		t.Fatal("a skip must not wait for approval")
	}
	if rows, _ := e.rw.Predictions(ops.PredOpen, ok1, 0, 10); len(rows) != 1 || rows[0].Kind != ops.PredIfNothing {
		t.Fatalf("skip prediction: %+v", rows)
	}
}

func toText(v any) string {
	s := ""
	if l, ok := v.([]any); ok {
		for _, x := range l {
			s += x.(string) + "\n"
		}
	}
	return s
}

func feeTable(override int) map[string]any {
	return map[string]any{"policy": map[string]any{
		"bands":     []any{map[string]any{"name": "empty", "max_ratio": 0.05, "fee_ppm": 6000}},
		"default":   map[string]any{"strategy": "proportional", "min_fee_ppm": 150, "max_fee_ppm": 450},
		"overrides": []any{map[string]any{"chan_id": ok1, "fee_ppm": override}}, "min_fee_ppm_delta": 50}}
}

func TestChallengeFeeTableIsReal(t *testing.T) {
	e := newSlotEnv(t)
	e.weekly(t)
	table := func(o int, slot bool) map[string]any {
		p := inboundIdea()
		p["type"], p["target"], p["action"] = "fee_policy_update", map[string]any{}, feeTable(o)
		if !slot {
			delete(p, "challenge")
			delete(p, "prediction_if_nothing")
		}
		return p
	}
	res, isErr := call(t, e.r, "ops_submit_proposal", map[string]any{"proposal": table(230, true)})
	if isErr || !strings.Contains(toText(res["warnings"]), "band \"empty\"") {
		t.Fatalf("submit: %v", res)
	}
	id := res["id"].(string)
	wantErr(t, e, table(240, false), "one per run at most")
	e.ex.RunOnce(context.Background())
	if f := e.flags(t); !strings.Contains(f, "本番の手数料に反映されます") || !strings.Contains(f, "枯渇を防ぐ力") {
		t.Fatalf("telegram text: %s", f)
	}
	if v, err := e.ex.Approve(context.Background(), id); err != nil || v != "executed" {
		t.Fatalf("approve: %v %v", v, err)
	}
	rows, _ := e.rw.Predictions("", ok1, 0, 10)
	got := map[string]string{}
	for _, r := range rows {
		got[r.Kind] = r.Status
	}
	if got[ops.PredIfDone] != ops.PredOpen || got[ops.PredIfNothing] != ops.PredVoid {
		t.Fatalf("after execution only \"if done\" may be graded: %v", got)
	}
	e.advance(t, 3*24*time.Hour)
	e.weekly(t)
	wantErr(t, e, table(260, true), "changed less than 7 days ago")
}

func TestChallengeEndsWithDryRun(t *testing.T) {
	e := newSlotEnv(t)
	e.weekly(t)
	res, isErr := call(t, e.r, "ops_submit_proposal", map[string]any{"proposal": inboundIdea()})
	if isErr {
		t.Fatal(res)
	}
	id := res["id"].(string)
	e.ex.RunOnce(context.Background())
	e.ex.G.DryRun = false
	if _, err := e.ex.Approve(context.Background(), id); err == nil || !strings.Contains(err.Error(), "dry-run 中だけ") {
		t.Fatalf("approved after dry-run: %v", err)
	}
	e.ex.RunOnce(context.Background())
	if ps, _ := e.ex.ListPending(); len(ps) != 0 {
		t.Fatal("still waiting for approval after dry-run ended")
	}
	if _, err := os.Stat(filepath.Join(e.ex.ApprovalsDir, "done", id+".json")); err != nil {
		t.Fatal(err)
	}
}

func TestChatRunIsNotHandedOver(t *testing.T) {
	e := newSlotEnv(t)
	run, _ := e.weekly(t)
	call(t, e.r, "ops_end_run", map[string]any{"run_id": run, "summary": "scheduled", "diary_ja": "本文"})
	scheduledEnd := e.now
	e.now = e.now.Add(5 * time.Hour)
	b, _ := call(t, e.r, "ops_get_briefing", map[string]any{"job": "weekly", "chat": true})
	chat := b["run_id"].(string)
	for i := 0; i < 2; i++ { // a resend keeps the mark
		if res, isErr := call(t, e.r, "ops_end_run", map[string]any{"run_id": chat, "summary": "answered", "diary_ja": "本文"}); isErr || res["warnings"] != nil {
			t.Fatalf("%v", res)
		}
	}
	if r := e.q.LastRun("weekly"); r == nil || r.RunID != run {
		t.Fatalf("hand-over: %+v", r)
	}
	d := ops.NewDiary(e.q.StateDir)
	if en, _ := d.Entry(chat); !strings.Contains(d.EntryMarkdown(en), "オーナーとの会話（weekly）") {
		t.Fatal("the diary does not name the chat")
	}
	e.now = e.now.Add(24 * time.Hour)
	next := ops.NewRunID(ops.JobWeekly, e.now)
	if s := e.q.DiarySince(next, e.now); !s.Equal(scheduledEnd.UTC()) {
		t.Fatalf("diary period starts at %v, want %v", s, scheduledEnd)
	}
}
