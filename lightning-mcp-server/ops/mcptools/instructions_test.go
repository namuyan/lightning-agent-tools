package mcptools_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops/mcptools"
)

// The remote server serves the installed AGENT.md and requires summary_ja.
func TestInstructionsAndSummaryJA(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	dbPath := seed(t, dir, now)
	ro, err := ops.Open(dbPath, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ro.Close() })
	agentMD := filepath.Join(dir, "AGENT.md")
	if err := os.WriteFile(agentMD, []byte("# AGENT.md\nVersion: 9.9 (test)\nrules\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	q := &ops.Queue{ProposalDir: filepath.Join(dir, "proposals"), StateDir: filepath.Join(dir, "state")}
	svc, err := mcptools.New(mcptools.Config{Store: ro, Queue: q, KB: ops.NewKB(filepath.Join(dir, "kb")),
		Limits: ops.DefaultLimits(), Now: func() time.Time { return now },
		RequireApproval: true, InstructionsPath: agentMD})
	if err != nil {
		t.Fatal(err)
	}
	r := registry{}
	svc.Register(r)

	in, isErr := call(t, r, "ops_get_instructions", map[string]any{})
	if isErr || in["version"] != "9.9" || !strings.Contains(in["content"].(string), "rules") {
		t.Fatalf("instructions: %v", in)
	}
	b, isErr := call(t, r, "ops_get_briefing", map[string]any{"job": "daily"})
	if isErr {
		t.Fatalf("briefing: %v", b["error"])
	}
	bi, _ := b["instructions"].(map[string]any)
	if bi == nil || bi["sha256"] != in["sha256"] {
		t.Fatalf("briefing.instructions: %v", b["instructions"])
	}

	todo := b["todo"].([]any)
	if len(todo) == 0 {
		t.Fatalf("expected a recover todo: %v", b)
	}
	candID := todo[0].(map[string]any)["candidate_ids"].([]any)[0].(string)
	pred := map[string]any{"metric": "fwd_out_sat", "op": "at_least", "value": 100000, "by_days": 14, "confidence": "low"}
	prop := map[string]any{"from_candidate": candID, "decision": "accept",
		"rationale": "Idle 40 days, local ratio 0.9; lower fee to restart outbound flow.", "review_after_days": 7,
		"prediction": pred}
	res, isErr := call(t, r, "ops_submit_proposal", map[string]any{"proposal": prop})
	if !isErr || !strings.Contains(res["error"].(string), "summary_ja is required") {
		t.Fatalf("want summary_ja error, got %v", res)
	}
	prop["summary_ja"] = "40日フォワードがなく、残高の9割がこちら側なので手数料を下げる案です。"
	if res, isErr := call(t, r, "ops_submit_proposal", map[string]any{"proposal": prop}); isErr {
		t.Fatalf("submit: %v", res["error"])
	}
	pend, _ := q.PendingProposals()
	if len(pend) != 1 || pend[0].SummaryJA == "" || !pend[0].RequireApproval {
		t.Fatalf("queued: %+v", pend)
	}

	if res, isErr := call(t, r, "ops_end_run", map[string]any{"run_id": b["run_id"], "summary": "Test run."}); isErr {
		t.Fatalf("end run: %v", res["error"])
	}
	if last := q.LastRun("daily"); last == nil || last.Instructions == nil || last.Instructions.Version != "9.9" {
		t.Fatalf("run record: %+v", last)
	}
}
