package ops

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func baseMetrics() ChannelMetrics {
	return ChannelMetrics{
		ChanID: "900000000000000001", PeerPubkey: "02aa", CapacitySat: 1_000_000,
		LocalSat: 500_000, RemoteSat: 500_000, Active: true, AgeDays: 100,
		DaysSinceFwdOut: 1, DaysSinceFwdIn: 2, PeerUptime7dPct: 100, PeerOnline: true,
		MinHTLCExpiryDelta: -1, FeePPM: 400, HoursSinceChange: -1,
	}
}

func TestScoreHealth(t *testing.T) {
	th := DefaultHealthThresholds()
	cases := []struct {
		name string
		mod  func(*ChannelMetrics)
		want HealthLabel
	}{
		{"healthy", func(m *ChannelMetrics) {}, HealthHealthy},
		{"idle14", func(m *ChannelMetrics) { m.DaysSinceFwdOut, m.DaysSinceFwdIn = 15, 16 }, HealthWatch},
		{"idle30", func(m *ChannelMetrics) { m.DaysSinceFwdOut, m.DaysSinceFwdIn = 31, 40 }, HealthDanger},
		{"idle30-in-never", func(m *ChannelMetrics) { m.DaysSinceFwdOut, m.DaysSinceFwdIn = 31, -1 }, HealthDanger},
		{"never-forwarded-old", func(m *ChannelMetrics) { m.DaysSinceFwdOut, m.DaysSinceFwdIn = -1, -1 }, HealthDanger},
		// One direction recent, the other never/stale: flowing, but one-way.
		{"one-way-out-only", func(m *ChannelMetrics) { m.DaysSinceFwdOut, m.DaysSinceFwdIn = 0, -1 }, HealthWatch},
		{"one-way-in-only", func(m *ChannelMetrics) { m.DaysSinceFwdOut, m.DaysSinceFwdIn = -1, 0 }, HealthWatch},
		{"one-way-stale-in", func(m *ChannelMetrics) { m.DaysSinceFwdOut, m.DaysSinceFwdIn = 1, 40 }, HealthWatch},
		{"both-recent", func(m *ChannelMetrics) { m.DaysSinceFwdOut, m.DaysSinceFwdIn = 1, 25 }, HealthHealthy},
		{"one-way-new-channel", func(m *ChannelMetrics) { m.DaysSinceFwdOut, m.DaysSinceFwdIn, m.AgeDays = 0, -1, 3 }, HealthHealthy},
		{"never-forwarded-new", func(m *ChannelMetrics) { m.DaysSinceFwdOut, m.DaysSinceFwdIn, m.AgeDays = -1, -1, 3 }, HealthHealthy},
		{"band7", func(m *ChannelMetrics) { m.DaysOutsideMild = 7 }, HealthWatch},
		{"band14severe", func(m *ChannelMetrics) { m.DaysOutsideMild, m.DaysOutsideSevere = 20, 14 }, HealthDanger},
		{"uptime97", func(m *ChannelMetrics) { m.PeerUptime7dPct = 97 }, HealthWatch},
		{"uptime90", func(m *ChannelMetrics) { m.PeerUptime7dPct = 90 }, HealthDanger},
		{"stuck", func(m *ChannelMetrics) { m.StuckHTLCs = 1 }, HealthCritical},
		{"expiry", func(m *ChannelMetrics) { m.MinHTLCExpiryDelta = 10 }, HealthCritical},
		{"peer-disabled", func(m *ChannelMetrics) { m.PeerPolicyDisabled = true }, HealthCritical},
		{"peer-disabled-offline", func(m *ChannelMetrics) { m.PeerPolicyDisabled, m.PeerOnline = true, false }, HealthHealthy},
		{"inactive-long", func(m *ChannelMetrics) { m.Active, m.InactiveHours = false, 30 }, HealthCritical},
	}
	for _, c := range cases {
		m := baseMetrics()
		c.mod(&m)
		got := ScoreHealth(m, th)
		if got.Label != c.want {
			t.Errorf("%s: got %s want %s (%v)", c.name, got.Label, c.want, got.Reasons)
		}
	}
}

