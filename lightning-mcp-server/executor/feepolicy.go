package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightningnetwork/lnd/lnrpc"
)

// Fee policy (IMPL 17): approval and storage of the band table, and the
// charge-lnd run.

// currentFeePolicySHA returns the sha of the stored policy, or "none".
func (e *Executor) currentFeePolicy() (ops.FeePolicyRecord, bool) {
	rec, ok, err := ops.LoadFeePolicy(e.FeePolicyFile)
	if err != nil {
		e.logf("fee policy: %v", err)
		return rec, false
	}
	return rec, ok
}

// FeePolicySHAOrNone is what a proposal records as the policy it replaces.
func FeePolicySHAOrNone(rec ops.FeePolicyRecord, ok bool) string {
	if !ok {
		return "none"
	}
	return rec.SHA
}

func (g Guardrails) evalFeePolicy(p ops.Proposal, ec EvalContext, risk *ops.Risk) (Decision, ops.FeePolicy, []ops.FeeSim) {
	pol, err := ops.ParseFeePolicy(p.Action["policy"])
	if err != nil {
		return reject("%s", err), pol, nil
	}
	open := map[string]bool{}
	for _, c := range ec.FeeChannels {
		open[c.ChanID] = true
	}
	if err := pol.Validate(g.Limits, open); err != nil {
		return reject("fee policy: %s", err), pol, nil
	}
	if rec, _ := p.Current["policy_sha"].(string); rec != ec.FeePolicySHA {
		return reject("stale proposal: the fee policy changed after the proposal was made (it replaced %q, the current one is %q)",
			rec, ec.FeePolicySHA), pol, nil
	}
	sims := pol.Simulate(ec.FeeChannels)
	*risk = ops.FeePolicyRisk(sims, ec.FeePolicyChangedAt, ec.Now, g.Limits)
	if risk.Exceeded() && !ec.Advisory {
		return reject("%s", risk.First()), pol, sims
	}
	return Decision{VerdictApproval, "fee policy changes always need the owner's approval"}, pol, sims
}

// feeChannels lists our open channels from lnd, so that a channel opened
// minutes ago (not in ops.db until the next collect) can get an override.
// Without lnd it falls back to ops.db.
func (e *Executor) feeChannels(ctx context.Context) ([]ops.FeeChannel, error) {
	if n, ok := e.Node.(FeeNode); ok {
		chs, err := n.FeeChannels(ctx)
		if err == nil {
			ops.MarkFeeIgnores(chs, e.Store.FeeIgnores())
			return chs, nil
		}
		e.logf("fee policy: list channels from lnd: %v (using ops.db)", err)
	}
	return e.Store.FeeChannels()
}

// feePolicyContext fills the evaluation context of a fee policy proposal.
func (e *Executor) feePolicyContext(ctx context.Context, ec *EvalContext) error {
	chs, err := e.feeChannels(ctx)
	if err != nil {
		return err
	}
	ec.FeeChannels = chs
	rec, ok := e.currentFeePolicy()
	ec.FeePolicySHA = FeePolicySHAOrNone(rec, ok)
	if ts, ok := e.Store.LastFeePolicyChange(); ok {
		ec.FeePolicyChangedAt = time.Unix(ts, 0)
	}
	return nil
}

// FeePolicyStateFile is the agent-readable copy of the approved policy.
func (e *Executor) feePolicyStateFile() string {
	if e.Flags == nil || e.Flags.StateDir == "" {
		return ""
	}
	return ops.FeePolicyStatePath(e.Flags.StateDir)
}

