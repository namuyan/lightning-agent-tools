package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

// Node is what the executor needs from lnd.
type Node interface {
	CurrentPolicy(ctx context.Context, chanID string) (CurrentPolicy, error)
	ApplyPolicy(ctx context.Context, cur CurrentPolicy, p ops.Proposal) error
}

// Executor processes the proposal queue.
type Executor struct {
	G            Guardrails
	Store        *ops.Store
	Queue        *ops.Queue
	ApprovalsDir string
	HaltFile     string
	Node         Node
	Now          func() time.Time
	Logf         func(format string, a ...any)
}

// Report summarises one run.
type Report struct {
	Halted    bool           `json:"halted"`
	DryRun    bool           `json:"dry_run"`
	Processed int            `json:"processed"`
	Verdicts  map[string]int `json:"verdicts"`
	Errors    []string       `json:"errors,omitempty"`
}

func (e *Executor) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Executor) logf(format string, a ...any) {
	if e.Logf != nil {
		e.Logf(format, a...)
	}
}

// Halted reports whether the HALT file exists.
func (e *Executor) Halted() bool {
	if e.HaltFile == "" {
		return false
	}
	_, err := os.Stat(e.HaltFile)
	return err == nil
}

// Halt creates the HALT file with a reason.
func (e *Executor) Halt(reason string) error {
	if e.HaltFile == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(e.HaltFile), 0o750); err != nil {
		return err
	}
	msg := fmt.Sprintf("%s executor: %s\n", e.now().UTC().Format(time.RFC3339), reason)
	return os.WriteFile(e.HaltFile, []byte(msg), 0o640)
}

func (e *Executor) ledger(p ops.Proposal, verdict, reason, detail string) {
	err := e.Store.InsertLedger(ops.LedgerEntry{
		TS: e.now().Unix(), ProposalID: p.ID, Type: p.Type, ChanID: p.Target.ChanID,
		Verdict: verdict, Reason: reason, Detail: detail,
	}, 0)
	if err != nil {
		e.logf("ledger write failed for %s: %v", p.ID, err)
	}
	e.logf("%s %s %s chan=%s: %s", verdict, p.ID, p.Type, p.Target.ChanID, reason)
}

func (e *Executor) moveDone(p ops.Proposal) {
	src := filepath.Join(e.Queue.ProposalDir, p.ID+".json")
	dst := filepath.Join(e.Queue.ProposalDir, "done", p.ID+".json")
	_ = os.MkdirAll(filepath.Dir(dst), 0o750)
	if err := os.Rename(src, dst); err != nil {
		e.logf("could not move %s to done/: %v", p.ID, err)
	}
}

func (e *Executor) lastChange(chanID string) time.Time {
	ts, ok := e.Store.LastPolicyChange(chanID, e.G.DryRun)
	if !ok {
		return time.Time{}
	}
	return time.Unix(ts, 0)
}

func describe(p ops.Proposal) string {
	b, _ := json.Marshal(p.Action)
	return string(b)
}

// RunOnce processes every queued proposal once.
func (e *Executor) RunOnce(ctx context.Context) (Report, error) {
	rep := Report{DryRun: e.G.DryRun, Verdicts: map[string]int{}}
	if e.Halted() {
		rep.Halted = true
		return rep, nil
	}
	pending, err := e.Queue.PendingProposals()
	if err != nil {
		return rep, err
	}
	execErrors := 0
	for _, p := range pending {
		if e.Halted() {
			rep.Halted = true
			break
		}
		rep.Processed++
		verdict := e.process(ctx, p, &execErrors)
		rep.Verdicts[verdict]++
		e.moveDone(p)
		if e.G.HaltAfterErrors > 0 && execErrors >= e.G.HaltAfterErrors {
			reason := fmt.Sprintf("%d execution errors in one run", execErrors)
			rep.Errors = append(rep.Errors, reason)
			if err := e.Halt(reason); err != nil {
				rep.Errors = append(rep.Errors, "could not write HALT: "+err.Error())
			}
			rep.Halted = true
			break
		}
	}
	return rep, nil
}