// The 2026-12-19 production case: forwards out today, never in. Must not
// claim "no forward for <age> days".
func TestScoreHealthOneWayReason(t *testing.T) {
	m := baseMetrics()
	m.AgeDays, m.DaysSinceFwdOut, m.DaysSinceFwdIn = 226, 0, -1
	got := ScoreHealth(m, DefaultHealthThresholds())
	if got.Label != HealthWatch || len(got.Reasons) != 1 ||
		got.Reasons[0] != "watch: one-way flow: outbound forwards only (inbound forwards: none on record)" {
		t.Fatalf("got %s %v", got.Label, got.Reasons)
	}
	if idleDays(m) != 0 {
		t.Fatalf("idle: %d", idleDays(m))
	}
	m.DaysSinceFwdOut = -1
	got = ScoreHealth(m, DefaultHealthThresholds())
	if got.Label != HealthDanger || got.Reasons[0] != "danger: no forward on record (channel age 226 days)" {
		t.Fatalf("never: %s %v", got.Label, got.Reasons)
	}
	m.DaysSinceFwdOut, m.DaysSinceFwdIn = 40, 35
	got = ScoreHealth(m, DefaultHealthThresholds())
	if got.Label != HealthDanger || got.Reasons[0] != "danger: no forward in either direction for 35 days" {
		t.Fatalf("idle: %s %v", got.Label, got.Reasons)
	}
}

func TestTrailingDaysOutside(t *testing.T) {
	r := []float64{0.5, 0.95, 0.5, 0.85, 0.92, 0.97}
	if n := TrailingDaysOutside(r, 0.2, 0.8); n != 3 {
		t.Fatalf("mild: %d", n)
	}
	if n := TrailingDaysOutside(r, 0.1, 0.9); n != 2 {
		t.Fatalf("severe: %d", n)
	}
}

func TestLimitsSteps(t *testing.T) {
	l := DefaultLimits()
	if got := l.FeeDown(400); got != 300 {
		t.Fatalf("down 400: %d", got)
	}
	if got := l.FeeDown(1); got != 0 {
		t.Fatalf("down 1: %d", got)
	}
	if got := l.FeeUp(400); got != 500 {
		t.Fatalf("up 400: %d", got)
	}
	if got := l.FeeUp(0); got != 50 {
		t.Fatalf("up 0: %d", got)
	}
	if got := l.FeeUp(5000); got != 6000 {
		t.Fatalf("up cap: %d", got)
	}
}

func TestGenerateFeeCandidates(t *testing.T) {
	l := DefaultLimits()
	heavy := baseMetrics()
	heavy.ChanID, heavy.LocalSat, heavy.DaysOutsideMild, heavy.InboundFeePPM = "1", 900_000, 8, -50
	light := baseMetrics()
	light.ChanID, light.LocalSat, light.DaysOutsideMild, light.Flow7dOutSat = "2", 100_000, 8, 5000
	idle := baseMetrics()
	idle.ChanID, idle.DaysSinceFwdOut, idle.DaysSinceFwdIn = "3", 20, 20
	recent := baseMetrics()
	recent.ChanID, recent.DaysSinceFwdOut, recent.DaysSinceFwdIn, recent.HoursSinceChange = "4", 20, 20, 3
	healthy := baseMetrics()
	healthy.ChanID = "5"

	ms := []ChannelMetrics{heavy, light, idle, recent, healthy}
	h := map[string]HealthResult{}
	for _, m := range ms {
		h[m.ChanID] = ScoreHealth(m, DefaultHealthThresholds())
	}
	cs := GenerateFeeCandidates("2026-12-16", ms, h, l)
	byChan := map[string][]Candidate{}
	for _, c := range cs {
		byChan[c.ChanID] = append(byChan[c.ChanID], c)
		if !strings.HasPrefix(c.ID, "cand-20261216-") {
			t.Fatalf("bad id %s", c.ID)
		}
	}
	if len(byChan["1"]) != 2 || byChan["1"][0].Action["fee_ppm"] != int64(300) {
		t.Fatalf("heavy: %+v", byChan["1"])
	}
	if len(byChan["2"]) != 2 || byChan["2"][0].Action["inbound_fee_ppm"] != int64(-50) {
		t.Fatalf("light: %+v", byChan["2"])
	}
	if len(byChan["3"]) != 1 || byChan["3"][0].Reason != "idle_lower_fee" {
		t.Fatalf("idle: %+v", byChan["3"])
	}
	if len(byChan["4"]) != 0 || len(byChan["5"]) != 0 {
		t.Fatalf("recent/healthy should have none")
	}
}