// applyFeePolicy stores an approved policy. charge-lnd applies it at its
// next run (in dry-run, charge-lnd only reports what it would change).
func (e *Executor) applyFeePolicy(p ops.Proposal) string {
	pol, err := ops.ParseFeePolicy(p.Action["policy"])
	if err != nil {
		e.ledger(p, "error", "fee policy unreadable", err.Error(), 0, 0)
		return "error"
	}
	if e.FeePolicyFile == "" {
		e.ledger(p, "error", "no fee policy file configured", "", 0, 0)
		return "error"
	}
	rec := ops.FeePolicyRecord{Policy: pol, SHA: pol.SHA(), ProposalID: p.ID, ApprovedAt: e.now().UTC()}
	if p.Source == "human" {
		rec.Source = "human"
	}
	if err := ops.WriteJSON(e.FeePolicyFile, rec, 0o640); err != nil {
		e.ledger(p, "error", "could not save the fee policy", err.Error(), 0, 0)
		return "error"
	}
	if sf := e.feePolicyStateFile(); sf != "" {
		if err := ops.WriteJSON(sf, rec, 0o640); err != nil {
			e.logf("fee policy: state copy not written: %v", err)
		}
	}
	verdict, reason := "executed", "fee policy saved; charge-lnd applies it at its next run"
	if e.G.FeeDryRun() {
		verdict, reason = "dry_run", "fee policy saved; charge-lnd runs in dry-run (reports only)"
	}
	e.ledger(p, verdict, reason, "policy "+rec.SHA, 0, 0)
	e.notify("info", "手数料の表を保存しました: "+p.ID,
		strings.Join(pol.TableJA(), "\n")+"\n\n次の charge-lnd の実行から使います（dry-run 中は変更内容の報告だけ）。")
	return verdict
}

// FeeChannels reads our open channels from lnd: balances and our fee.
func (n *LndNode) FeeChannels(ctx context.Context) ([]ops.FeeChannel, error) {
	lc, err := n.LN.ListChannels(ctx, &lnrpc.ListChannelsRequest{})
	if err != nil {
		return nil, err
	}
	out := make([]ops.FeeChannel, 0, len(lc.Channels))
	for _, ch := range lc.Channels {
		id := strconv.FormatUint(ch.ChanId, 10)
		c := ops.FeeChannel{ChanID: id, CapacitySat: ch.Capacity, LocalSat: ch.LocalBalance, RemoteSat: ch.RemoteBalance}
		if cp, err := n.CurrentPolicy(ctx, id); err == nil {
			c.FeePPM, c.Disabled = cp.FeePPM, cp.Disabled
		}
		out = append(out, c)
	}
	return out, nil
}

// Synced reports whether lnd is synced to the chain.
func (n *LndNode) Synced(ctx context.Context) (bool, error) {
	gi, err := n.LN.GetInfo(ctx, &lnrpc.GetInfoRequest{})
	if err != nil {
		return false, err
	}
	return gi.SyncedToChain, nil
}

// FeeNode is what the fee policy run needs from lnd.
type FeeNode interface {
	FeeChannels(ctx context.Context) ([]ops.FeeChannel, error)
	Synced(ctx context.Context) (bool, error)
}

// ChargeLnd runs charge-lnd; Run returns its combined output.
type ChargeLnd interface {
	Run(ctx context.Context, configPath string, check, dryRun bool) (string, error)
}

// ChargeLndCmd runs the charge-lnd program.
type ChargeLndCmd struct {
	Bin                     string // default "charge-lnd"
	GRPC, TLSCert, Macaroon string
	Timeout                 time.Duration
}

// Run implements ChargeLnd.
func (c ChargeLndCmd) Run(ctx context.Context, configPath string, check, dryRun bool) (string, error) {
	bin := c.Bin
	if bin == "" {
		bin = "charge-lnd"
	}
	to := c.Timeout
	if to == 0 {
		to = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, to)
	defer cancel()
	args := []string{"--grpc", c.GRPC, "--tlscert", c.TLSCert, "--macaroon", c.Macaroon, "-c", configPath}
	if check {
		args = append(args, "--check")
	}
	if dryRun {
		args = append(args, "--dry-run")
	}
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.Env = append(os.Environ(), "NO_COLOR=1", "TERM=dumb")
	err := cmd.Run()
	return out.String(), err
}

// FeePolicyRunner applies the approved policy with charge-lnd.
type FeePolicyRunner struct {
	E               *Executor
	Node            FeeNode
	Charge          ChargeLnd
	MaintenanceFile string
}

