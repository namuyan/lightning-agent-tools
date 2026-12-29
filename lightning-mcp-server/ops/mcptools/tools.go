// Package mcptools exposes the ops_* MCP tools (PROJECT.md §16.2) used by
// the operations agent. The tools only read ops.db (opened read-only) and
// write files into the agent's own directories (proposal queue, run
// summaries, flags, kb/). They never talk to the Lightning node.
package mcptools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Registrar is the subset of *mcp.Server used here.
type Registrar interface {
	AddTool(tool *mcp.Tool, handler mcp.ToolHandler)
}

// Config configures the ops tools.
type Config struct {
	Store    *ops.Store
	Queue    *ops.Queue
	KB       *ops.KB
	Limits   ops.Limits
	HaltFile string
	// Profile restricts the registered tools to one job (daily, weekly,
	// alert). Empty registers everything.
	Profile string
	// RequireApproval marks every submitted proposal so that the executor
	// queues it for human approval (remote/HTTP endpoint).
	RequireApproval bool
	// InstructionsPath is the deployed AGENT.md served by
	// ops_get_instructions (the server's copy is authoritative).
	InstructionsPath string
	// DryRun reports whether proposals are in dry-run now (nil: no).
	DryRun func() bool
	Now    func() time.Time
}

// Service implements the ops tools.
type Service struct {
	cfg Config

	mu        sync.Mutex
	job       ops.Job
	runID     string
	chat      bool
	submitted int
}