func testCandidate() Candidate {
	return Candidate{
		ID: "cand-20261216-0001", ChanID: "1", Type: ActionFeeUpdate,
		Action:  map[string]any{"fee_ppm": int64(300)},
		Current: map[string]any{"fee_ppm": int64(400)},
		Facts:   map[string]any{"local_ratio": 0.9}, ExpectedEffect: "x",
	}
}

func TestExpandShort(t *testing.T) {
	now := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	c := testCandidate()
	good := ShortProposal{FromCandidate: c.ID, Decision: "accept",
		Rationale: "Watch: idle 16 days, local ratio 0.86.", ReviewAfterDays: 7,
		Prediction: &Prediction{Metric: "fwd_count", Op: PredAtLeast, Value: 1, ByDays: 14, Confidence: "low"}}
	p, err := ExpandShort(good, c, "20261216-fee-0001", "run-x", now)
	if err != nil {
		t.Fatal(err)
	}
	if p.ReviewAfter != "2026-12-23" || p.Action["fee_ppm"] != int64(300) {
		t.Fatalf("expand: %+v", p)
	}
	if err := ValidateFull(p); err != nil {
		t.Fatalf("full: %v", err)
	}

	bad := good
	bad.Rationale = "Looks idle, lower it."
	if _, err := ExpandShort(bad, c, "id", "r", now); err == nil ||
		!strings.Contains(err.Error(), "at least 2 numbers") {
		t.Fatalf("want numbers error, got %v", err)
	}

	mod := good
	mod.Decision, mod.Modifications = "modify", map[string]any{"fee_ppm": 350.0}
	p, err = ExpandShort(mod, c, "id", "r", now)
	if err != nil || p.Action["fee_ppm"] != int64(350) {
		t.Fatalf("modify ok: %v %+v", err, p.Action)
	}
	mod.Modifications = map[string]any{"fee_ppm": 200.0}
	if _, err := ExpandShort(mod, c, "id", "r", now); err == nil {
		t.Fatal("modify larger than candidate must fail")
	}
	mod.Modifications = map[string]any{"base_fee_msat": 0.0}
	if _, err := ExpandShort(mod, c, "id", "r", now); err == nil {
		t.Fatal("modify unknown key must fail")
	}

	skip := ShortProposal{FromCandidate: c.ID, Decision: "skip",
		Rationale: "Skip: rejected 2 days ago for 25% step."}
	if _, err := ExpandShort(skip, c, "id", "r", now); err != nil {
		t.Fatalf("skip: %v", err)
	}
}

func TestValidateFree(t *testing.T) {
	p := FreeProposal{Type: ActionFeeUpdate, Target: Target{ChanID: "1"},
		Action: map[string]any{"fee_ppm": 300}, Rationale: "flow 1900000 sat out in 7 days, ratio 0.18",
		Evidence:       []Evidence{{Source: "ops_get_channel", ChanID: "1", Field: "flow_7d.out_sat", Value: 1900000}},
		ExpectedEffect: "slow drain by 30%", ReviewAfterDays: 7,
		Prediction: &Prediction{Metric: "local_ratio", Op: PredAtLeast, Value: 0.15, ByDays: 7, Confidence: "medium"}}
	if err := ValidateFree(p, AllowedActions(JobWeekly, Budget{})); err != nil {
		t.Fatal(err)
	}
	p.Type = ActionOpenChannel
	if err := ValidateFree(p, AllowedActions(JobWeekly, Budget{})); err == nil {
		t.Fatal("open_channel must be refused without budget")
	}
}

