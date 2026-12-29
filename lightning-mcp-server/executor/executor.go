package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

// Node is what the executor needs from lnd for policy changes.
type Node interface {
	CurrentPolicy(ctx context.Context, chanID string) (CurrentPolicy, error)
	ApplyPolicy(ctx context.Context, cur CurrentPolicy, p ops.Proposal) error
}

// ChannelOps opens and cooperatively closes channels (approval only).
type ChannelOps interface {
	OpenChannel(ctx context.Context, pubkey string, amountSat, satPerVB int64) (txid string, feeSat int64, err error)
	CloseChannel(ctx context.Context, channelPoint string, satPerVB int64) (txid string, err error)
}

// Rebalancer runs a circular rebalance.
type Rebalancer interface {
	// Quote prices the cheapest known route without sending anything.
	Quote(ctx context.Context, fromChan, toChan string, amountSat int64) (ppm int64, err error)
	// Rebalance pays. reserve is called with the payment hash right before
	// the payment is sent; if it fails, nothing is sent. The error is
	// ErrRebalanceFailed, ErrRebalanceInFlight or a fault before paying.
	Rebalance(ctx context.Context, fromChan, toChan string, amountSat, maxFeePPM int64,
		reserve func(hash string) error) (RebalanceResult, error)
}

// RebalanceResult is a payment's hash and, when it succeeded, its parts.
type RebalanceResult struct {
	Hash  string
	Parts []ops.RebalancePart
}

// RebalanceNode reads the live state of a channel for the rebalance limits.
type RebalanceNode interface {
	RebalanceSide(ctx context.Context, chanID string) (RebalanceSide, error)
}

// LoopOps runs Loop swaps (see loop.go).
type LoopOps interface {
	LoopOut(ctx context.Context, chanID string, amountSat, maxCostSat int64, label string) (swapID string, expectedCost int64, err error)
	LoopIn(ctx context.Context, chanID, lastHop string, amountSat, maxCostSat int64, label string) (swapID string, expectedCost int64, err error)
}