func (e *Executor) process(ctx context.Context, p ops.Proposal, execErrors *int) string {
	now := e.now()
	var cur CurrentPolicy
	if p.Decision != ops.DecisionSkip && IsPolicyAction(p.Type) {
		c, err := e.Node.CurrentPolicy(ctx, p.Target.ChanID)
		if err != nil {
			e.ledger(p, "error", "could not read current policy", err.Error())
			*execErrors++
			return "error"
		}
		cur = c
	}
	d := e.G.Evaluate(p, cur, e.lastChange(p.Target.ChanID), now)
	switch d.Verdict {
	case VerdictSkip:
		e.ledger(p, "skipped", p.Rationale, "")
		return "skipped"
	case VerdictReject:
		e.ledger(p, "rejected", d.Reason, describe(p))
		return "rejected"
	case VerdictApproval:
		path := filepath.Join(e.ApprovalsDir, "pending", p.ID+".json")
		if err := ops.WriteJSON(path, p, 0o640); err != nil {
			e.ledger(p, "error", "could not queue for approval", err.Error())
			return "error"
		}
		e.ledger(p, "pending_approval", d.Reason, describe(p))
		return "pending_approval"
	}
	return e.apply(ctx, p, cur, execErrors)
}

func (e *Executor) apply(ctx context.Context, p ops.Proposal, cur CurrentPolicy, execErrors *int) string {
	before := fmt.Sprintf("before fee=%d inbound=%d max_htlc_msat=%d", cur.FeePPM, cur.InboundFeePPM, cur.MaxHTLCMsat)
	if e.G.DryRun {
		e.ledger(p, "dry_run", "within guardrails (dry-run, not applied)", before+" → "+describe(p))
		return "dry_run"
	}
	if err := e.Node.ApplyPolicy(ctx, cur, p); err != nil {
		*execErrors++
		e.ledger(p, "error", "lnd rejected the update", err.Error())
		return "error"
	}
	e.ledger(p, "executed", "within guardrails", before+" → "+describe(p))
	return "executed"
}

// Approve executes (or records) a proposal waiting for approval. Only the
// human runs this, as the executor user, from a terminal.
func (e *Executor) Approve(ctx context.Context, id string) (string, error) {
	src := filepath.Join(e.ApprovalsDir, "pending", id+".json")
	var p ops.Proposal
	if err := ops.ReadJSON(src, &p); err != nil {
		return "", fmt.Errorf("no pending approval %s: %w", id, err)
	}
	if e.Halted() {
		return "", fmt.Errorf("HALT is set; remove %s first", e.HaltFile)
	}
	result := "approved"
	if IsPolicyAction(p.Type) {
		cur, err := e.Node.CurrentPolicy(ctx, p.Target.ChanID)
		if err != nil {
			return "", err
		}
		g := e.G
		g.ApprovalActions = nil
		g.AutoActions = []string{p.Type}
		if d := g.Evaluate(p, cur, time.Time{}, e.now()); d.Verdict != VerdictAuto {
			return "", fmt.Errorf("approval refused by guardrails: %s", d.Reason)
		}
		var n int
		result = e.apply(ctx, p, cur, &n)
	} else {
		e.ledger(p, "approved", "approved by human; execute manually (no automatic executor for "+p.Type+" yet)", describe(p))
	}
	dst := filepath.Join(e.ApprovalsDir, "done", id+".json")
	_ = os.MkdirAll(filepath.Dir(dst), 0o750)
	return result, os.Rename(src, dst)
}

// Reject records a human rejection with a reason the agent will see.
func (e *Executor) Reject(id, reason string) error {
	src := filepath.Join(e.ApprovalsDir, "pending", id+".json")
	var p ops.Proposal
	if err := ops.ReadJSON(src, &p); err != nil {
		return fmt.Errorf("no pending approval %s: %w", id, err)
	}
	e.ledger(p, "human_rejected", reason, describe(p))
	dst := filepath.Join(e.ApprovalsDir, "done", id+".json")
	_ = os.MkdirAll(filepath.Dir(dst), 0o750)
	return os.Rename(src, dst)
}

// ListPending returns proposals waiting for approval.
func (e *Executor) ListPending() ([]ops.Proposal, error) {
	q := &ops.Queue{ProposalDir: filepath.Join(e.ApprovalsDir, "pending")}
	return q.PendingProposals()
}