// New creates the service.
func New(cfg Config) (*Service, error) {
	if cfg.Store == nil || cfg.Queue == nil || cfg.KB == nil {
		return nil, fmt.Errorf("ops tools need --ops-db, --queue-dir and --kb-dir")
	}
	if cfg.Profile != "" && !ops.ValidJob(cfg.Profile) {
		return nil, fmt.Errorf("unknown profile %q (want daily, weekly or alert)", cfg.Profile)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{cfg: cfg}, nil
}

type toolDef struct {
	tool    *mcp.Tool
	handler mcp.ToolHandler
	jobs    []ops.Job // jobs that may use the tool
}

var (
	all    = []ops.Job{ops.JobDaily, ops.JobWeekly, ops.JobAlert}
	dw     = []ops.Job{ops.JobDaily, ops.JobWeekly}
	weekly = []ops.Job{ops.JobWeekly}
)

func schema(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

// Register adds the tools allowed by the profile to the MCP server and
// returns their names.
func (s *Service) Register(r Registrar) []string {
	defs := []toolDef{
		{&mcp.Tool{Name: "ops_get_instructions",
			Description: "CALL THIS FIRST in every run and chat session. Returns AGENT.md, your operating instructions, exactly as installed on the owner's server (version, sha256, content). In a scheduled run pass job (daily, weekly or alert) to get only what that job needs; in a chat with the owner omit job to get the whole file. Follow this copy; do not use copies from other places (e.g. GitHub). sha256 is always that of the whole file, also when job is given, so it can be compared with briefing.instructions.sha256.",
			InputSchema: schema(map[string]any{"job": map[string]any{"type": "string", "enum": []string{"daily", "weekly", "alert"}}})},
			s.handleInstructions, all},
		{&mcp.Tool{Name: "ops_get_briefing",
			Description: "CALL RIGHT AFTER ops_get_instructions. Returns everything for this run: node status, health summary, budget, limits, allowed_actions, an ordered todo list, experiments, pending proposals, recent results, last run summary, playbook rules. Starts a run: pass its run_id to ops_submit_proposal, ops_flag_for_human and ops_end_run (needed when they are called on another MCP session, e.g. after a reconnect). If briefing.instructions.sha256 differs from the sha256 you read, call ops_get_instructions again once; if it still differs, continue and mention it in open_items.",
			InputSchema: schema(map[string]any{"job": map[string]any{"type": "string", "enum": []string{"daily", "weekly", "alert"}},
				"chat": map[string]any{"type": "boolean", "description": "true when the owner asked for this in a chat; leave it out in scheduled runs. The next scheduled run then does not take over from this one"}}, "job")},
			s.handleBriefing, all},
		{&mcp.Tool{Name: "ops_end_run",
			Description: "ALWAYS CALL LAST. Saves a 3-6 sentence summary and short open_items (English) for the next run, and diary_ja (Japanese) for the owner's diary. Safe to call again with the same run_id: it replaces what this run saved.",
			InputSchema: schema(map[string]any{
				"run_id":     str("run_id from the briefing"),
				"summary":    str("3-6 short sentences"),
				"open_items": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"diary_ja":   str("the owner's diary entry for this run: Japanese Markdown, a few short paragraphs under the headings 何を見たか / 何をしたか / 見立て, at most 4000 characters (AGENT.md 7.1). Required for daily and weekly"),
			}, "run_id", "summary")},
			s.handleEndRun, all},
		{&mcp.Tool{Name: "ops_get_channel",
			Description: "Card for one channel: health and reasons, metrics (flows 7d/30d, fees), our and the peer's policy, balance history, recent ledger entries, predictions, experiments and candidate actions. detail \"summary\" (default) is short; use \"full\" only when you need the long history.",
			InputSchema: schema(map[string]any{"chan_id": str("decimal channel id from the briefing"),
				"detail": map[string]any{"type": "string", "enum": []string{"summary", "full"}}}, "chan_id")},
			s.handleChannel, all},
		{&mcp.Tool{Name: "ops_get_candidates",
			Description: "Pre-computed candidate actions with numbers. kind: fee, rebalance, loop (daily and weekly), open, close (weekly only).",
			InputSchema: schema(map[string]any{"kind": map[string]any{"type": "string", "enum": []string{"fee", "rebalance", "loop", "open", "close"}}}, "kind")},
			s.handleCandidates, dw},
		{&mcp.Tool{Name: "ops_get_fee_policy",
			Description: "The fee policy: the band table that charge-lnd applies three times a day (active or not, the table, when it was approved), which band each channel is in now with the fee the table gives (simulation on the latest balances), and the last charge-lnd run.",
			InputSchema: schema(map[string]any{})}, s.handleFeePolicy, all},
		{&mcp.Tool{Name: "ops_check_fee_policy",
			Description: "Check a fee policy table WITHOUT submitting it: validation errors, the simulation on today's balances (band and fee per channel) and the risk level the owner would see. Use it to make a table smaller before ops_submit_proposal.",
			InputSchema: schema(map[string]any{"policy": map[string]any{"type": "object"}}, "policy")},
			s.handleCheckFeePolicy, dw},
		{&mcp.Tool{Name: "ops_get_budget", Description: "Liquidity budget: monthly budget, spent, remaining, 90-day net. spent_sat and remaining_sat count only actions lnops started; owner_spent_30d_sat and owner_cost_90d_sat are the owner's own Loop / rebalance costs (not your budget, but included in cost_90d_sat and net_90d_sat).",
			InputSchema: schema(map[string]any{})}, s.handleBudget, all},
		{&mcp.Tool{Name: "ops_get_ledger", Description: "Recent proposals and what happened to them (executed / dry_run / rejected + reason).",
			InputSchema: schema(map[string]any{"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 50}})},
			s.handleLedger, all},
		{&mcp.Tool{Name: "ops_query_view", Description: "Read a fixed data view listed in briefing.views. filters: equality on allowed columns only.",
			InputSchema: schema(map[string]any{
				"view":    str("view name, e.g. v_channel_flow_30d"),
				"filters": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
				"limit":   map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
			}, "view")},
			s.handleQueryView, weekly},
		{&mcp.Tool{Name: "ops_read_kb", Description: "Read a knowledge-base file, e.g. playbook.md, peers/<pubkey16>.md, experiments/EXP-001.md.",
			InputSchema: schema(map[string]any{"path": str("path relative to kb/")}, "path")},
			s.handleReadKB, all},
		{&mcp.Tool{Name: "ops_submit_proposal",
			Description: "Submit one proposal. Normal form: {\"from_candidate\",\"decision\":accept|modify|skip,\"rationale\" (English, >=2 numbers),\"summary_ja\" (Japanese, 1-3 sentences for the owner; required for accept/modify on the remote server),\"review_after_days\",\"modifications\"?,\"prediction\"}. Free form (weekly; in daily only experiment_stop and fee_policy_update): {type,target,action,rationale,summary_ja,evidence,expected_effect,review_after_days,prediction}. fee_policy_update: action {\"policy\": {...}} (AGENT.md 5.8; check it first with ops_check_fee_policy), target {}, and prediction.chan_id is required because there is no target channel. prediction is required for accept/modify (except experiments, open, close) and optional for skip: {\"metric\": one of briefing.predictions.metrics, \"op\": \"at_least\"|\"at_most\", \"value\", \"by_days\": 1-60, \"confidence\": low|medium|high}. The code records the baseline and grades it; you never grade your own predictions. For the weekly todo item \"challenge\": free form plus \"challenge\": true and \"prediction_if_nothing\" (same chan_id, metric, by_days as prediction), or without an idea {\"challenge\": true, \"decision\": \"skip\", alternatives_considered, rationale, prediction_if_nothing} (AGENT.md 5.9).",
			InputSchema: schema(map[string]any{"proposal": map[string]any{"type": "object"},
				"run_id": str("run_id from this run's briefing (required when this MCP session did not call ops_get_briefing)")}, "proposal")},
			s.handleSubmit, dw},
		{&mcp.Tool{Name: "ops_experiment_note", Description: "Append a dated note with today's numbers to an experiment log.",
			InputSchema: schema(map[string]any{"exp_id": str("e.g. EXP-001"), "note": str("short note with numbers")}, "exp_id", "note")},
			s.handleExpNote, dw},
		{&mcp.Tool{Name: "ops_write_kb", Description: "Write (replace) a knowledge-base .md file. Weekly job only.",
			InputSchema: schema(map[string]any{"path": str("path relative to kb/"), "content": str("full markdown content")}, "path", "content")},
			s.handleWriteKB, weekly},
		{&mcp.Tool{Name: "ops_flag_for_human", Description: "Ask the human to look at something. Always allowed.",
			InputSchema: schema(map[string]any{
				"subject":  str("one line"),
				"details":  str("what happened, which channel/peer, numbers, what to check first"),
				"severity": map[string]any{"type": "string", "enum": []string{"info", "warning", "critical"}},
				"run_id":   str("run_id from this run's briefing (optional)"),
			}, "subject", "details", "severity")},
			s.handleFlag, all},
	}

	var names []string
	for _, d := range defs {
		if s.cfg.Profile != "" && !hasJob(d.jobs, ops.Job(s.cfg.Profile)) {
			continue
		}
		r.AddTool(d.tool, d.handler)
		names = append(names, d.tool.Name)
	}
	return names
}

func hasJob(js []ops.Job, j ops.Job) bool {
	for _, x := range js {
		if x == j {
			return true
		}
	}
	return false
}

// ------------------------------------------------------------- helpers

func args(req *mcp.CallToolRequest) map[string]any {
	out := map[string]any{}
	if req == nil || req.Params == nil || len(req.Params.Arguments) == 0 {
		return out
	}
	_ = json.Unmarshal(req.Params.Arguments, &out)
	if out == nil {
		out = map[string]any{}
	}
	return out
}

func okJSON(v any) (*mcp.CallToolResult, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fail("internal error: %v", err)
	}
	const max = 60_000
	if len(b) > max {
		b = append(b[:max], []byte("\n... (truncated)")...)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil
}

func fail(format string, a ...any) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, a...)}},
		IsError: true,
	}, nil
}