// applyDisabled sets the table's fee on the channels charge-lnd skipped
// because our policy is disabled. lnd keeps them disabled; only the fee
// changes.
func (r *FeePolicyRunner) applyDisabled(ctx context.Context, sims []ops.FeeSim, disabled map[string]bool) error {
	var errs []string
	for _, s := range sims {
		if !disabled[s.ChanID] || !s.Change {
			continue
		}
		cur, err := r.E.Node.CurrentPolicy(ctx, s.ChanID)
		if err == nil {
			err = r.E.Node.ApplyPolicy(ctx, cur, ops.Proposal{Type: ops.ActionFeeUpdate, Target: ops.Target{ChanID: s.ChanID},
				Action: map[string]any{"fee_ppm": s.FeeNew, "base_fee_msat": int64(0)}})
		}
		if err != nil {
			errs = append(errs, s.ChanID+": "+err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// Run performs one run and records it (ledger, state, notification).
func (r *FeePolicyRunner) Run(ctx context.Context) (ops.FeePolicyRun, error) {
	e := r.E
	run := ops.FeePolicyRun{At: e.now().UTC(), DryRun: e.G.FeeDryRun(), Changes: []ops.FeeSim{}}
	finish := func() (ops.FeePolicyRun, error) {
		r.save(run)
		return run, nil
	}
	if e.Halted() {
		run.Skipped = "HALT is set"
		return finish()
	}
	if r.MaintenanceFile != "" {
		if _, err := os.Stat(r.MaintenanceFile); err == nil {
			run.Skipped = "MAINTENANCE is set"
			return finish()
		}
	}
	rec, ok := e.currentFeePolicy()
	if !ok {
		run.Skipped = "no approved fee policy"
		return finish()
	}
	run.SHA = rec.SHA
	if err := rec.Policy.Validate(e.G.Limits, nil); err != nil {
		// The guardrails changed since the approval (e.g. a lower fee_max_ppm).
		run.Error = "stored fee policy no longer passes the guardrails: " + err.Error()
		e.notify("warning", "charge-lnd を実行しませんでした", "保存された手数料の表がガードレールに合いません:\n"+err.Error())
		return finish()
	}
	synced, err := r.Node.Synced(ctx)
	if err != nil || !synced {
		run.Skipped = "lnd is not synced to the chain"
		if err != nil {
			run.Skipped = "lnd unreachable: " + err.Error()
		}
		return finish()
	}
	before, err := r.Node.FeeChannels(ctx)
	if err != nil {
		run.Error = "list channels: " + err.Error()
		return finish()
	}
	ignore := ops.MarkFeeIgnores(before, e.Store.FeeIgnores())
	sims := rec.Policy.Simulate(before)
	// lnd disables our side of a channel when its peer's connection keeps
	// dropping, also while the peer is back. charge-lnd would try to enable
	// it, is not allowed to (our macaroon has no UpdateChanStatus) and dies,
	// leaving the remaining channels untouched. It must skip those channels;
	// their fee is set below.
	disabled := map[string]bool{}
	for _, c := range before {
		if c.Disabled && !c.Ignore {
			disabled[c.ChanID] = true
			ignore = append(ignore, c.ChanID)
		}
	}

	f, err := os.CreateTemp("", "charge-*.config")
	if err != nil {
		run.Error = err.Error()
		return finish()
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(rec.Policy.RenderChargeConfig(ignore)); err != nil {
		f.Close()
		run.Error = err.Error()
		return finish()
	}
	f.Close()

	if out, err := r.Charge.Run(ctx, f.Name(), true, true); err != nil {
		run.Error = fmt.Sprintf("charge-lnd --check failed: %v: %s", err, tail(out))
		e.notify("warning", "charge-lnd の設定の確認に失敗しました", run.Error)
		return finish()
	}
	out, err := r.Charge.Run(ctx, f.Name(), false, e.G.FeeDryRun())
	e.logf("charge-lnd (dry_run=%v):\n%s", e.G.FeeDryRun(), tail(out))
	if err != nil {
		run.Error = fmt.Sprintf("charge-lnd failed: %v: %s", err, tail(out))
		e.notify("warning", "charge-lnd の実行に失敗しました", run.Error)
		// Some channels may have been updated before the failure: record them.
	}

	if !e.G.FeeDryRun() {
		if err := r.applyDisabled(ctx, sims, disabled); err != nil {
			run.Error = strings.TrimPrefix(run.Error+"; "+err.Error(), "; ")
			e.notify("warning", "無効になっているチャネルの手数料を変えられませんでした", err.Error())
		}
	}

	band := map[string]string{}
	for _, s := range sims {
		band[s.ChanID] = s.Band
	}
	if e.G.FeeDryRun() {
		for _, s := range sims {
			if s.Change {
				run.Changes = append(run.Changes, s)
			}
		}
	} else {
		after, aerr := r.Node.FeeChannels(ctx)
		if aerr != nil {
			run.Error = strings.TrimSpace(run.Error + "; re-read channels: " + aerr.Error())
		}
		prev := map[string]ops.FeeChannel{}
		for _, c := range before {
			prev[c.ChanID] = c
		}
		for _, c := range after {
			b, ok := prev[c.ChanID]
			if !ok || b.FeePPM == c.FeePPM {
				continue
			}
			run.Changes = append(run.Changes, ops.FeeSim{ChanID: c.ChanID, Band: band[c.ChanID],
				LocalRatio: ratioOf(c), FeeNow: b.FeePPM, FeeNew: c.FeePPM, Change: true})
		}
		sort.Slice(run.Changes, func(i, j int) bool { return run.Changes[i].ChanID < run.Changes[j].ChanID })
	}

	verdict := "executed"
	if e.G.FeeDryRun() {
		verdict = "dry_run"
	}
	stamp := run.At.Format("20060102T1504")
	for _, c := range run.Changes {
		p := ops.Proposal{ID: "fpr-" + stamp + "-" + c.ChanID, Type: ops.ActionFeeUpdate,
			Target: ops.Target{ChanID: c.ChanID}, Action: map[string]any{"fee_ppm": c.FeeNew}}
		e.ledger(p, verdict, fmt.Sprintf("fee policy %s, band %s", rec.SHA, c.Band),
			fmt.Sprintf("fee_ppm %d -> %d", c.FeeNow, c.FeeNew), 0, 0)
	}
	// A table the owner wrote is the owner's action: the agent's
	// predictions on the channels whose fee it changed are voided. A table
	// the agent proposed (and the owner approved) is the agent's decision.
	if verdict == "executed" && rec.Source == "human" && len(run.Changes) > 0 {
		chans := make([]string, len(run.Changes))
		for i, c := range run.Changes {
			chans[i] = c.ChanID
		}
		if _, err := e.Store.VoidForOwnerAction(chans, run.At.Unix(), "owner fee policy "+rec.SHA); err != nil {
			e.logf("fee policy: voiding predictions failed: %v", err)
		}
	}
	r.notifyRun(run)
	return finish()
}

func ratioOf(c ops.FeeChannel) float64 {
	t := c.LocalSat + c.RemoteSat
	if t <= 0 {
		return 0
	}
	return float64(c.LocalSat) / float64(t)
}

func (r *FeePolicyRunner) stateDir() string {
	if r.E.Flags == nil {
		return ""
	}
	return r.E.Flags.StateDir
}

func (r *FeePolicyRunner) save(run ops.FeePolicyRun) {
	sd := r.stateDir()
	if sd == "" {
		return
	}
	if err := ops.WriteJSON(ops.FeePolicyLastRunPath(sd), run, 0o640); err != nil {
		r.E.logf("fee policy: last run not saved: %v", err)
	}
}

// notifyRun sends one message when fees changed. In dry-run the same "would
// change" set repeats every run, so it is sent only when it differs from
// the previous one.
func (r *FeePolicyRunner) notifyRun(run ops.FeePolicyRun) {
	if len(run.Changes) == 0 {
		return
	}
	var lines []string
	key := []string{}
	for _, c := range run.Changes {
		lines = append(lines, fmt.Sprintf("・…%s（比率 %.2f、帯 %s）: %d → %d ppm", shortID(c.ChanID), c.LocalRatio, c.Band, c.FeeNow, c.FeeNew))
		key = append(key, fmt.Sprintf("%s:%d", c.ChanID, c.FeeNew))
	}
	if run.DryRun {
		sd := r.stateDir()
		if sd != "" {
			kf := filepath.Join(sd, "feepolicy", "last_dry_notice")
			k := run.SHA + "|" + strings.Join(key, ",")
			if b, err := os.ReadFile(kf); err == nil && string(b) == k {
				return
			}
			_ = os.MkdirAll(filepath.Dir(kf), 0o750)
			_ = os.WriteFile(kf, []byte(k), 0o640)
		}
		r.E.notify("info", fmt.Sprintf("charge-lnd（dry-run）：%d本を変更する見込み", len(run.Changes)),
			strings.Join(lines, "\n")+"\n\ndry-run のため実際には変えていません。")
		return
	}
	r.E.notify("info", fmt.Sprintf("charge-lnd：%d本の手数料を更新", len(run.Changes)), strings.Join(lines, "\n"))
}

func shortID(id string) string {
	if len(id) > 4 {
		return id[len(id)-4:]
	}
	return id
}

// NextRunTimes parses "01:00,09:00,17:00".
func NextRunTimes(spec string) ([][2]int, error) {
	var out [][2]int
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		t, err := time.Parse("15:04", part)
		if err != nil {
			return nil, fmt.Errorf("bad time %q (use HH:MM, comma separated)", part)
		}
		out = append(out, [2]int{t.Hour(), t.Minute()})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no run times")
	}
	return out, nil
}

// NextRun returns the next run time after now (local time of now).
func NextRun(now time.Time, times [][2]int) time.Time {
	var best time.Time
	for d := 0; d < 2; d++ {
		for _, hm := range times {
			t := time.Date(now.Year(), now.Month(), now.Day()+d, hm[0], hm[1], 0, 0, now.Location())
			if t.After(now) && (best.IsZero() || t.Before(best)) {
				best = t
			}
		}
	}
	return best
}

// FeePolicyApprovalTextJA is the Telegram text of a fee policy proposal.
func FeePolicyApprovalTextJA(p ops.Proposal, pol ops.FeePolicy, sims []ops.FeeSim, risk ops.Risk, reason string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "手数料の表の変更の提案\nID: %s\n%s\n", p.ID, risk.LineJA())
	b.WriteString("\n新しい表（上から順に判定）:\n" + strings.Join(pol.TableJA(), "\n") + "\n")
	if len(sims) > 0 {
		b.WriteString("\n今の残高での試算:\n" + strings.Join(ops.SimLinesJA(sims), "\n") + "\n")
	}
	if s := strings.TrimSpace(p.SummaryJA); s != "" {
		b.WriteString("\nエージェントの説明:\n" + s + "\n")
	} else if p.Rationale != "" {
		b.WriteString("\n説明（英語）:\n" + p.Rationale + "\n")
	}
	if pr := ops.PredictionJA(p.Prediction); pr != "" {
		ch := ""
		if p.Prediction.ChanID != "" {
			ch = "（…" + shortID(p.Prediction.ChanID) + "）"
		}
		b.WriteString("\n予測" + ch + ": " + pr + "\n")
	}
	b.WriteString(ops.IfNothingJA(p))
	if reason != "" {
		b.WriteString("\n判定: " + reason + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// NewHumanFeePolicyProposal builds a proposal for a policy written by the
// owner (`execute fee-policy propose <file>`). It is queued and approved on
// Telegram like any other.
func NewHumanFeePolicyProposal(raw []byte, id string, replaces string, now time.Time) (ops.Proposal, error) {
	var anyPol any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&anyPol); err != nil {
		return ops.Proposal{}, fmt.Errorf("policy file: %v", err)
	}
	pol, err := ops.ParseFeePolicy(anyPol)
	if err != nil {
		return ops.Proposal{}, err
	}
	n := len(pol.Bands)
	return ops.Proposal{
		ID: id, CreatedAt: now.UTC(), Source: "human", Decision: ops.DecisionAccept,
		Type: ops.ActionFeePolicyUpdate, Action: map[string]any{"policy": anyPol},
		Current:         map[string]any{"policy_sha": replaces},
		Rationale:       fmt.Sprintf("Fee policy written by the owner: %d bands plus default, min_fee_ppm_delta %d.", n, pol.MinFeePPMDelta),
		SummaryJA:       "持ち主が作成した手数料の表です。",
		Evidence:        []ops.Evidence{{Source: "owner"}},
		ExpectedEffect:  "charge-lnd applies the table three times a day.",
		ReviewAfter:     now.UTC().AddDate(0, 0, 7).Format("2006-01-02"),
		RequireApproval: true,
	}, nil
}
