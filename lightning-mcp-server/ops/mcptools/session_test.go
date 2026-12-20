package mcptools_test

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops/mcptools"
)

// A run started on one MCP session can be continued on another one (a
// client that reconnects mid-run) by passing run_id; the proposal limit is
// counted per run, not per session.
func TestRunContinuesOnAnotherSession(t *testing.T) {
	now := time.Now()
	dir := t.TempDir()
	ro, err := ops.Open(seed(t, dir, now), true)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	q := &ops.Queue{ProposalDir: filepath.Join(dir, "proposals"), StateDir: filepath.Join(dir, "state")}
	session := func() registry {
		svc, err := mcptools.New(mcptools.Config{Store: ro, Queue: q, KB: ops.NewKB(filepath.Join(dir, "kb")),
			Limits: ops.DefaultLimits(), Profile: "daily", Now: func() time.Time { return now }})
		if err != nil {
			t.Fatal(err)
		}
		r := registry{}
		svc.Register(r)
		return r
	}
	s1, s2 := session(), session()

	b, isErr := call(t, s1, "ops_get_briefing", map[string]any{"job": "daily"})
	if isErr {
		t.Fatalf("briefing: %v", b["error"])
	}
	runID := b["run_id"].(string)
	candID := b["todo"].([]any)[0].(map[string]any)["candidate_ids"].([]any)[0].(string)
	skip := map[string]any{"from_candidate": candID, "decision": "skip",
		"rationale": "Local ratio 0.9 and idle 40 days; waiting one more day."}

	res, isErr := call(t, s2, "ops_submit_proposal", map[string]any{"proposal": skip})
	if !isErr || !strings.Contains(res["error"].(string), "pass run_id") {
		t.Fatalf("a session without a run must ask for run_id: %v", res)
	}
	res, isErr = call(t, s2, "ops_submit_proposal", map[string]any{"proposal": skip, "run_id": runID})
	if isErr {
		t.Fatalf("submit on the second session: %v", res["error"])
	}
	max := ops.DefaultLimits().MaxProposals(ops.JobDaily)
	if left, _ := res["proposals_left"].(float64); int(left) != max-1 {
		t.Fatalf("proposals_left %v, want %d", res["proposals_left"], max-1)
	}
	if n := q.CountSubmitted(runID, 0); n != 1 {
		t.Fatalf("the run's count must be shared by both sessions, got %d", n)
	}

	res, isErr = call(t, s2, "ops_end_run", map[string]any{"run_id": runID, "summary": "Skipped one candidate."})
	if isErr {
		t.Fatalf("end run on the second session: %v", res["error"])
	}
	if _, ok := q.LoadOpenRun(runID, now); ok {
		t.Fatal("the run must be closed after ops_end_run")
	}
	if r := q.LastRun("daily"); r == nil || r.RunID != runID {
		t.Fatalf("run record: %+v", r)
	}
	res, isErr = call(t, s2, "ops_submit_proposal", map[string]any{"proposal": skip, "run_id": runID})
	if !isErr || !strings.Contains(res["error"].(string), "not an open run") {
		t.Fatalf("an ended run cannot take proposals: %v", res)
	}
}