func strArg(a map[string]any, k string) string {
	v, _ := a[k].(string)
	return strings.TrimSpace(v)
}

func (s *Service) halted() bool {
	if s.cfg.HaltFile == "" {
		return false
	}
	_, err := os.Stat(s.cfg.HaltFile)
	return err == nil
}

func (s *Service) dryRun() bool { return s.cfg.DryRun != nil && s.cfg.DryRun() }

func (s *Service) currentJob() (ops.Job, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.job, s.runID, s.job != ""
}

// resolveRun finds the run a call belongs to: the run_id passed by the
// agent (which may have been started on another MCP session, e.g. after a
// reconnect), otherwise the run this session started. A run_id is needed
// only when the session did not call ops_get_briefing itself.
func (s *Service) resolveRun(given string) (ops.Job, string, error) {
	job, runID, ok := s.currentJob()
	if given == "" || given == runID {
		if !ok {
			return "", "", fmt.Errorf("no run in this session: call ops_get_briefing first, or pass run_id from this run's briefing")
		}
		return job, runID, nil
	}
	if o, found := s.cfg.Queue.LoadOpenRun(given, s.cfg.Now()); found {
		return ops.Job(o.Job), o.RunID, nil
	}
	return "", "", fmt.Errorf("run_id %q is not an open run (unknown, already ended, or older than %s): call ops_get_briefing to start a new run", given, ops.OpenRunMaxAge)
}

// ------------------------------------------------------------- handlers

func (s *Service) handleBriefing(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a := args(req)
	job := strArg(a, "job")
	if !ops.ValidJob(job) {
		return fail("job must be daily, weekly or alert")
	}
	if s.cfg.Profile != "" && job != s.cfg.Profile {
		return fail("this server runs the %q job; call ops_get_briefing(job=%q)", s.cfg.Profile, s.cfg.Profile)
	}
	chat, _ := a["chat"].(bool)
	b, err := ops.BuildBriefing(ops.BriefingInput{
		Store: s.cfg.Store, Queue: s.cfg.Queue, KB: s.cfg.KB, Job: ops.Job(job),
		Now: s.cfg.Now(), Limits: s.cfg.Limits, Halt: s.halted(),
		InstructionsPath: s.cfg.InstructionsPath, DryRun: s.dryRun(), Chat: chat,
	})
	if err != nil {
		return fail("briefing failed: %v. Write this in open_items and call ops_end_run.", err)
	}
	s.mu.Lock()
	s.job, s.runID, s.submitted, s.chat = ops.Job(job), b.RunID, 0, chat
	s.mu.Unlock()
	if err := s.cfg.Queue.StartRun(ops.OpenRun{RunID: b.RunID, Job: job, StartedAt: s.cfg.Now().UTC(),
		Chat: chat, Challenge: b.HasTodo(ops.TodoChallenge)}); err != nil {
		b.Warnings = append(b.Warnings, "run state not saved ("+err.Error()+"): keep using this MCP session until ops_end_run")
	}
	return okJSON(b)
}

func (s *Service) handleInstructions(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	in, err := ops.ReadInstructions(s.cfg.InstructionsPath)
	if err != nil {
		return fail("%v. Tell the owner; meanwhile follow the copy you already have, or do only ops_get_briefing and ops_end_run.", err)
	}
	job := strArg(args(req), "job")
	if job != "" && !ops.ValidJob(job) {
		return fail("job must be daily, weekly or alert (or omit it for the whole file)")
	}
	out, omitted := in.ForJob(job)
	out.Job, out.Omitted = job, omitted
	return okJSON(out)
}

