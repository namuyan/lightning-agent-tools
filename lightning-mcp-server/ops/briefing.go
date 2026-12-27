package ops

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// TodoItem is one step for the agent, in the order it should be done.
type TodoItem struct {
	Step         int      `json:"step"`
	Kind         string   `json:"kind"` // flag_human | recover | experiment_check | experiment_stop | experiment_conclude | postmortem | challenge | prediction_review | playbook_review | weekly_report | describe_alert
	ChanID       string   `json:"chan_id,omitempty"`
	Label        string   `json:"label,omitempty"`
	CandidateIDs []string `json:"candidate_ids,omitempty"`
	ExpID        string   `json:"exp_id,omitempty"`
	Path         string   `json:"path,omitempty"`
	Note         string   `json:"note,omitempty"`
	Facts        any      `json:"facts,omitempty"`
}

// TodoChallenge is the weekly challenge slot (challenge.go).
const TodoChallenge = "challenge"

// HasTodo reports whether the briefing asks for a kind of item.
func (b *Briefing) HasTodo(kind string) bool {
	for _, t := range b.Todo {
		if t.Kind == kind {
			return true
		}
	}
	return false
}

// Briefing is the single payload returned by ops_get_briefing
// (PROJECT.md §17.3).
type Briefing struct {
	RunID             string         `json:"run_id"`
	Job               string         `json:"job"`
	Chat              bool           `json:"chat,omitempty"`
	Halt              bool           `json:"halt"`
	Now               string         `json:"now"`
	Node              NodeStatus     `json:"node"`
	HealthDate        string         `json:"health_date"`
	HealthSummary     map[string]int `json:"health_summary"`
	Budget            Budget         `json:"budget"`
	Limits            map[string]any `json:"limits"`
	AllowedActions    []string       `json:"allowed_actions"`
	Todo              []TodoItem     `json:"todo"`
	ActiveExperiments []any          `json:"active_experiments"`
	PendingProposals  []any          `json:"pending_proposals"`
	RecentResults     []any          `json:"recent_results"`
	LastRun           *RunRecord     `json:"last_run"`
	PlaybookTop       []string       `json:"playbook_top"`
	// Predictions: your accuracy (scorecards with notes on your habits),
	// predictions graded in the last 7 days, predictions still open, and
	// the metrics a prediction may use.
	Predictions *PredictionSummary `json:"predictions,omitempty"`
	Alert       *Alert             `json:"alert,omitempty"`
	Views       []string           `json:"views,omitempty"`
	KBFiles     []string           `json:"kb_files,omitempty"`
	Warnings    []string           `json:"warnings,omitempty"`
	// Instructions identifies the AGENT.md installed on the server. If it
	// differs from the one you read, call ops_get_instructions again.
	Instructions *InstructionsInfo `json:"instructions,omitempty"`
}

// BriefingInput bundles what BuildBriefing needs.
type BriefingInput struct {
	Store  *Store
	Queue  *Queue
	KB     *KB
	Job    Job
	Now    time.Time
	Limits Limits
	Halt   bool
	// DryRun: guardrails.yaml has dry_run: true, so proposals are only
	// recorded. The weekly challenge item exists only then.
	DryRun bool
	// Chat: the owner asked for this run in a chat; it is not the schedule.
	Chat bool
	// InstructionsPath is the deployed AGENT.md (optional).
	InstructionsPath string
}

// NewRunID builds a run id.
func NewRunID(job Job, now time.Time) string {
	return fmt.Sprintf("run-%s-%s", now.UTC().Format("20060102-1504"), job)
}

// AllowedActions returns the action types allowed for a job given budget.
func AllowedActions(job Job, b Budget) []string {
	switch job {
	case JobAlert:
		return []string{}
	}
	acts := []string{ActionFeeUpdate, ActionInboundFeeUpdate, ActionMaxHTLCUpdate, ActionExperimentStop, ActionFeePolicyUpdate}
	if b.RemainingSat > 0 {
		acts = append(acts, ActionRebalance, ActionLoopOut, ActionLoopIn)
	}
	if job == JobWeekly {
		acts = append(acts, ActionExperimentStart, ActionCloseChannel)
		if b.RemainingSat > 0 {
			acts = append(acts, ActionOpenChannel)
		}
	}
	return acts
}

