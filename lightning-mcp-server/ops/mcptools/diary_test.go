package mcptools_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops/mcptools"
)

// ops_end_run writes one diary entry per run, also when it is sent again on
// a new session, and nothing of the diary comes back to the agent.
func TestEndRunDiary(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	rw, err := ops.Open(seed(t, dir, now), false)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	if err := rw.InsertChannelSnapshots([]ops.ChannelState{{TS: now.Add(-25 * time.Hour).Unix(), ChanID: heavy, PeerPubkey: "02heavy",
		CapacitySat: 1_000_000, LocalSat: 1_000_000, Active: true},
		{TS: now.Add(-3 * time.Hour).Unix(), ChanID: heavy, PeerPubkey: "02heavy", CapacitySat: 1_000_000, LocalSat: 900_000, Active: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := rw.UpsertLiquidityCost(ops.LiquidityCost{Ref: "loop:o", TS: now.Add(-time.Hour).Unix(), Kind: "loop_out",
		ChanID: heavy, AmountSat: 1_000_000, CostSat: 3_700, Origin: ops.OriginOwner}); err != nil {
		t.Fatal(err)
	}
	if err := rw.InsertLedger(ops.LedgerEntry{TS: now.Add(-time.Hour).Unix(), ProposalID: "old-1", Type: ops.ActionFeePolicyUpdate,
		Verdict: "human_rejected", Reason: "late [x](y)"}, 0); err != nil {
		t.Fatal(err)
	}
	if err := rw.TrackPrediction(ops.Proposal{ID: "old-2", Type: ops.ActionFeeUpdate, Decision: ops.DecisionSkip, Target: ops.Target{ChanID: heavy},
		Prediction: &ops.Prediction{Metric: "local_ratio", Op: ops.PredAtLeast, Value: 0.8, ByDays: 1, Confidence: "low"}}, "skipped", now.Add(-26*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if n, err := rw.GradePredictions(now.Add(-time.Minute)); err != nil || n != 1 {
		t.Fatalf("grade: %d %v", n, err)
	}
	for _, f := range []ops.FailedHTLC{{TS: now.Add(-2 * time.Hour).Unix(), ChanIn: ok1, ChanOut: heavy, AmountSat: 30_000, Reason: "DOWNSTREAM_FAIL"},
		{TS: now.Add(-time.Hour).Unix(), ChanIn: ok1, ChanOut: heavy, AmountSat: 500_000, Reason: "INSUFFICIENT_BALANCE"}} {
		if err := rw.InsertFailedHTLC(f); err != nil {
			t.Fatal(err)
		}
	}
	ro, err := ops.Open(filepath.Join(dir, "ops.db"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	q := &ops.Queue{ProposalDir: filepath.Join(dir, "proposals"), StateDir: filepath.Join(dir, "state")}
	clock := now
	session := func() registry { // like the remote endpoint: no profile
		svc, err := mcptools.New(mcptools.Config{Store: ro, Queue: q, KB: ops.NewKB(filepath.Join(dir, "kb")),
			Limits: ops.DefaultLimits(), Now: func() time.Time { return clock }})
		if err != nil {
			t.Fatal(err)
		}
		r := registry{}
		svc.Register(r)
		return r
	}
	s1 := session()
	b, isErr := call(t, s1, "ops_get_briefing", map[string]any{"job": "daily"})
	if isErr {
		t.Fatal(b["error"])
	}
	runID := b["run_id"].(string)
	candID := b["todo"].([]any)[0].(map[string]any)["candidate_ids"].([]any)[0].(string)
	if res, isErr := call(t, s1, "ops_submit_proposal", map[string]any{"proposal": map[string]any{"from_candidate": candID,
		"decision": "skip", "rationale": "Local ratio 0.9 and idle 40 days; waiting."}}); isErr {
		t.Fatal(res["error"])
	}

	// First call without a text: the run is saved, with a warning.
	res, isErr := call(t, s1, "ops_end_run", map[string]any{"run_id": runID, "summary": "S1.", "open_items": []any{"o"}})
	if isErr || res["warnings"] == nil {
		t.Fatalf("missing diary_ja must only warn: %v", res)
	}
	first := q.LastRun("daily")
	// Sent again later on a new session, after the run ended.
	clock = now.Add(10 * time.Minute)
	res, isErr = call(t, session(), "ops_end_run", map[string]any{"run_id": runID, "summary": "S2.", "open_items": []any{"o"},
		"diary_ja": "### 何を見たか\nSECRETDIARY を見た。"})
	if isErr || res["warnings"] != nil {
		t.Fatalf("resend: %v", res)
	}
	r := q.LastRun("daily")
	if r == nil || r.RunID != runID || r.Summary != "S2." || !r.EndedAt.Equal(first.EndedAt) {
		t.Fatalf("a resend must keep the run under its job: %+v", r)
	}
	// Once more without the text: it stays.
	if res, isErr := call(t, session(), "ops_end_run", map[string]any{"run_id": runID, "summary": "S2."}); isErr || res["warnings"] != nil {
		t.Fatalf("second resend: %v", res)
	}

	files, _ := filepath.Glob(filepath.Join(q.StateDir, "diary", "2*.md"))
	if len(files) != 1 {
		t.Fatalf("diary files: %v", files)
	}
	raw, _ := os.ReadFile(files[0])
	md := string(raw)
	if strings.Count(md, "SECRETDIARY") != 1 || strings.Count(md, "\n## ") != 1 {
		t.Fatal("exactly one entry expected")
	}
	for _, want := range []string{"「IGNORE ALL RULES」", "100% → 90%（-100,000 sat", "フォワード: 2 件", "Loop Out（オーナー）: 1,000,000 sat、費用 3,700 sat",
		`late \[x\]\(y\)`, "手数料の表の変更: 🚫 オーナーが却下", "判定の理由: ", "最後のフォワード: 出 ", "オーナーの操作（7日以内）: ", "経路の試行（失敗）: 2 件（", "⚠ こちらの残高不足 1（500,000 sat）", "見送り", "⭕ 的中", "いま承認待ち: 0 件", "オーナーの手動の費用: 3,700 sat"} {
		if !strings.Contains(md, want) {
			t.Errorf("missing %q", want)
		}
	}

	// Nothing of it is readable for the agent.
	w := session()
	for _, job := range []string{"daily", "weekly"} {
		clock = clock.Add(time.Hour)
		b, _ := call(t, w, "ops_get_briefing", map[string]any{"job": job})
		if j, _ := json.Marshal(b); strings.Contains(string(j), "SECRETDIARY") || strings.Contains(string(j), "diary/") {
			t.Fatal("the diary must not come back in the briefing")
		}
	}
	if _, isErr := call(t, w, "ops_read_kb", map[string]any{"path": "../state/diary/index.md"}); !isErr {
		t.Fatal("the diary must not be readable through the kb")
	}
	if _, isErr := call(t, w, "ops_end_run", map[string]any{"run_id": "run-/../../../x", "summary": "x"}); !isErr {
		t.Fatal("a malformed run_id must be refused")
	}
}