func (s *Service) handleEndRun(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a := args(req)
	given := strArg(a, "run_id")
	job, _, valid := ops.ParseRunID(given)
	if !valid {
		return fail("run_id must be the run_id from the briefing (like \"run-20261221-1830-daily\")")
	}
	// The job comes from the run_id, so a call on a new session after the
	// run ended (a resend) cannot store the run under another job.
	prev, ended := s.cfg.Queue.LoadRun(given)
	if _, _, err := s.resolveRun(given); err != nil && !ended {
		if _, _, ok := s.currentJob(); ok {
			return fail("%v", err)
		}
		// No briefing in this session and no open run: still save the
		// summary so the next run sees it.
	}
	summary := strArg(a, "summary")
	if summary == "" || len(summary) > 1500 {
		return fail("summary must be 1-1500 characters (3-6 short sentences)")
	}
	var items []string
	if raw, ok := a["open_items"].([]any); ok {
		for _, it := range raw {
			if sv, ok := it.(string); ok && strings.TrimSpace(sv) != "" {
				if len(sv) > 300 {
					sv = sv[:300]
				}
				items = append(items, sv)
			}
		}
	}
	if len(items) > 20 {
		return fail("open_items has %d entries; keep at most 20 short items", len(items))
	}
	now := s.cfg.Now().UTC()
	if ended && !prev.EndedAt.IsZero() {
		now = prev.EndedAt // a resend: the run ended the first time
	}
	open, isOpen := s.cfg.Queue.LoadOpenRun(given, s.cfg.Now())
	s.mu.Lock()
	chat := prev.Chat || (isOpen && open.Chat) || (s.runID == given && s.chat)
	s.mu.Unlock()
	rec := ops.RunRecord{RunID: given, Chat: chat, Job: string(job), EndedAt: now,
		Summary: summary, OpenItems: items, Instructions: ops.InstructionsInfoOf(s.cfg.InstructionsPath)}
	if err := s.cfg.Queue.SaveRun(rec); err != nil {
		return fail("could not save run: %v", err)
	}
	// Reminded once: the run stays open so that the entry can still be sent.
	remind := !ended && isOpen && open.Challenge && s.dryRun() && !s.halted() && !s.hasChallenge(given)
	if !remind {
		s.cfg.Queue.EndOpenRun(given)
	}
	res := map[string]any{"saved": true, "run_id": given}
	w := s.saveDiary(given, job, chat, now, strArg(a, "diary_ja"))
	if remind {
		w = append(w, "the run is saved, but the todo item \"challenge\" has no entry: submit one with this run_id (a proposal, or \"decision\": \"skip\" with the ideas you looked at and why not; AGENT.md 5.9), then call ops_end_run once more")
	}
	if len(w) > 0 {
		res["warnings"] = w
	}
	return okJSON(res)
}

// saveDiary writes the run's entry in the owner's diary. The run itself is
// already saved: a diary problem is only a warning. A resend keeps the facts
// of the first call, and its text when the new call has none.
func (s *Service) saveDiary(runID string, job ops.Job, chat bool, now time.Time, text string) []string {
	var warnings []string
	d := ops.NewDiary(s.cfg.Queue.StateDir)
	e, exists := d.Entry(runID)
	since := s.cfg.Queue.DiarySince(runID, now)
	in := ops.DiaryFactsInput{Store: s.cfg.Store, Queue: s.cfg.Queue, KB: s.cfg.KB,
		RunID: runID, Since: since, Now: now, Limits: s.cfg.Limits, Loc: d.Loc}
	if !exists {
		e = ops.DiaryEntry{RunID: runID, EndedAt: now, Since: since, Chat: chat, Facts: ops.BuildDiaryFacts(in)}
	} else {
		e.Facts = ops.RefreshProposals(in, e.Facts)
	}
	if body, cut := ops.CleanDiaryBody(text); body != "" {
		e.Body, e.Truncated = body, cut
		if cut {
			warnings = append(warnings, fmt.Sprintf("diary_ja was cut at %d characters; keep it shorter next time (no need to resend)", ops.MaxDiaryRunes))
		}
	}
	if err := d.Save(e); err != nil {
		return append(warnings, "the run is saved, but the diary is not: "+err.Error())
	}
	if e.Body == "" && job != ops.JobAlert && !s.halted() {
		warnings = append(warnings, "the run is saved, but diary_ja is empty: call ops_end_run once more with the same run_id, summary, open_items and a diary_ja in Japanese for the owner (AGENT.md 7.1)")
	}
	return warnings
}

func (s *Service) handleChannel(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id := strArg(args(req), "chan_id")
	if id == "" {
		return fail("chan_id is required")
	}
	date, health, err := s.cfg.Store.LatestHealth()
	if err != nil {
		return fail("could not read health: %v", err)
	}
	h, ok := health[id]
	if !ok {
		return fail("chan_id %s not found in today's data; use chan_id values from briefing.todo", id)
	}
	card := map[string]any{
		"chan_id":     id,
		"health_date": date,
		"health":      h.Result.Label,
		"reasons":     h.Result.Reasons,
		"metrics":     h.Metrics,
		"local_ratio": h.Metrics.LocalRatio(),
		"balance":     ops.BalanceSide(h.Metrics.LocalRatio()),
	}
	npred := 5
	if strArg(args(req), "detail") == "full" {
		npred = 10
	}
	if preds, err := s.cfg.Store.Predictions("", id, s.cfg.Now().Add(-90*24*time.Hour).Unix(), npred); err == nil {
		list := make([]map[string]any, 0, len(preds))
		for _, r := range preds {
			list = append(list, ops.PredictionBrief(r))
		}
		card["predictions"] = list
	}
	if chans, err := s.cfg.Store.LatestChannels(); err == nil {
		for _, c := range chans {
			if c.ChanID == id {
				card["peer_alias"] = ops.U(c.PeerAlias)
				card["peer_pubkey"] = c.PeerPubkey
				card["channel_point"] = c.ChannelPoint
			}
		}
	}
	full := strArg(args(req), "detail") == "full"
	card["detail"] = "summary"
	if full {
		card["detail"] = "full"
		if p, err := s.cfg.Store.PolicyHistory(id, "local", 5); err == nil {
			card["our_policy_history"] = p
		}
	} else if p, ok := s.cfg.Store.LatestPolicy(id, "local"); ok {
		card["our_policy"] = map[string]any{"fee_ppm": p.FeePPM, "base_fee_msat": p.BaseFeeMsat,
			"inbound_fee_ppm": p.InboundFeePPM, "max_htlc_msat": p.MaxHTLCMsat, "disabled": p.Disabled}
	}
	if p, ok := s.cfg.Store.LatestPolicy(id, "remote"); ok {
		if full {
			card["peer_policy"] = p
		} else {
			card["peer_policy"] = map[string]any{"fee_ppm": p.FeePPM, "inbound_fee_ppm": p.InboundFeePPM, "disabled": p.Disabled}
		}
	}
	days := 7
	if full {
		days = 14
	}
	if bh, err := s.cfg.Store.BalanceHistory(id, days); err == nil {
		card[fmt.Sprintf("balance_history_%dd", days)] = bh
	}
	if _, cands, err := s.cfg.Store.Candidates(date, ""); err == nil {
		var mine []ops.Candidate
		for _, c := range cands {
			if c.ChanID == id {
				mine = append(mine, c)
			}
		}
		if full {
			s.cfg.Store.AddProbeFacts(mine, s.cfg.Now(), s.cfg.Limits.ProbeFreshMin)
			card["candidates"] = mine
		} else {
			// The facts repeat the metrics above.
			short := make([]map[string]any, 0, len(mine))
			for _, c := range mine {
				short = append(short, map[string]any{"id": c.ID, "type": c.Type, "action": c.Action,
					"current": c.Current, "reason": c.Reason, "expected_effect": c.ExpectedEffect})
			}
			card["candidates"] = short
		}
	}
	if led, err := s.cfg.Store.Ledger(s.cfg.Now().Add(-30*24*time.Hour).Unix(), 200); err == nil {
		max := 5
		if full {
			max = 10
		}
		var mine []ops.LedgerEntry
		for _, e := range led {
			if e.ChanID == id && len(mine) < max {
				if !full {
					e.Detail = ""
				}
				mine = append(mine, e)
			}
		}
		card["recent_ledger"] = mine
	}
	if exps, err := s.cfg.Store.Experiments(); err == nil {
		var mine []ops.Experiment
		for _, e := range exps {
			if e.ChanID == id && (full || e.Status == "running") {
				mine = append(mine, e)
			}
		}
		card["experiments"] = mine
	}
	return okJSON(card)
}