// PeerFileName returns the kb path for a peer, keyed by pubkey prefix (never
// by alias, which is attacker-controlled text).
func PeerFileName(pubkey string) string {
	if len(pubkey) > 16 {
		pubkey = pubkey[:16]
	}
	return "peers/" + pubkey + ".md"
}

// WeeklyReportPath returns the kb path of a week's report (UTC week).
func WeeklyReportPath(t time.Time) string {
	year, week := t.UTC().ISOWeek()
	return fmt.Sprintf("reports/weekly/%d-W%02d.md", year, week)
}

// BuildBriefing assembles the briefing for one run.
func BuildBriefing(in BriefingInput) (*Briefing, error) {
	now := in.Now.UTC()
	b := &Briefing{
		RunID:             NewRunID(in.Job, now),
		Job:               string(in.Job),
		Chat:              in.Chat,
		Halt:              in.Halt,
		Now:               now.Format(time.RFC3339),
		HealthSummary:     map[string]int{"healthy": 0, "watch": 0, "danger": 0, "critical": 0},
		Todo:              []TodoItem{},
		PlaybookTop:       []string{},
		RecentResults:     []any{},
		PendingProposals:  []any{},
		ActiveExperiments: []any{},
		Instructions:      InstructionsInfoOf(in.InstructionsPath),
	}
	if b.Instructions != nil && b.Instructions.Error != "" {
		b.Warnings = append(b.Warnings, "AGENT.md could not be read on the server ("+b.Instructions.Error+
			"): follow the copy you have, and flag the human")
	}
	if in.Halt {
		b.Warnings = append(b.Warnings, "HALT is set: do only ops_end_run with summary \"Halted by operator.\"")
	}

	var err error
	if b.Node, err = in.Store.NodeStatus(now); err != nil {
		return nil, err
	}
	if b.Node.DataStale {
		b.Warnings = append(b.Warnings, "node data is stale (collector not running?): prefer doing nothing and flag the human")
	}
	if b.Budget, err = in.Store.Budget(in.Limits.FixedMarginSat); err != nil {
		return nil, err
	}
	b.AllowedActions = AllowedActions(in.Job, b.Budget)
	b.Limits = map[string]any{
		"max_proposals_per_run":     in.Limits.MaxProposals(in.Job),
		"fee_step_max_pct":          in.Limits.FeeStepMaxPct,
		"fee_min_ppm":               in.Limits.FeeMinPPM,
		"fee_max_ppm":               in.Limits.FeeMaxPPM,
		"inbound_min_ppm":           in.Limits.InboundMinPPM,
		"min_change_interval_hours": in.Limits.MinChangeHours,
	}

	date, health, err := in.Store.LatestHealth()
	if err != nil {
		return nil, err
	}
	b.HealthDate = date
	if date != "" && date < now.AddDate(0, 0, -1).Format("2006-01-02") {
		b.Warnings = append(b.Warnings, "health data is older than 1 day: data missing for today")
	}
	for _, h := range health {
		b.HealthSummary[string(h.Result.Label)]++
	}

	_, cands, err := in.Store.Candidates(date, "")
	if err != nil {
		return nil, err
	}
	candByChan := map[string][]string{}
	for _, c := range cands {
		if c.Kind == "open" || c.Kind == "close" {
			continue // reviewed in the weekly job only
		}
		if c.Kind != "fee" && b.Budget.RemainingSat <= 0 {
			continue
		}
		candByChan[c.ChanID] = append(candByChan[c.ChanID], c.ID)
	}

	pending, _ := in.Queue.PendingProposals()
	pendingChan := map[string]bool{}
	for _, p := range pending {
		pendingChan[p.Target.ChanID] = true
		b.PendingProposals = append(b.PendingProposals, map[string]any{
			"id": p.ID, "type": p.Type, "chan_id": p.Target.ChanID, "decision": p.Decision,
		})
	}

	ledger, _ := in.Store.Ledger(now.Add(-7*24*time.Hour).Unix(), 30)
	for _, e := range ledger {
		b.RecentResults = append(b.RecentResults, map[string]any{
			"proposal": e.ProposalID, "type": e.Type, "chan_id": e.ChanID,
			"outcome": e.Verdict, "reason": e.Reason,
			"at": time.Unix(e.TS, 0).UTC().Format("2006-01-02 15:04"),
		})
	}

	if ps, err := in.Store.BuildPredictionSummary(now); err == nil {
		b.Predictions = ps
	} else {
		b.Warnings = append(b.Warnings, "predictions unavailable: "+err.Error())
	}

	b.LastRun = in.Queue.LastRun(string(in.Job))
	b.PlaybookTop = playbookTop(in.KB, 10)

	// ------------------------------------------------------------ todo
	add := func(t TodoItem) {
		t.Step = len(b.Todo) + 1
		b.Todo = append(b.Todo, t)
	}

	if in.Job == JobAlert {
		b.Alert = in.Queue.LatestAlert()
		note := "no alert file found: describe current node status for the human"
		if b.Alert != nil {
			note = "describe this alert for the human (ops_flag_for_human); do not try to fix it"
		}
		chanID := ""
		if b.Alert != nil {
			chanID = b.Alert.ChanID
		}
		add(TodoItem{Kind: "describe_alert", ChanID: chanID, Note: note})
		return b, nil
	}

	ids := make([]string, 0, len(health))
	for id := range health {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		ri, rj := health[ids[i]].Result.Label.Rank(), health[ids[j]].Result.Label.Rank()
		if ri != rj {
			return ri > rj
		}
		return ids[i] < ids[j]
	})
	_, feeTable, _ := LoadFeePolicy(FeePolicyStatePath(in.Queue.StateDir))
	noCandidate := "no candidate (recent policy change or no zero-cost option): do nothing, mention in summary"
	if feeTable {
		noCandidate = "no candidate: the fee table (charge-lnd, AGENT.md 5.8) sets this channel's fee, so there are no fee candidates, and no paid action fits now. This is normal: do nothing for it. A table change belongs in the weekly fee_policy_review"
	}
	for _, id := range ids {
		h := health[id]
		switch h.Result.Label {
		case HealthCritical:
			add(TodoItem{Kind: "flag_human", ChanID: id, Label: string(h.Result.Label),
				Note: strings.Join(h.Result.Reasons, "; ")})
		case HealthDanger, HealthWatch:
			if pendingChan[id] {
				continue
			}
			t := TodoItem{Kind: "recover", ChanID: id, Label: string(h.Result.Label),
				CandidateIDs: candByChan[id]}
			if len(t.CandidateIDs) == 0 {
				_, why := Standby(h.Metrics, h.Result.Label, 0)
				t.Note = noCandidate + ". Why nothing now: " + why
			}
			add(t)
		}
	}

	exps, _ := in.Store.Experiments("running", "ended")
	for _, e := range exps {
		b.ActiveExperiments = append(b.ActiveExperiments, e)
		switch {
		case e.StopConditionMet && e.Status == "running":
			add(TodoItem{Kind: "experiment_stop", ExpID: e.ID, ChanID: e.ChanID,
				Note: "stop condition met (" + e.StopReason + "): submit a free-form experiment_stop proposal with action {\"exp_id\": \"" + e.ID + "\", \"revert\": true, \"reason\": \"...\"}"})
		case e.Status == "ended" && in.Job == JobWeekly:
			add(TodoItem{Kind: "experiment_conclude", ExpID: e.ID, ChanID: e.ChanID, Path: e.KBPath,
				Note: "experiment ended: write the result in its kb log, then submit experiment_stop with action {\"exp_id\": \"" + e.ID + "\", \"conclusion\": \"supported|not_supported|inconclusive\", \"revert\": false|true, \"reason\": \"...\"}"})
		case e.Status == "running" && in.Job == JobDaily:
			add(TodoItem{Kind: "experiment_check", ExpID: e.ID, ChanID: e.ChanID,
				Note: "write one ops_experiment_note with today's numbers"})
		}
	}

	if in.Job == JobWeekly {
		closed, _ := in.Store.ClosedSince(now.Add(-8 * 24 * time.Hour).Unix())
		for _, c := range closed {
			if c.CloseInitiator == "remote" && c.Postmortem == "" {
				add(TodoItem{Kind: "postmortem", ChanID: c.ChanID, Path: PeerFileName(c.PeerPubkey),
					Note: "peer closed this channel: record why it was likely closed"})
			}
		}
		var paid []string
		for _, c := range cands {
			if c.Kind == "open" || c.Kind == "close" {
				paid = append(paid, c.ID)
			}
		}
		if len(paid) > 0 {
			add(TodoItem{Kind: "review_open_close", CandidateIDs: paid,
				Note: "open/close candidates always go to the human: accept only with payback days and budget impact in the rationale, otherwise skip"})
		}
		add(TodoItem{Kind: "fee_policy_review",
			Note: "call ops_get_fee_policy: see which band each channel is in, what charge-lnd changed (last_run) and how flows and your predictions went this week. Propose one fee_policy_update only if the data supports a change; keep changes small. One table proposal per run at most, together with the challenge item"})
		if in.DryRun && !in.Chat && !in.Halt && !b.Node.DataStale {
			facts, err := in.Store.ChallengeFacts(in.Limits, now)
			if err != nil {
				b.Warnings = append(b.Warnings, "challenge facts unavailable: "+err.Error())
			}
			t := TodoItem{Kind: TodoChallenge, Note: challengeNote(facts)}
			if facts != nil {
				t.Facts = facts
			}
			add(t)
		}
		lesson := ""
		if b.Predictions != nil && b.Predictions.Challenge != nil && len(b.Predictions.Challenge.RecentGraded) > 0 {
			lesson = ". Then predictions.challenge.recent_graded (not part of the scorecard, never a playbook rule about your accuracy): for each, write one sentence on the gap between forecast and result and what it teaches about the node"
		}
		add(TodoItem{Kind: "prediction_review",
			Note: "read briefing.predictions: copy scorecard_30d overall and every note into the weekly report, and for each missed prediction in recent_graded write one sentence on what you misjudged" + lesson})
		add(TodoItem{Kind: "playbook_review", Path: "playbook.md",
			Note: "update rules only from concluded experiments; never raise to high from one experiment"})
		add(TodoItem{Kind: "weekly_report", Path: WeeklyReportPath(now)})
		for v := range QueryableViews {
			b.Views = append(b.Views, v)
		}
		sort.Strings(b.Views)
		b.KBFiles = in.KB.List()
	}

	if len(b.Todo) > 25 {
		b.Warnings = append(b.Warnings, fmt.Sprintf("todo truncated from %d to 25 items", len(b.Todo)))
		b.Todo = b.Todo[:25]
	}
	return b, nil
}