func TestKBResolve(t *testing.T) {
	dir := t.TempDir()
	kb := NewKB(dir)
	for _, bad := range []string{"../x.md", "/etc/passwd", "a/../../x.md", ".git/config.md", "x.txt", ""} {
		if _, err := kb.Resolve(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
	if err := kb.Write("peers/abc.md", "# hi\n"); err != nil {
		t.Fatal(err)
	}
	if err := kb.Append("kb/peers/abc.md", "- note 1"); err != nil {
		t.Fatal(err)
	}
	got, _, err := kb.Read("peers/abc.md")
	if err != nil || got != "# hi\n- note 1\n" {
		t.Fatalf("read: %q %v", got, err)
	}
	if err := os.Symlink("/etc", filepath.Join(dir, "link")); err == nil {
		if _, err := kb.Resolve("link/passwd.md"); err == nil {
			t.Fatal("symlink must be refused")
		}
	}
	if l := kb.List(); len(l) != 1 || l[0] != "peers/abc.md" {
		t.Fatalf("list: %v", l)
	}
}

func TestQueueRoundTrip(t *testing.T) {
	q := &Queue{ProposalDir: filepath.Join(t.TempDir(), "p"), StateDir: t.TempDir()}
	p := Proposal{ID: "20261216-fee-0001", Type: ActionFeeUpdate, Target: Target{ChanID: "1"}}
	if _, err := q.SubmitProposal(p); err != nil {
		t.Fatal(err)
	}
	if _, err := q.SubmitProposal(p); err == nil {
		t.Fatal("duplicate must fail")
	}
	ps, _ := q.PendingProposals()
	if len(ps) != 1 || q.CountProposalsWithPrefix("20261216-") != 1 {
		t.Fatalf("pending: %v", ps)
	}
	_ = q.SaveRun(RunRecord{RunID: "a", Job: "daily", EndedAt: time.Unix(1, 0)})
	_ = q.SaveRun(RunRecord{RunID: "b", Job: "daily", EndedAt: time.Unix(2, 0)})
	if r := q.LastRun("daily"); r == nil || r.RunID != "b" {
		t.Fatalf("lastrun: %+v", r)
	}
}

func TestChanHeight(t *testing.T) {
	id := uint64(870000)<<40 | uint64(12)<<16 | 1
	if h := ChanHeight(formatUint(id)); h != 870000 {
		t.Fatalf("height %d", h)
	}
}

func formatUint(v uint64) string {
	var b [20]byte
	i := len(b)
	for v >= 10 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	i--
	b[i] = byte('0' + v)
	return string(b[i:])
}

func TestParsePlaybookRules(t *testing.T) {
	template := "# Playbook\n\nFormat:\n\n    - [low|medium|high] <rule> (EXP-xxx)\n\n- [high] not a rule, above the Rules heading\n\n## Rules\n\n- [medium] keep fee above 2500 ppm on drained channels (EXP-001)\n  - [low] indented, ignored\n```\n- [low] in a fence, ignored\n```\n- [low] second rule (EXP-002)\n\n## Notes\n\n- [high] under Notes, ignored\n"
	got := parsePlaybookRules(template, 10)
	want := []string{"[medium] keep fee above 2500 ppm on drained channels (EXP-001)", "[low] second rule (EXP-002)"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := parsePlaybookRules("## Rules\n\n(none yet)\n", 10); len(got) != 0 {
		t.Fatalf("empty rules: got %q", got)
	}
	// No Rules heading: whole file, still skipping indented examples.
	if got := parsePlaybookRules("    - [low|medium|high] <rule>\n- [low] a\n- [high] b\n", 1); len(got) != 1 || got[0] != "[low] a" {
		t.Fatalf("no heading: got %q", got)
	}
	// The shipped template yields no rules.
	b, err := os.ReadFile("../deploy/kb/playbook.md")
	if err != nil {
		t.Fatal(err)
	}
	if got := parsePlaybookRules(string(b), 10); len(got) != 0 {
		t.Fatalf("shipped template: got %q", got)
	}
}

func TestPredictionValidation(t *testing.T) {
	c := testCandidate()
	now := time.Date(2026, 12, 16, 3, 0, 0, 0, time.UTC)
	base := ShortProposal{FromCandidate: c.ID, Decision: "accept",
		Rationale: "Watch: idle 16 days, local ratio 0.86.", ReviewAfterDays: 7}
	cases := []struct {
		pr   *Prediction
		want string
	}{
		{nil, "prediction is required"},
		{&Prediction{Metric: "local_ratio", Op: PredAtLeast, Value: 25, ByDays: 7, Confidence: "low"}, "not percent: write 0.25"},
		{&Prediction{Metric: "flow", Op: PredAtLeast, Value: 1, ByDays: 7, Confidence: "low"}, "metric \"flow\" is unknown"},
		{&Prediction{Metric: "fwd_out_sat", Op: ">=", Value: 1, ByDays: 7, Confidence: "low"}, "op must be"},
		{&Prediction{Metric: "fwd_out_sat", Op: PredAtLeast, Value: 1, ByDays: 0, Confidence: "low"}, "by_days must be"},
		{&Prediction{Metric: "fwd_out_sat", Op: PredAtLeast, Value: 1, ByDays: 7, Confidence: "sure"}, "confidence must be"},
		{&Prediction{Metric: "fwd_out_sat", Op: PredAtMost, Value: 0, ByDays: 7, Confidence: "low"}, "predicts nothing will happen"},
	}
	for _, tc := range cases {
		sp := base
		sp.Prediction = tc.pr
		_, err := ExpandShort(sp, c, "id", "r", now)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: want %q, got %v", tc.pr, tc.want, err)
		}
	}
	// Skip needs no prediction but may carry one (a no-action forecast).
	skip := ShortProposal{FromCandidate: c.ID, Decision: "skip", Rationale: "Skip: 2 rejects in 7 days.",
		Prediction: &Prediction{Metric: "local_ratio", Op: PredAtMost, Value: 0.1, ByDays: 7, Confidence: "medium"}}
	p, err := ExpandShort(skip, c, "id", "r", now)
	if err != nil || p.Prediction == nil {
		t.Fatalf("skip with prediction: %v %+v", err, p.Prediction)
	}
	if !PredictionRequired(ActionFeeUpdate, DecisionAccept) || PredictionRequired(ActionOpenChannel, DecisionAccept) ||
		PredictionRequired(ActionFeeUpdate, DecisionSkip) {
		t.Fatal("PredictionRequired")
	}
	if got := predictionState("dry_run"); got != PredVoid {
		t.Fatalf("dry_run -> %s", got)
	}
	if predictionState("skipped") != PredOpen || predictionState("executed") != PredOpen ||
		predictionState("pending_approval") != PredPending {
		t.Fatal("predictionState")
	}
}

func TestJudgeAndScorecard(t *testing.T) {
	ge := Prediction{Op: PredAtLeast, Value: 100}
	le := Prediction{Op: PredAtMost, Value: 0.2}
	if ge.Judge(100) != PredHit || ge.Judge(99) != PredMiss || le.Judge(0.2) != PredHit || le.Judge(0.21) != PredMiss {
		t.Fatal("judge")
	}
	row := func(conf, metric, status string) PredictionRow {
		return PredictionRow{Confidence: conf, Metric: metric, Status: status}
	}
	rows := []PredictionRow{
		row("high", "fwd_out_sat", PredMiss), row("high", "fwd_out_sat", PredMiss), row("high", "fwd_out_sat", PredHit),
		row("low", "local_ratio", PredHit), row("low", "local_ratio", PredHit), row("low", "local_ratio", PredMiss),
		row("medium", "local_ratio", PredVoid), row("medium", "local_ratio", PredOpen),
	}
	sc := BuildScorecard(rows, 30)
	if sc.Overall.Graded != 6 || sc.Overall.Hit != 3 || *sc.Overall.RatePct != 50 || sc.Void != 1 || sc.Open != 1 {
		t.Fatalf("overall: %+v", sc)
	}
	notes := strings.Join(sc.Notes, "|")
	for _, want := range []string{"overconfident", "do not separate", "fwd_out_sat predictions are usually wrong"} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes missing %q: %s", want, notes)
		}
	}
	if sc := BuildScorecard(nil, 30); sc.Overall.RatePct != nil || len(sc.Notes) != 1 {
		t.Fatalf("empty: %+v", sc)
	}
	if !strings.Contains(BalanceSide(0.03), "nearly empty") || BalanceSide(0.5) != "balanced" {
		t.Fatal("BalanceSide")
	}
}