func (s *Service) handleCandidates(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	kind := strArg(args(req), "kind")
	switch kind {
	case "fee", "rebalance", "loop":
	case "open", "close":
		if job, _, _ := s.currentJob(); job != ops.JobWeekly {
			return fail("kind %q is only available in the weekly job", kind)
		}
	default:
		return fail("kind must be one of fee, rebalance, loop, open, close")
	}
	date, cands, err := s.cfg.Store.Candidates("", kind)
	if err != nil {
		return fail("could not read candidates: %v", err)
	}
	s.cfg.Store.AddProbeFacts(cands, s.cfg.Now(), s.cfg.Limits.ProbeFreshMin)
	out := map[string]any{"date": date, "kind": kind, "candidates": cands}
	if cands == nil {
		out["candidates"] = []ops.Candidate{}
		switch kind {
		case "loop":
			out["note"] = "no loop candidates (needs loop quotes from the executor, an unbalanced channel and budget)"
		case "rebalance":
			out["note"] = "no rebalance candidates on this date; this is normal (needs a channel at or below 20 % on our side for 7 days that still sells, a source at or above 60 %, a route cheaper than 0.8 x the target's fee, and budget)"
		case "open":
			out["note"] = "no open candidates (needs no danger/critical channels, budget, low on-chain fees and demand evidence)"
		}
	}
	if kind != "fee" {
		out["budget_remaining_sat"] = func() int64 {
			b, err := s.cfg.Store.Budget(s.cfg.Limits.FixedMarginSat)
			if err != nil {
				return 0
			}
			return b.RemainingSat
		}()
	}
	return okJSON(out)
}

func (s *Service) handleBudget(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	b, err := s.cfg.Store.Budget(s.cfg.Limits.FixedMarginSat)
	if err != nil {
		return fail("could not compute budget: %v", err)
	}
	return okJSON(b)
}

func (s *Service) handleLedger(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	limit := 20
	if v, ok := args(req)["limit"].(float64); ok && v >= 1 && v <= 50 {
		limit = int(v)
	}
	l, err := s.cfg.Store.Ledger(0, limit)
	if err != nil {
		return fail("could not read ledger: %v", err)
	}
	if l == nil {
		l = []ops.LedgerEntry{}
	}
	return okJSON(map[string]any{"entries": l})
}