// playbookTop returns up to n rules from playbook.md. Rules are the
// "- [confidence] ..." list items under the "## Rules" heading (up to the
// next "## " heading). If the file has no "## Rules" heading, the whole file
// is scanned. Indented lines and fenced code blocks are never rules, so the
// format example in the file's description is not picked up.
func playbookTop(kb *KB, n int) []string {
	out := []string{}
	if kb == nil {
		return out
	}
	content, _, err := kb.Read("playbook.md")
	if err != nil {
		return out
	}
	return parsePlaybookRules(content, n)
}

func parsePlaybookRules(content string, n int) []string {
	out := []string{}
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	hasRules := false
	for _, line := range lines {
		if isRulesHeading(line) {
			hasRules = true
			break
		}
	}
	inRules := !hasRules
	inFence := false
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(line, "## ") || line == "##" {
			if hasRules {
				inRules = isRulesHeading(line)
			}
			continue
		}
		if !inRules || line != strings.TrimLeft(line, " \t") {
			continue
		}
		if strings.HasPrefix(t, "- [") {
			out = append(out, strings.TrimPrefix(t, "- "))
			if len(out) >= n {
				break
			}
		}
	}
	return out
}

func isRulesHeading(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "## ") && strings.EqualFold(strings.TrimSpace(t[3:]), "Rules")
}