// Executor processes the proposal queue.
type Executor struct {
	G            Guardrails
	Store        *ops.Store
	Queue        *ops.Queue
	ApprovalsDir string
	HaltFile     string
	Node         Node
	Channels     ChannelOps // optional
	Rebalancer   Rebalancer // optional
	Prober       Prober     // optional
	Loop         LoopOps    // optional
	// MaintenanceFile marks planned downtime: no probes while it exists.
	MaintenanceFile string
	// Flags, when set, receives notifications for the human (written into
	// <state>/flags, picked up by `notify watch`).
	Flags *ops.Queue
	// FeePolicyFile is where the approved fee policy is stored (IMPL 17).
	FeePolicyFile string
	Now           func() time.Time
	Logf          func(format string, a ...any)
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

func (e *Executor) notify(severity, subject, details string) {
	if e.Flags == nil {
		return
	}
	if _, err := e.Flags.SaveFlag(ops.Flag{TS: e.now().UTC(), Subject: subject, Details: details,
		Severity: severity, Source: "executor"}); err != nil {
		e.logf("notify failed: %v", err)
	}
}

// notifyApproval writes the "approval needed" flag (Japanese text). The
// proposal id lets the notifier offer approve/reject buttons on Telegram.
func (e *Executor) notifyApproval(p ops.Proposal, reason string, risk ops.Risk) {
	if e.Flags == nil {
		return
	}
	details := ops.ChallengeHeadJA(p, false) + ops.ApprovalTextJA(p, reason, &risk) +
		"\n\nボタンが使えないとき: /approve " + p.ID + "　/reject " + p.ID + " <理由>" +
		"\n（サーバーで: lnops execute approve " + p.ID + "）"
	if _, err := e.Flags.SaveFlag(ops.Flag{TS: e.now().UTC(), Subject: "承認待ち: " + ops.ActionLabelJA(p.Type) + " " + p.ID,
		Details: details, Severity: "warning", Source: "executor", ProposalID: p.ID}); err != nil {
		e.logf("notify failed: %v", err)
	}
}

// notifyOwnRefused tells the owner that a proposal he wrote himself did not
// reach the approval step. The agent sees its own rejections in the briefing.
func (e *Executor) notifyOwnRefused(p ops.Proposal, reason string) {
	if p.Source != "human" {
		return
	}
	e.notify("warning", "あなたの提案は受け付けられませんでした: "+p.ID,
		"承認待ちには入っていません。直してもう一度出してください。\n理由: "+reason)
}

// notifyFeePolicyApproval is notifyApproval for fee policy proposals.
func (e *Executor) notifyFeePolicyApproval(p ops.Proposal, pol ops.FeePolicy, sims []ops.FeeSim, risk ops.Risk, reason string) {
	if e.Flags == nil {
		return
	}
	warn := ""
	cur, _ := e.currentFeePolicy()
	for _, h := range pol.HiddenBands(cur.Policy) {
		warn += "\n" + h.TextJA()
	}
	if warn != "" {
		warn = "\n" + warn
	}
	details := ops.ChallengeHeadJA(p, !e.G.FeeDryRun()) + FeePolicyApprovalTextJA(p, pol, sims, risk, reason) + warn +
		"\n\nボタンが使えないとき: /approve " + p.ID + "　/reject " + p.ID + " <理由>"
	if _, err := e.Flags.SaveFlag(ops.Flag{TS: e.now().UTC(), Subject: "承認待ち: 手数料の表 " + p.ID,
		Details: details, Severity: "warning", Source: "executor", ProposalID: p.ID}); err != nil {
		e.logf("notify failed: %v", err)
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
	e.notify("critical", "HALT set by executor", reason)
	return os.WriteFile(e.HaltFile, []byte(msg), 0o640)
}

// originOf tells whose liquidity cost a proposal causes: the owner's when
// the owner wrote it (source "human"), otherwise the agent's.
func originOf(p ops.Proposal) string {
	if p.Source == "human" {
		return ops.OriginOwner
	}
	return ops.OriginAgent
}

func (e *Executor) ledger(p ops.Proposal, verdict, reason, detail string, amount, cost int64) {
	err := e.Store.InsertLedger(ops.LedgerEntry{
		TS: e.now().Unix(), ProposalID: p.ID, Type: p.Type, ChanID: ChanOf(p),
		Verdict: verdict, Reason: reason, CostSat: cost, Detail: detail,
	}, amount)
	if err != nil {
		e.logf("ledger write failed for %s: %v", p.ID, err)
	}
	// The prediction opens when the proposal takes effect (executed or
	// skipped) and is voided when it never does (dry_run, rejected, error).
	if err := e.Store.TrackPrediction(p, verdict, e.now().Unix()); err != nil {
		e.logf("prediction write failed for %s: %v", p.ID, err)
	}
	e.logf("%s %s %s chan=%s: %s", verdict, p.ID, p.Type, ChanOf(p), reason)
}

func (e *Executor) moveDone(p ops.Proposal) {
	src := filepath.Join(e.Queue.ProposalDir, p.ID+".json")
	dst := filepath.Join(e.Queue.ProposalDir, "done", p.ID+".json")
	_ = os.MkdirAll(filepath.Dir(dst), 0o750)
	if err := os.Rename(src, dst); err != nil {
		e.logf("could not move %s to done/: %v", p.ID, err)
	}
}

func describe(p ops.Proposal) string {
	b, _ := json.Marshal(p.Action)
	return string(b)
}

// context builds the EvalContext for a proposal from lnd and ops.db.
func (e *Executor) context(ctx context.Context, p ops.Proposal) (EvalContext, error) {
	ec := EvalContext{Now: e.now()}
	if p.Decision == ops.DecisionSkip {
		return ec, nil
	}
	if p.Type == ops.ActionFeePolicyUpdate {
		err := e.feePolicyContext(ctx, &ec)
		return ec, err
	}
	chanID := ChanOf(p)
	var err error
	if p.Type == ops.ActionFeeUpdate || p.Type == ops.ActionExperimentStart {
		_, ec.FeePolicyActive = e.currentFeePolicy()
	}
	if ec.Budget, err = e.Store.Budget(e.G.Limits.FixedMarginSat); err != nil {
		return ec, err
	}
	ec.LoopTerms = e.Store.GetLoopTerms()
	if ab, err := e.Store.ABGroups(); err == nil {
		ec.ABGroup = ab[chanID].Group
		if p.Type == ops.ActionRebalance {
			ec.FromABGroup = ab[strAct(p, "from_chan")].Group
		}
	}
	if _, health, err := e.Store.LatestHealth(); err == nil {
		if h, ok := health[chanID]; ok {
			ec.Health, ec.Important = h.Result.Label, h.Metrics.Important
		}
	}
	needCur := IsPolicyAction(p.Type) || p.Type == ops.ActionExperimentStart || p.Type == ops.ActionCloseChannel
	if needCur {
		if ec.Cur, err = e.Node.CurrentPolicy(ctx, chanID); err != nil {
			return ec, fmt.Errorf("read policy of %s: %w", chanID, err)
		}
		if ts, ok := e.Store.LastPolicyChange(chanID, e.G.DryRun); ok {
			ec.LastChange = time.Unix(ts, 0)
		}
	}
	if p.Type == ops.ActionRebalance {
		if err := e.rebalanceContext(ctx, p, &ec); err != nil {
			return ec, err
		}
	}
	if p.Type == ops.ActionExperimentStart || p.Type == ops.ActionExperimentStop {
		if x, ok := e.Store.ExperimentByID(strAct(p, "exp_id")); ok {
			ec.Experiment = &x
		}
		running, _ := e.Store.Experiments("running")
		ec.RunningExperiments = len(running)
		for _, r := range running {
			if r.ChanID == chanID {
				ec.ChanHasExperiment = true
			}
		}
	}
	return ec, nil
}

// RunOnce processes every queued proposal once.
func (e *Executor) RunOnce(ctx context.Context) (Report, error) {
	rep := Report{DryRun: e.G.DryRun, Verdicts: map[string]int{}}
	if e.Halted() {
		rep.Halted = true
		return rep, nil
	}
	e.dropChallenges()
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

const challengeOver = "challenge proposals exist only during dry-run, which has ended"

// dropChallenges takes challenge proposals that still wait for approval out
// of the queue once dry-run has ended: approving one would now act for real.
func (e *Executor) dropChallenges() {
	if e.G.DryRun {
		return
	}
	ps, err := e.ListPending()
	if err != nil {
		e.logf("list pending approvals: %v", err)
		return
	}
	for _, p := range ps {
		if !p.Challenge {
			continue
		}
		dst := filepath.Join(e.ApprovalsDir, "done", p.ID+".json")
		_ = os.MkdirAll(filepath.Dir(dst), 0o750)
		if err := os.Rename(filepath.Join(e.ApprovalsDir, "pending", p.ID+".json"), dst); err != nil {
			e.logf("could not drop %s: %v", p.ID, err)
			continue
		}
		e.ledger(p, "rejected", challengeOver, describe(p), 0, 0)
	}
}

func (e *Executor) process(ctx context.Context, p ops.Proposal, execErrors *int) string {
	ec, err := e.context(ctx, p)
	if err != nil {
		e.ledger(p, "error", "could not evaluate", err.Error(), 0, 0)
		e.notifyOwnRefused(p, err.Error())
		*execErrors++
		return "error"
	}
	ec.Advisory = p.RequireApproval
	d, risk := e.G.EvaluateRisk(p, ec)
	if p.Challenge && !e.G.DryRun && d.Verdict != VerdictSkip {
		d = Decision{VerdictReject, challengeOver}
	}
	if d.Verdict == VerdictAuto && (p.RequireApproval || p.Challenge) {
		d = Decision{VerdictApproval, "remote agent: every proposal needs human approval (" + d.Reason + ")"}
	}
	switch d.Verdict {
	case VerdictSkip:
		e.ledger(p, "skipped", p.Rationale, strings.Join(p.Alternatives, " | "), 0, 0)
		return "skipped"
	case VerdictReject:
		e.ledger(p, "rejected", d.Reason, describe(p), 0, 0)
		e.notifyOwnRefused(p, d.Reason)
		return "rejected"
	case VerdictApproval:
		path := filepath.Join(e.ApprovalsDir, "pending", p.ID+".json")
		if err := ops.WriteJSON(path, p, 0o640); err != nil {
			e.ledger(p, "error", "could not queue for approval", err.Error(), 0, 0)
			return "error"
		}
		if p.Type == ops.ActionFeePolicyUpdate {
			_, pol, sims := e.G.evalFeePolicy(p, ec, &ops.Risk{})
			e.ledger(p, "pending_approval", d.Reason, "policy "+pol.SHA()+" | "+risk.Text(), 0, 0)
			e.notifyFeePolicyApproval(p, pol, sims, risk, d.Reason)
			return "pending_approval"
		}
		e.ledger(p, "pending_approval", d.Reason, describe(p)+" | "+risk.Text(), 0, 0)
		e.notifyApproval(p, d.Reason, risk)
		return "pending_approval"
	}
	return e.apply(ctx, p, ec, execErrors)
}

// apply executes an approved-or-automatic proposal (or records a dry run).
func (e *Executor) apply(ctx context.Context, p ops.Proposal, ec EvalContext, execErrors *int) string {
	if p.Type == ops.ActionFeePolicyUpdate {
		return e.applyFeePolicy(p)
	}
	if e.G.DryRun {
		e.ledger(p, "dry_run", "within guardrails (dry-run, not applied)", e.before(ec)+" → "+describe(p), 0, 0)
		return "dry_run"
	}
	fail := func(reason string, err error) string {
		*execErrors++
		e.ledger(p, "error", reason, err.Error(), 0, 0)
		e.notify("warning", "Execution failed: "+p.Type+" "+p.ID, reason+": "+err.Error())
		return "error"
	}
	label := "lnops:" + p.ID
	switch p.Type {
	case ops.ActionFeeUpdate, ops.ActionInboundFeeUpdate, ops.ActionMaxHTLCUpdate:
		if err := e.Node.ApplyPolicy(ctx, ec.Cur, p); err != nil {
			return fail("lnd rejected the update", err)
		}
		e.ledger(p, "executed", "within guardrails", e.before(ec)+" → "+describe(p), 0, 0)

	case ops.ActionRebalance:
		if e.Rebalancer == nil {
			return fail("no rebalancer configured", fmt.Errorf("rebalance.macaroon is missing: run deploy/docker/setup-host.sh, then docker compose up -d"))
		}
		return e.applyRebalance(ctx, p, ec, fail)

	case ops.ActionLoopOut, ops.ActionLoopIn:
		if e.Loop == nil {
			return fail("no loop client configured", fmt.Errorf("pass --loop-tlscert and --loop-macaroon"))
		}
		amt, _, _ := num(p.Action, "amount_sat")
		maxCost, _, _ := num(p.Action, "max_cost_sat")
		maxCost = min64(maxCost, ec.Budget.RemainingSat)
		var id string
		var exp int64
		var err error
		if p.Type == ops.ActionLoopOut {
			id, exp, err = e.Loop.LoopOut(ctx, strAct(p, "chan_id"), amt, maxCost, label)
		} else {
			id, exp, err = e.Loop.LoopIn(ctx, strAct(p, "chan_id"), strAct(p, "last_hop"), amt, maxCost, label)
		}
		if err != nil {
			return fail("loop swap not started", err)
		}
		_, _ = e.Store.UpsertLiquidityCost(ops.LiquidityCost{Origin: originOf(p), Ref: "loop:" + id, TS: e.now().Unix(), Kind: p.Type,
			ChanID: strAct(p, "chan_id"), AmountSat: amt, CostSat: exp, Estimated: true, Detail: "quote at start"})
		e.ledger(p, "executed", "swap started", "swap_id="+id, amt, exp)
		e.notify("info", "Loop swap started: "+p.ID, fmt.Sprintf("%s %d sat, expected cost %d sat, swap %s", p.Type, amt, exp, id))

	case ops.ActionOpenChannel:
		if e.Channels == nil {
			return fail("channel operations not configured", fmt.Errorf("no channel client"))
		}
		amt, _, _ := num(p.Action, "amount_sat")
		satvb, _, _ := num(p.Action, "sat_per_vbyte")
		txid, fee, err := e.Channels.OpenChannel(ctx, strAct(p, "peer_pubkey"), amt, satvb)
		if err != nil {
			return fail("open failed", err)
		}
		est := fee <= 0
		if est {
			fee = satvb * openTxVBytes
		}
		_, _ = e.Store.UpsertLiquidityCost(ops.LiquidityCost{Origin: originOf(p), Ref: "open:" + txid, TS: e.now().Unix(), Kind: "open",
			AmountSat: amt, CostSat: fee, Estimated: est, Detail: strAct(p, "peer_pubkey")})
		e.ledger(p, "executed", "channel funding published", "txid="+txid, amt, fee)
		e.notify("info", "Channel opened: "+p.ID, fmt.Sprintf("%d sat to %s, txid %s", amt, strAct(p, "peer_pubkey"), txid))

	case ops.ActionCloseChannel:
		if e.Channels == nil {
			return fail("channel operations not configured", fmt.Errorf("no channel client"))
		}
		satvb, _, _ := num(p.Action, "sat_per_vbyte")
		txid, err := e.Channels.CloseChannel(ctx, ec.Cur.ChannelPoint, satvb)
		if err != nil {
			return fail("close failed", err)
		}
		_, _ = e.Store.UpsertLiquidityCost(ops.LiquidityCost{Origin: originOf(p), Ref: "close:" + txid, TS: e.now().Unix(), Kind: "close",
			ChanID: strAct(p, "chan_id"), CostSat: satvb * closeTxVBytes, Estimated: true, Detail: "estimate"})
		e.ledger(p, "executed", "cooperative close published", "txid="+txid, 0, satvb*closeTxVBytes)
		e.notify("info", "Channel closed: "+p.ID, fmt.Sprintf("chan %s, txid %s", strAct(p, "chan_id"), txid))

	case ops.ActionExperimentStart:
		return e.startExperiment(ctx, p, ec, fail)
	case ops.ActionExperimentStop:
		return e.stopExperiment(ctx, p, ec, fail)
	default:
		return fail("no executor", fmt.Errorf("type %s", p.Type))
	}
	return "executed"
}

func (e *Executor) before(ec EvalContext) string {
	if !ec.Cur.Known {
		return "before -"
	}
	return fmt.Sprintf("before fee=%d inbound=%d max_htlc_msat=%d", ec.Cur.FeePPM, ec.Cur.InboundFeePPM, ec.Cur.MaxHTLCMsat)
}

func tail(s string) string {
	if len(s) > 600 {
		return "..." + s[len(s)-600:]
	}
	return s
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// Baseline is the policy saved when an experiment starts.
type Baseline struct {
	FeePPM        int64 `json:"fee_ppm"`
	BaseFeeMsat   int64 `json:"base_fee_msat"`
	InboundFeePPM int64 `json:"inbound_fee_ppm"`
	MaxHTLCMsat   int64 `json:"max_htlc_msat"`
}

func (e *Executor) startExperiment(ctx context.Context, p ops.Proposal, ec EvalContext,
	fail func(string, error) string) string {

	q, err := ExperimentPolicyProposal(p)
	if err != nil {
		return fail("bad experiment", err)
	}
	if err := e.Node.ApplyPolicy(ctx, ec.Cur, q); err != nil {
		return fail("could not apply the intervention", err)
	}
	base, _ := json.Marshal(Baseline{FeePPM: ec.Cur.FeePPM, BaseFeeMsat: ec.Cur.BaseFeeMsat,
		InboundFeePPM: ec.Cur.InboundFeePPM, MaxHTLCMsat: ec.Cur.MaxHTLCMsat})
	days, _, _ := num(p.Action, "days")
	value, _, _ := num(p.Action, "value")
	id := strAct(p, "exp_id")
	kb := strAct(p, "kb_path")
	if kb == "" {
		kb = "experiments/" + id + ".md"
	}
	purpose := strAct(p, "purpose")
	if purpose == "" {
		purpose = "normal"
	}
	now := e.now()
	x := ops.Experiment{ID: id, Status: "running", Purpose: purpose, ChanID: strAct(p, "chan_id"),
		Title: strAct(p, "title"), StartDate: now.Format("2006-01-02"),
		EndDate: now.AddDate(0, 0, int(days)).Format("2006-01-02"), KBPath: kb,
		Variable: strAct(p, "variable"), Value: value, Baseline: string(base)}
	if err := e.Store.InsertExperiment(x, now); err != nil {
		return fail("intervention applied but experiment not recorded", err)
	}
	e.ledger(p, "executed", "experiment started", e.before(ec)+" → "+describe(q), 0, 0)
	e.notify("info", "Experiment started: "+id, fmt.Sprintf("%s on %s: %s=%d until %s", x.Title, x.ChanID, x.Variable, value, x.EndDate))
	return "executed"
}

func (e *Executor) stopExperiment(ctx context.Context, p ops.Proposal, ec EvalContext,
	fail func(string, error) string) string {

	x := ec.Experiment
	revert := boolAct(p, "revert", x.StopConditionMet)
	detail := "no revert"
	if revert && x.Baseline != "" {
		var b Baseline
		if err := json.Unmarshal([]byte(x.Baseline), &b); err != nil {
			return fail("baseline unreadable", err)
		}
		cur, err := e.Node.CurrentPolicy(ctx, x.ChanID)
		if err != nil {
			return fail("could not read policy to revert", err)
		}
		// Reverting to the pre-experiment policy is a safety action: it is
		// exempt from step and interval limits but must stay within the
		// absolute fee bounds.
		l := e.G.Limits
		if b.FeePPM < l.FeeMinPPM || b.FeePPM > l.FeeMaxPPM || b.InboundFeePPM > 0 || b.InboundFeePPM < l.InboundMinPPM {
			return fail("baseline outside absolute bounds; revert by hand", fmt.Errorf("%+v", b))
		}
		rp := p
		rp.Action = map[string]any{"fee_ppm": float64(b.FeePPM), "base_fee_msat": float64(b.BaseFeeMsat),
			"inbound_fee_ppm": float64(b.InboundFeePPM), "max_htlc_msat": float64(b.MaxHTLCMsat)}
		if err := e.Node.ApplyPolicy(ctx, cur, rp); err != nil {
			return fail("revert failed", err)
		}
		detail = "reverted to " + x.Baseline
	}
	status := "stopped"
	if c := strAct(p, "conclusion"); c != "" {
		status = "concluded"
	}
	if err := e.Store.FinishExperiment(x.ID, status, strAct(p, "reason"), strAct(p, "conclusion")); err != nil {
		return fail("experiment not updated", err)
	}
	e.ledger(p, "executed", "experiment "+status, detail, 0, 0)
	e.notify("info", "Experiment "+status+": "+x.ID, strAct(p, "reason")+" ("+detail+")")
	return "executed"
}

// Approve executes a proposal waiting for approval. Only the human runs this
// (CLI as the executor user, or the Telegram command handler).
func (e *Executor) Approve(ctx context.Context, id string) (string, error) {
	src := filepath.Join(e.ApprovalsDir, "pending", id+".json")
	var p ops.Proposal
	if err := ops.ReadJSON(src, &p); err != nil {
		return "", fmt.Errorf("no pending approval %s: %w", id, err)
	}
	if e.Halted() {
		return "", fmt.Errorf("HALT is set; remove %s first", e.HaltFile)
	}
	if p.Challenge && !e.G.DryRun {
		return "", fmt.Errorf("挑戦枠の提案は dry-run 中だけのものです。dry-run が終わったので承認できません（次の execute run で自動的に片づきます）")
	}
	ec, err := e.context(ctx, p)
	if err != nil {
		return "", err
	}
	g := e.G
	g.ApprovalActions = nil
	g.AutoActions = []string{p.Type}
	// The owner approves: guide limits are warnings, absolute limits hold.
	ec.Advisory = true
	if d, _ := g.EvaluateRisk(p, ec); d.Verdict != VerdictAuto && d.Verdict != VerdictApproval {
		return "", fmt.Errorf("approval refused by guardrails (state changed since queued): %s", d.Reason)
	}
	// Take the file out of pending first: a payment can run for minutes, and
	// a second approval in the meantime must find nothing to approve.
	dst := filepath.Join(e.ApprovalsDir, "done", id+".json")
	_ = os.MkdirAll(filepath.Dir(dst), 0o750)
	if err := os.Rename(src, dst); err != nil {
		return "", err
	}
	var n int
	return e.apply(ctx, p, ec, &n), nil
}

// Reject records a human rejection with a reason the agent will see.
func (e *Executor) Reject(id, reason string) error {
	src := filepath.Join(e.ApprovalsDir, "pending", id+".json")
	var p ops.Proposal
	if err := ops.ReadJSON(src, &p); err != nil {
		return fmt.Errorf("no pending approval %s: %w", id, err)
	}
	e.ledger(p, "human_rejected", reason, describe(p), 0, 0)
	dst := filepath.Join(e.ApprovalsDir, "done", id+".json")
	_ = os.MkdirAll(filepath.Dir(dst), 0o750)
	return os.Rename(src, dst)
}

// ListPending returns proposals waiting for approval.
func (e *Executor) ListPending() ([]ops.Proposal, error) {
	q := &ops.Queue{ProposalDir: filepath.Join(e.ApprovalsDir, "pending")}
	return q.PendingProposals()
}