func (s *Service) handleQueryView(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a := args(req)
	filters := map[string]string{}
	if f, ok := a["filters"].(map[string]any); ok {
		for k, v := range f {
			filters[k] = fmt.Sprint(v)
		}
	}
	limit := 50
	if v, ok := a["limit"].(float64); ok {
		limit = int(v)
	}
	rows, err := s.cfg.Store.QueryView(strArg(a, "view"), filters, limit)
	if err != nil {
		return fail("%v", err)
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	return okJSON(map[string]any{"view": strArg(a, "view"), "rows": rows, "count": len(rows)})
}

func (s *Service) handleReadKB(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	path := strArg(args(req), "path")
	content, trunc, err := s.cfg.KB.Read(path)
	if err != nil {
		return fail("%v", err)
	}
	return okJSON(map[string]any{"path": path, "content": content, "truncated": trunc})
}

func (s *Service) handleWriteKB(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	if job, _, _ := s.currentJob(); job != ops.JobWeekly {
		return fail("ops_write_kb is only allowed in the weekly job")
	}
	a := args(req)
	content, _ := a["content"].(string)
	if strings.TrimSpace(content) == "" {
		return fail("content is empty")
	}
	if err := s.cfg.KB.Write(strArg(a, "path"), content); err != nil {
		return fail("%v", err)
	}
	return okJSON(map[string]any{"written": strArg(a, "path"), "bytes": len(content)})
}

func (s *Service) handleExpNote(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a := args(req)
	id, note := strArg(a, "exp_id"), strArg(a, "note")
	if note == "" || len(note) > 600 {
		return fail("note must be 1-600 characters")
	}
	exps, err := s.cfg.Store.Experiments()
	if err != nil {
		return fail("could not read experiments: %v", err)
	}
	var exp *ops.Experiment
	for i := range exps {
		if exps[i].ID == id {
			exp = &exps[i]
		}
	}
	if exp == nil {
		return fail("experiment %q not found; use ids from briefing.active_experiments", id)
	}
	path := exp.KBPath
	if path == "" {
		path = "experiments/" + id + ".md"
	}
	line := fmt.Sprintf("- %s: %s", s.cfg.Now().UTC().Format("2006-01-02"), strings.ReplaceAll(note, "\n", " "))
	if err := s.cfg.KB.Append(path, line); err != nil {
		return fail("%v", err)
	}
	return okJSON(map[string]any{"appended_to": path})
}

func (s *Service) handleFlag(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	a := args(req)
	sev := strArg(a, "severity")
	if sev != "info" && sev != "warning" && sev != "critical" {
		return fail("severity must be info, warning or critical")
	}
	subj, det := strArg(a, "subject"), strArg(a, "details")
	if subj == "" || det == "" {
		return fail("subject and details are required")
	}
	if len(subj) > 200 || len(det) > 4000 {
		return fail("subject must be <=200 and details <=4000 characters")
	}
	_, runID, _ := s.currentJob()
	if g := strArg(args(req), "run_id"); g != "" {
		if _, r, err := s.resolveRun(g); err == nil {
			runID = r
		}
	}
	path, err := s.cfg.Queue.SaveFlag(ops.Flag{TS: s.cfg.Now().UTC(), RunID: runID,
		Subject: subj, Details: det, Severity: sev, Source: "agent"})
	if err != nil {
		return fail("could not save flag: %v", err)
	}
	return okJSON(map[string]any{"flagged": true, "file": path})
}

func (s *Service) handleSubmit(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	job, runID, err := s.resolveRun(strArg(args(req), "run_id"))
	if err != nil {
		return fail("%v", err)
	}
	if s.halted() {
		return fail("HALT is set: do not submit proposals; call ops_end_run")
	}
	raw, ok := args(req)["proposal"].(map[string]any)
	if !ok {
		return fail("proposal must be a JSON object")
	}
	max := s.cfg.Limits.MaxProposals(job)
	// The count is per run (kept with the open run), not per session, so a
	// reconnect does not reset it.
	n := s.cfg.Queue.CountSubmitted(runID, 0)
	if n < 0 {
		s.mu.Lock()
		n = s.submitted
		s.mu.Unlock()
	}
	// A challenge without a proposal is a note: no approval, no count.
	ch, _ := raw["challenge"].(bool)
	note := ch && raw["decision"] == ops.DecisionSkip
	if n >= max && !note {
		return fail("max_proposals_per_run (%d) reached: stop submitting and call ops_end_run", max)
	}

	now := s.cfg.Now()
	budget, err := s.cfg.Store.Budget(s.cfg.Limits.FixedMarginSat)
	if err != nil {
		return fail("could not read budget: %v", err)
	}
	allowed := ops.AllowedActions(job, budget)

	var p ops.Proposal
	if ops.IsShortForm(raw) {
		var sp ops.ShortProposal
		if err := ops.DecodeInto(raw, &sp); err != nil {
			return fail("proposal has an unknown or mistyped field: %v", err)
		}
		c, found := s.cfg.Store.CandidateByID(sp.FromCandidate)
		if !found {
			return fail("candidate %q not found; use ids from ops_get_candidates or the channel card", sp.FromCandidate)
		}
		if latest, _, _ := s.cfg.Store.Candidates("", ""); latest != "" && c.Date != latest {
			return fail("candidate %q is from %s and has expired; use today's candidates (%s)", c.ID, c.Date, latest)
		}
		if sp.Decision != ops.DecisionSkip && !contains(allowed, c.Type) {
			return fail("action %q is not allowed now (allowed: %s); use decision \"skip\"", c.Type, strings.Join(allowed, ", "))
		}
		if sp.Decision != ops.DecisionSkip && isPolicyType(c.Type) {
			if lp, ok := s.cfg.Store.LatestPolicy(c.ChanID, "local"); ok {
				if st := ops.StaleFields(c.Current, map[string]int64{"fee_ppm": lp.FeePPM,
					"base_fee_msat": lp.BaseFeeMsat, "inbound_fee_ppm": lp.InboundFeePPM}); len(st) > 0 {
					return fail("candidate %s is stale: %s. The policy changed after the candidates were made: use decision \"skip\" (new candidates come with the next daily calculation)",
						c.ID, strings.Join(st, "; "))
				}
			}
		}
		id := s.nextID(now, c.Type)
		p, err = ops.ExpandShort(sp, c, id, runID, now)
		if err != nil {
			return fail("%v", err)
		}
	} else {
		var fp ops.FreeProposal
		if err := ops.DecodeInto(raw, &fp); err != nil {
			return fail("proposal has an unknown or mistyped field: %v", err)
		}
		if job == ops.JobDaily && fp.Type != ops.ActionExperimentStop && fp.Type != ops.ActionFeePolicyUpdate {
			return fail("free-form proposals are weekly-only (except experiment_stop and fee_policy_update); use {\"from_candidate\": ...}")
		}
		if fp.Challenge {
			if err := s.checkChallenge(runID, fp, now); err != nil {
				return fail("%v", err)
			}
			err = ops.ValidateChallenge(fp, allowed)
		} else {
			err = ops.ValidateFree(fp, allowed)
		}
		if err != nil {
			return fail("%v", err)
		}
		p = ops.ExpandFree(fp, s.nextID(now, fp.Type), runID, now)
	}
	if s.cfg.RequireApproval && p.Decision != ops.DecisionSkip && strings.TrimSpace(p.SummaryJA) == "" {
		return fail("summary_ja is required: 1-3 sentences in Japanese for the owner, with the key numbers (shown on Telegram with the approve/reject buttons)")
	}

	if why := ops.FeePolicyConflict(p); why != "" {
		if _, active, _ := ops.LoadFeePolicy(ops.FeePolicyStatePath(s.cfg.Queue.StateDir)); active {
			return fail("%s", why)
		}
	}

	warnings := []string{}
	if p.Decision != ops.DecisionSkip && p.Target.ChanID != "" {
		_, health, _ := s.cfg.Store.LatestHealth()
		if h, ok := health[p.Target.ChanID]; ok && h.Result.Label == ops.HealthCritical {
			return fail("channel %s is critical: do not propose, call ops_flag_for_human instead", p.Target.ChanID)
		}
		pending, _ := s.cfg.Queue.PendingProposals()
		for _, q := range pending {
			if q.Target.ChanID == p.Target.ChanID && q.Type == p.Type && q.Decision != ops.DecisionSkip {
				return fail("proposal %s for the same channel and type is still pending; skip this one", q.ID)
			}
		}
		if led, err := s.cfg.Store.Ledger(now.Add(-7*24*time.Hour).Unix(), 200); err == nil {
			for _, e := range led {
				if e.ChanID == p.Target.ChanID && e.Type == p.Type &&
					(e.Verdict == "rejected" || e.Verdict == "human_rejected") {
					warnings = append(warnings, fmt.Sprintf(
						"a similar proposal (%s) was rejected on %s: %s. If this is not smaller, skip instead.",
						e.ProposalID, time.Unix(e.TS, 0).UTC().Format("2006-01-02"), e.Reason))
					break
				}
			}
		}
	}

	if (s.cfg.RequireApproval || p.Challenge) && p.Decision != ops.DecisionSkip {
		p.RequireApproval = true
		warnings = append(warnings, "this endpoint queues every proposal for the owner's approval on Telegram; it is not applied until approved")
	}
	var risk *ops.Risk
	var feeSim []ops.FeeSim
	if p.Type == ops.ActionFeePolicyUpdate {
		chk, err := s.checkFeePolicy(p.Action["policy"], now)
		if err != nil {
			return fail("%v", err)
		}
		if chk.SameAsCurrent {
			return fail("this table is the same as the current one (%s); nothing to change", chk.Replaces)
		}
		for _, q := range s.cfg.Queue.RunProposals(runID) {
			if q.Type == ops.ActionFeePolicyUpdate {
				return fail("this run already has a fee table proposal (%s): one per run at most, because approving one makes the other stale", q.ID)
			}
		}
		p.Current = map[string]any{"policy_sha": chk.Replaces}
		feeSim, risk = chk.Simulation, &chk.Risk
		warnings = append(warnings, chk.Warnings...)
		if chk.Risk.Exceeded() {
			warnings = append(warnings, "beyond guide limits ("+chk.Risk.Text()+"): the owner sees this as risk "+chk.Risk.Level+"; make the change smaller if you can")
		}
	}
	if p.Decision != ops.DecisionSkip && isPolicyType(p.Type) && p.Target.ChanID != "" {
		if lp, ok := s.cfg.Store.LatestPolicy(p.Target.ChanID, "local"); ok {
			var last time.Time
			if ts, ok := s.cfg.Store.LastPolicyChange(p.Target.ChanID, false); ok {
				last = time.Unix(ts, 0)
			}
			r := ops.PolicyRisk(p.Type, p.Action, lp.FeePPM, lp.InboundFeePPM, last, now, s.cfg.Limits)
			risk = &r
			if r.Exceeded() {
				if s.cfg.RequireApproval {
					warnings = append(warnings, "beyond guide limits ("+r.Text()+"): the owner sees this as risk "+r.Level+"; make it smaller if you can")
				} else {
					warnings = append(warnings, "beyond guide limits ("+r.Text()+"): the Executor will reject it unless the owner approves it")
				}
			}
		}
	}
	if _, err := s.cfg.Queue.SubmitProposal(p); err != nil {
		return fail("could not queue proposal: %v", err)
	}
	delta := 1
	if note {
		delta = 0
	}
	s.mu.Lock()
	s.submitted += delta
	left := max - s.submitted
	s.mu.Unlock()
	if c := s.cfg.Queue.CountSubmitted(runID, delta); c >= 0 {
		left = max - c
	}
	return okJSON(map[string]any{
		"status": "accepted_for_review", "id": p.ID, "type": p.Type,
		"decision": p.Decision, "action": p.Action, "proposals_left": left,
		"warnings": warnings, "risk": risk, "simulation": feeSim,
	})
}

func (s *Service) hasChallenge(runID string) bool {
	for _, p := range s.cfg.Queue.RunProposals(runID) {
		if p.Challenge {
			return true
		}
	}
	return false
}

// checkChallenge: the slot is open only in a run whose todo asked for it,
// once, while proposals are still in dry-run.
func (s *Service) checkChallenge(runID string, fp ops.FreeProposal, now time.Time) error {
	if o, ok := s.cfg.Queue.LoadOpenRun(runID, now); !ok || !o.Challenge {
		return fmt.Errorf("this run has no \"challenge\" todo item: leave out \"challenge\"")
	}
	if !s.dryRun() {
		return fmt.Errorf("dry-run has ended, and the challenge item with it: skip the item")
	}
	if s.hasChallenge(runID) {
		return fmt.Errorf("this run already has its challenge entry: one per run")
	}
	if fp.Type != ops.ActionFeePolicyUpdate || fp.Decision == ops.DecisionSkip {
		return nil
	}
	if s.cfg.Store.FeeTableTooNew(now) {
		return fmt.Errorf("the fee table changed less than %d days ago (%.1f): choose another action for the challenge, or decision \"skip\"",
			ops.ChallengeTableMinDays, s.cfg.Store.FeeTableAgeDays(now))
	}
	if id := s.cfg.Store.FeePolicyWaiting(); id != "" {
		return fmt.Errorf("fee table proposal %s still waits for the owner: choose another action for the challenge, or decision \"skip\"", id)
	}
	return nil
}

type feePolicyCheck struct {
	OK            bool         `json:"ok"`
	SHA           string       `json:"sha"`
	Replaces      string       `json:"replaces"`
	SameAsCurrent bool         `json:"same_as_current,omitempty"`
	Simulation    []ops.FeeSim `json:"simulation"`
	Risk          ops.Risk     `json:"risk"`
	Warnings      []string     `json:"warnings,omitempty"`
	TableJA       []string     `json:"table_ja"`
}

// checkFeePolicy validates a table (absolute limits) and simulates it.
func (s *Service) checkFeePolicy(raw any, now time.Time) (feePolicyCheck, error) {
	var c feePolicyCheck
	pol, err := ops.ParseFeePolicy(raw)
	if err != nil {
		return c, err
	}
	chs, err := s.cfg.Store.FeeChannels()
	if err != nil {
		return c, fmt.Errorf("could not read channels: %v", err)
	}
	open := map[string]bool{}
	for _, ch := range chs {
		open[ch.ChanID] = true
	}
	if err := pol.Validate(s.cfg.Limits, open); err != nil {
		return c, fmt.Errorf("fee policy: %v", err)
	}
	c.OK, c.SHA, c.Replaces, c.TableJA = true, pol.SHA(), "none", pol.TableJA()
	cur, ok, _ := ops.LoadFeePolicy(ops.FeePolicyStatePath(s.cfg.Queue.StateDir))
	for _, h := range pol.HiddenBands(cur.Policy) {
		c.Warnings = append(c.Warnings, h.Text())
	}
	if ok {
		c.Replaces = cur.SHA
		c.SameAsCurrent = cur.SHA == c.SHA
	}
	c.Simulation = pol.Simulate(chs)
	var last time.Time
	if ts, ok := s.cfg.Store.LastFeePolicyChange(); ok {
		last = time.Unix(ts, 0)
	}
	c.Risk = ops.FeePolicyRisk(c.Simulation, last, now, s.cfg.Limits)
	return c, nil
}

func (s *Service) handleCheckFeePolicy(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	chk, err := s.checkFeePolicy(args(req)["policy"], s.cfg.Now())
	if err != nil {
		return fail("%v", err)
	}
	return okJSON(chk)
}

func (s *Service) handleFeePolicy(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	res := map[string]any{"active": false}
	chs, err := s.cfg.Store.FeeChannels()
	if err != nil {
		return fail("could not read channels: %v", err)
	}
	rec, ok, err := ops.LoadFeePolicy(ops.FeePolicyStatePath(s.cfg.Queue.StateDir))
	if err != nil {
		return fail("could not read the fee policy: %v", err)
	}
	if ok {
		res["active"] = true
		res["policy"] = rec.Policy
		res["sha"] = rec.SHA
		res["approved_at"] = rec.ApprovedAt.Format(time.RFC3339)
		res["proposal_id"] = rec.ProposalID
		res["channels"] = rec.Policy.Simulate(chs)
	} else {
		res["channels"] = chs
		res["note"] = "no fee policy yet: propose one with fee_policy_update (the owner approves it on Telegram)"
	}
	if ts, ok := s.cfg.Store.LastFeePolicyChange(); ok {
		res["last_change"] = time.Unix(ts, 0).UTC().Format(time.RFC3339)
	}
	var last ops.FeePolicyRun
	if ops.ReadJSON(ops.FeePolicyLastRunPath(s.cfg.Queue.StateDir), &last) == nil {
		res["last_run"] = last
	}
	res["limits"] = map[string]any{"fee_min_ppm": s.cfg.Limits.FeeMinPPM, "fee_max_ppm": s.cfg.Limits.FeeMaxPPM,
		"max_bands": ops.FeePolicyMaxBands, "min_fee_ppm_delta": []int64{ops.FeePolicyMinDeltaPPM, ops.FeePolicyMaxDeltaPPM},
		"guide_fee_step_pct": s.cfg.Limits.FeeStepMaxPct, "guide_min_change_hours": s.cfg.Limits.MinChangeHours}
	return okJSON(res)
}

func isPolicyType(t string) bool {
	return t == ops.ActionFeeUpdate || t == ops.ActionInboundFeeUpdate || t == ops.ActionMaxHTLCUpdate
}

func (s *Service) nextID(now time.Time, typ string) string {
	prefix := now.UTC().Format("20060102") + "-"
	n := s.cfg.Queue.CountProposalsWithPrefix(prefix) + 1
	return fmt.Sprintf("%s%s-%04d", prefix, ops.ProposalIDPrefix(typ), n)
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
