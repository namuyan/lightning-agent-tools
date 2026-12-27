package ops

import (
	"database/sql"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Prediction is the machine-checkable forecast attached to a proposal: "on
// channel chan_id, metric will be at_least/at_most value after by_days".
// The agent only states the forecast. The code records the baseline when
// the proposal takes effect and grades it when it is due, so the agent
// never has to remember or grade its own predictions.
type Prediction struct {
	ChanID     string  `json:"chan_id,omitempty"` // defaults to the proposal target
	Metric     string  `json:"metric"`
	Op         string  `json:"op"` // at_least | at_most
	Value      float64 `json:"value"`
	ByDays     int     `json:"by_days"`
	Confidence string  `json:"confidence"` // low | medium | high
}

// Prediction operators.
const (
	PredAtLeast = "at_least"
	PredAtMost  = "at_most"
)

// Prediction states in the predictions table.
const (
	PredPending = "pending" // waiting for human approval
	PredOpen    = "open"    // in effect, waiting for the due date
	PredHit     = "hit"
	PredMiss    = "miss"
	PredVoid    = "void" // never took effect or could not be measured
)

// MetricDef describes one metric a prediction may use.
type MetricDef struct {
	Name string `json:"name"`
	// Kind "level" is the value at the due time; "window" is the sum over
	// the prediction period (from the moment the proposal took effect to
	// the due time).
	Kind        string  `json:"kind"`
	Unit        string  `json:"unit"`
	Min         float64 `json:"min"`
	Max         float64 `json:"max,omitempty"` // 0 = no upper bound
	Description string  `json:"description"`
}

// PredictionMetrics lists every metric a prediction may use. Names carry
// their unit so that sat/msat or ratio/percent cannot be confused.
var PredictionMetrics = []MetricDef{
	{Name: "local_ratio", Kind: "level", Unit: "ratio 0-1", Min: 0, Max: 1,
		Description: "our side of the channel divided by capacity, at the due time (0.25 means 25%)"},
	{Name: "local_sat", Kind: "level", Unit: "sat", Min: 0,
		Description: "our side of the channel in sat, at the due time"},
	{Name: "fwd_out_sat", Kind: "window", Unit: "sat", Min: 0,
		Description: "sat forwarded OUT through this channel (leaving our node via this peer) during the period"},
	{Name: "fwd_in_sat", Kind: "window", Unit: "sat", Min: 0,
		Description: "sat forwarded IN through this channel (arriving from this peer) during the period"},
	{Name: "fwd_count", Kind: "window", Unit: "count", Min: 0,
		Description: "number of forwards through this channel in either direction during the period"},
	{Name: "fee_earned_sat", Kind: "window", Unit: "sat", Min: 0,
		Description: "routing fees earned on forwards that left through this channel during the period"},
}

// MetricByName returns the definition of a metric.
func MetricByName(name string) (MetricDef, bool) {
	for _, m := range PredictionMetrics {
		if m.Name == name {
			return m, true
		}
	}
	return MetricDef{}, false
}

func metricNames() string {
	n := make([]string, len(PredictionMetrics))
	for i, m := range PredictionMetrics {
		n[i] = m.Name
	}
	return strings.Join(n, ", ")
}

// PredictionRequired reports whether a proposal of this type and decision
// must carry a prediction. Experiments have their own evaluation, and
// open/close outcomes take longer than a prediction period.
func PredictionRequired(typ, decision string) bool {
	if decision == DecisionSkip {
		return false
	}
	switch typ {
	case ActionExperimentStart, ActionExperimentStop, ActionOpenChannel, ActionCloseChannel:
		return false
	}
	return true
}

// checkPrediction validates a prediction. targetChan is the proposal's
// channel (used when the prediction has no chan_id).
func checkPrediction(ve *ValidationError, pr *Prediction, typ, decision, targetChan string) {
	if pr == nil {
		if PredictionRequired(typ, decision) {
			ve.add("prediction is required: {\"metric\": one of %s, \"op\": \"at_least\"|\"at_most\", \"value\": number, \"by_days\": 1-60, \"confidence\": \"low\"|\"medium\"|\"high\"}", metricNames())
		}
		return
	}
	if pr.ChanID == "" && targetChan == "" {
		ve.add("prediction.chan_id is required when the proposal has no target channel")
	}
	m, ok := MetricByName(pr.Metric)
	if !ok {
		ve.add("prediction.metric %q is unknown: use one of %s", pr.Metric, metricNames())
	}
	if typ == ActionRebalance && decision != DecisionSkip {
		// The refill itself moves the balance, so a balance forecast would
		// come true without anything being sold.
		if (pr.Metric != "fwd_out_sat" && pr.Metric != "fee_earned_sat") || pr.Op != PredAtLeast || pr.Value <= 0 {
			ve.add("a rebalance is judged by whether the refilled sats are sold: use prediction.metric fwd_out_sat or fee_earned_sat with op at_least and a value above 0")
		}
		if pr.ChanID != "" && targetChan != "" && pr.ChanID != targetChan {
			ve.add("prediction.chan_id must be the refilled channel %s for a rebalance", targetChan)
		}
	}
	if pr.Op != PredAtLeast && pr.Op != PredAtMost {
		ve.add("prediction.op must be \"at_least\" or \"at_most\" (got %q)", pr.Op)
	}
	if ok {
		if pr.Value < m.Min || (m.Max > 0 && pr.Value > m.Max) {
			hint := ""
			if m.Name == "local_ratio" && pr.Value > 1 && pr.Value <= 100 {
				hint = fmt.Sprintf(" (it is a ratio, not percent: write %.2f, not %v)", pr.Value/100, pr.Value)
			}
			if m.Max > 0 {
				ve.add("prediction.value %v is out of range for %s (%v-%v %s)%s", pr.Value, m.Name, m.Min, m.Max, m.Unit, hint)
			} else {
				ve.add("prediction.value %v is out of range for %s (at least %v %s)", pr.Value, m.Name, m.Min, m.Unit)
			}
		}
		if pr.Op == PredAtMost && pr.Value == m.Min && m.Kind == "window" && decision != DecisionSkip {
			ve.add("prediction \"%s at_most 0\" predicts nothing will happen; if that is the point, use decision skip with this prediction", m.Name)
		}
	}
	if pr.ByDays < 1 || pr.ByDays > 60 {
		ve.add("prediction.by_days must be between 1 and 60 (got %d)", pr.ByDays)
	}
	switch pr.Confidence {
	case "low", "medium", "high":
	default:
		ve.add("prediction.confidence must be low, medium or high (got %q)", pr.Confidence)
	}
}

// Judge decides hit or miss for an actual value.
func (pr Prediction) Judge(actual float64) string {
	ok := false
	switch pr.Op {
	case PredAtLeast:
		ok = actual >= pr.Value
	case PredAtMost:
		ok = actual <= pr.Value
	}
	if ok {
		return PredHit
	}
	return PredMiss
}

// PredictionRow is one row of the predictions table.
type PredictionRow struct {
	ProposalID string   `json:"proposal_id"`
	Type       string   `json:"type"`
	Decision   string   `json:"decision"`
	ChanID     string   `json:"chan_id"`
	Metric     string   `json:"metric"`
	Op         string   `json:"op"`
	Value      float64  `json:"value"`
	ByDays     int      `json:"by_days"`
	Confidence string   `json:"confidence"`
	Status     string   `json:"status"`
	CreatedTS  int64    `json:"-"`
	StartTS    int64    `json:"-"`
	DueTS      int64    `json:"-"`
	Start      string   `json:"start,omitempty"`
	Due        string   `json:"due,omitempty"`
	Baseline   *float64 `json:"baseline,omitempty"`
	Actual     *float64 `json:"actual,omitempty"`
	Note       string   `json:"note,omitempty"`
	Kind       string   `json:"kind,omitempty"` // PredIfDone | PredIfNothing
	Challenge  bool     `json:"challenge,omitempty"`
}

// rowID is the key of the row in the predictions table.
func (r PredictionRow) rowID() string {
	if r.Kind == PredIfNothing {
		return r.ProposalID + nothingSuffix
	}
	return r.ProposalID
}

func (r PredictionRow) prediction() Prediction {
	return Prediction{ChanID: r.ChanID, Metric: r.Metric, Op: r.Op, Value: r.Value,
		ByDays: r.ByDays, Confidence: r.Confidence}
}

// Statement renders the prediction as one sentence for the agent.
func (r PredictionRow) Statement() string {
	op := ">="
	if r.Op == PredAtMost {
		op = "<="
	}
	return fmt.Sprintf("%s %s %v within %d days (%s confidence)", r.Metric, op, r.Value, r.ByDays, r.Confidence)
}

const predictionCols = `proposal_id, type, decision, chan_id, metric, op, value, by_days,
	confidence, status, created_ts, start_ts, due_ts, baseline, actual, note, kind, challenge`

func scanPrediction(sc interface{ Scan(...any) error }) (PredictionRow, error) {
	var r PredictionRow
	var base, act sql.NullFloat64
	err := sc.Scan(&r.ProposalID, &r.Type, &r.Decision, &r.ChanID, &r.Metric, &r.Op, &r.Value,
		&r.ByDays, &r.Confidence, &r.Status, &r.CreatedTS, &r.StartTS, &r.DueTS, &base, &act, &r.Note, &r.Kind, &r.Challenge)
	r.ProposalID = strings.TrimSuffix(r.ProposalID, nothingSuffix)
	if err != nil {
		return r, err
	}
	if base.Valid {
		v := base.Float64
		r.Baseline = &v
	}
	if act.Valid {
		v := act.Float64
		r.Actual = &v
	}
	day := func(ts int64) string {
		if ts <= 0 {
			return ""
		}
		return time.Unix(ts, 0).UTC().Format("2006-01-02")
	}
	r.Start, r.Due = day(r.StartTS), day(r.DueTS)
	return r, nil
}

// predictionState maps a ledger verdict to the prediction state.
func predictionState(verdict string) string {
	switch verdict {
	case "executed", "skipped":
		return PredOpen
	case "pending_approval", "approved":
		return PredPending
	}
	// dry_run, rejected, human_rejected, error: the action never took
	// effect, so the forecast cannot be checked.
	return PredVoid
}

// TrackPrediction records or advances the predictions of a proposal after
// the executor wrote a ledger verdict. The baseline is taken when a
// prediction opens. Predictions that are already open or graded are not
// changed, with one exception: "if nothing is done" is voided when the
// proposal takes effect.
func (s *Store) TrackPrediction(p Proposal, verdict string, ts int64) error {
	if p.Prediction != nil {
		if err := s.track(p, *p.Prediction, PredIfDone, predictionState(verdict), "not applied: "+verdict, ts); err != nil {
			return err
		}
	}
	if p.PredictionIfNothing != nil {
		// Nothing is done as long as the proposal does not take effect, so
		// this one runs from the first verdict (minutes after submitting),
		// also while the owner has not decided yet.
		state, note := PredOpen, ""
		if verdict == "executed" {
			state, note = PredVoid, "the proposal took effect: the prediction \"if done\" counts"
		}
		return s.track(p, *p.PredictionIfNothing, PredIfNothing, state, note, ts)
	}
	return nil
}

func (s *Store) track(p Proposal, pr Prediction, kind, state, note string, ts int64) error {
	if pr.ChanID == "" {
		pr.ChanID = p.Target.ChanID
	}
	id := p.ID
	if kind == PredIfNothing {
		id += nothingSuffix
	}
	var cur string
	err := s.DB.QueryRow(`SELECT status FROM predictions WHERE proposal_id=?`, id).Scan(&cur)
	switch {
	case err == sql.ErrNoRows:
		_, err = s.DB.Exec(`INSERT INTO predictions(proposal_id, type, decision, chan_id, metric, op,
			value, by_days, confidence, status, created_ts, start_ts, due_ts, note, kind, challenge)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,0,0,'',?,?)`,
			id, p.Type, p.Decision, pr.ChanID, pr.Metric, pr.Op, pr.Value, pr.ByDays,
			pr.Confidence, PredPending, ts, kind, p.Challenge)
		if err != nil {
			return err
		}
		cur = PredPending
	case err != nil:
		return err
	}
	if state == PredVoid && (cur == PredPending || (cur == PredOpen && kind == PredIfNothing)) {
		_, err = s.DB.Exec(`UPDATE predictions SET status=?, note=? WHERE proposal_id=?`, PredVoid, note, id)
		return err
	}
	if cur != PredPending || state != PredOpen {
		return nil
	}
	due := ts + int64(pr.ByDays)*86400
	var base sql.NullFloat64
	if m, ok := MetricByName(pr.Metric); ok {
		from, to := ts, ts
		if m.Kind == "window" {
			from = ts - int64(pr.ByDays)*86400 // the same length just before
		}
		if v, ok := s.metricValue(pr.ChanID, m, from, to); ok {
			base = sql.NullFloat64{Float64: v, Valid: true}
		}
	}
	_, err = s.DB.Exec(`UPDATE predictions SET status=?, start_ts=?, due_ts=?, baseline=? WHERE proposal_id=?`,
		PredOpen, ts, due, base, id)
	return err
}

// levelMaxAge is how old the last channel snapshot before a level reading
// may be.
const levelMaxAge = 6 * 3600

// metricValue measures a metric for one channel: for "level" the latest
// snapshot at or before to (not older than levelMaxAge), for "window" the
// sum over forwards with from < ts <= to.
func (s *Store) metricValue(chanID string, m MetricDef, from, to int64) (float64, bool) {
	var v sql.NullFloat64
	var err error
	switch m.Name {
	case "local_ratio":
		err = s.DB.QueryRow(`SELECT CAST(local_sat AS REAL)/capacity_sat FROM channel_snapshots
			WHERE chan_id=? AND ts<=? AND ts>? AND capacity_sat>0 ORDER BY ts DESC LIMIT 1`,
			chanID, to, to-levelMaxAge).Scan(&v)
	case "local_sat":
		err = s.DB.QueryRow(`SELECT local_sat FROM channel_snapshots
			WHERE chan_id=? AND ts<=? AND ts>? ORDER BY ts DESC LIMIT 1`,
			chanID, to, to-levelMaxAge).Scan(&v)
	case "fwd_out_sat":
		err = s.DB.QueryRow(`SELECT COALESCE(SUM(amt_out_msat),0)/1000 FROM forwards
			WHERE chan_out=? AND ts>? AND ts<=?`, chanID, from, to).Scan(&v)
	case "fwd_in_sat":
		err = s.DB.QueryRow(`SELECT COALESCE(SUM(amt_in_msat),0)/1000 FROM forwards
			WHERE chan_in=? AND ts>? AND ts<=?`, chanID, from, to).Scan(&v)
	case "fwd_count":
		err = s.DB.QueryRow(`SELECT COUNT(*) FROM forwards
			WHERE (chan_in=? OR chan_out=?) AND ts>? AND ts<=?`, chanID, chanID, from, to).Scan(&v)
	case "fee_earned_sat":
		err = s.DB.QueryRow(`SELECT COALESCE(SUM(fee_msat),0)/1000 FROM forwards
			WHERE chan_out=? AND ts>? AND ts<=?`, chanID, from, to).Scan(&v)
	default:
		return 0, false
	}
	if err != nil || !v.Valid {
		return 0, false
	}
	return math.Round(v.Float64*10000) / 10000, true
}

// VoidForOwnerAction voids the predictions that an action of the owner
// (a Loop or rebalance that lnops did not start) makes unmeasurable: the
// ones whose period contains ts, on the given channels (every channel when
// chanIDs is empty). That includes predictions already graded, when the
// action is recorded after grading. Predictions still waiting for approval
// are kept: their baseline is taken later, after the action. It returns the
// number voided; calling it again for the same action changes nothing.
func (s *Store) VoidForOwnerAction(chanIDs []string, ts int64, ref string) (int64, error) {
	q := `UPDATE predictions SET status=?, note=? WHERE status IN (?,?,?)
		AND start_ts > 0 AND start_ts < ? AND due_ts > ?`
	a := []any{PredVoid, "owner action during the period: " + ref, PredOpen, PredHit, PredMiss, ts, ts}
	if len(chanIDs) > 0 {
		q += ` AND chan_id IN (?` + strings.Repeat(",?", len(chanIDs)-1) + `)`
		for _, c := range chanIDs {
			a = append(a, c)
		}
	}
	res, err := s.DB.Exec(q, a...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// GradePredictions grades every open prediction whose due time has passed.
// It returns the number graded (hit, miss or void).
func (s *Store) GradePredictions(now time.Time) (int, error) {
	rows, err := s.DB.Query(`SELECT `+predictionCols+` FROM predictions
		WHERE status=? AND due_ts<=? ORDER BY due_ts`, PredOpen, now.Unix())
	if err != nil {
		return 0, err
	}
	var due []PredictionRow
	for rows.Next() {
		r, err := scanPrediction(rows)
		if err != nil {
			rows.Close()
			return 0, err
		}
		due = append(due, r)
	}
	rows.Close()
	n := 0
	for _, r := range due {
		status, note := PredVoid, ""
		var actual sql.NullFloat64
		m, ok := MetricByName(r.Metric)
		if !ok {
			note = "unknown metric"
		} else if v, ok := s.metricValue(r.ChanID, m, r.StartTS, r.DueTS); ok {
			actual = sql.NullFloat64{Float64: v, Valid: true}
			status = r.prediction().Judge(v)
		} else {
			note = "no channel data at the due time (closed or collector down)"
		}
		if _, err := s.DB.Exec(`UPDATE predictions SET status=?, actual=?, graded_ts=?, note=? WHERE proposal_id=?`,
			status, actual, now.Unix(), note, r.rowID()); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// Predictions lists predictions, newest first. status "" means all; chanID
// "" means all channels; since filters on created_ts.
func (s *Store) Predictions(status, chanID string, since int64, limit int) ([]PredictionRow, error) {
	q := `SELECT ` + predictionCols + ` FROM predictions WHERE created_ts>=?`
	a := []any{since}
	if status != "" {
		q += ` AND status=?`
		a = append(a, status)
	}
	if chanID != "" {
		q += ` AND chan_id=?`
		a = append(a, chanID)
	}
	q += ` ORDER BY created_ts DESC LIMIT ?`
	a = append(a, limit)
	rows, err := s.DB.Query(q, a...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PredictionRow{}
	for rows.Next() {
		r, err := scanPrediction(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// HitRate is a hit count over graded predictions.
type HitRate struct {
	Hit     int      `json:"hit"`
	Graded  int      `json:"graded"`
	RatePct *float64 `json:"rate_pct"` // nil when nothing was graded
}

func (h *HitRate) add(status string) {
	switch status {
	case PredHit:
		h.Hit++
		h.Graded++
	case PredMiss:
		h.Graded++
	}
	if h.Graded > 0 {
		r := round2(float64(h.Hit) * 100 / float64(h.Graded))
		h.RatePct = &r
	}
}

// Scorecard summarises prediction accuracy over a period.
type Scorecard struct {
	Days         int                `json:"days"`
	Overall      HitRate            `json:"overall"`
	ByConfidence map[string]HitRate `json:"by_confidence"`
	ByMetric     map[string]HitRate `json:"by_metric"`
	Void         int                `json:"void"`
	Open         int                `json:"open"`
	// Notes are plain-language observations (e.g. overconfidence) that
	// the agent should take into account.
	Notes []string `json:"notes,omitempty"`
}

// BuildScorecard aggregates graded predictions (pure, for tests).
func BuildScorecard(rows []PredictionRow, days int) Scorecard {
	sc := Scorecard{Days: days, ByConfidence: map[string]HitRate{}, ByMetric: map[string]HitRate{}}
	for _, r := range rows {
		switch r.Status {
		case PredVoid:
			sc.Void++
			continue
		case PredOpen, PredPending:
			sc.Open++
			continue
		}
		sc.Overall.add(r.Status)
		c := sc.ByConfidence[r.Confidence]
		c.add(r.Status)
		sc.ByConfidence[r.Confidence] = c
		m := sc.ByMetric[r.Metric]
		m.add(r.Status)
		sc.ByMetric[r.Metric] = m
	}
	rate := func(h HitRate) float64 {
		if h.RatePct == nil {
			return -1
		}
		return *h.RatePct
	}
	if h, ok := sc.ByConfidence["high"]; ok && h.Graded >= 3 && rate(h) < 70 {
		sc.Notes = append(sc.Notes, fmt.Sprintf(
			"overconfident: only %d of %d \"high\" predictions hit; use high only when the data clearly supports it", h.Hit, h.Graded))
	}
	if l, h := sc.ByConfidence["low"], sc.ByConfidence["high"]; l.Graded >= 3 && h.Graded >= 3 && rate(l) >= rate(h) {
		sc.Notes = append(sc.Notes, "confidence levels do not separate good from bad predictions: low hits as often as high")
	}
	names := make([]string, 0, len(sc.ByMetric))
	for k := range sc.ByMetric {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		if h := sc.ByMetric[k]; h.Graded >= 3 && rate(h) < 40 {
			sc.Notes = append(sc.Notes, fmt.Sprintf(
				"%s predictions are usually wrong (%d of %d hit): predict smaller changes or a longer by_days", k, h.Hit, h.Graded))
		}
	}
	if sc.Overall.Graded == 0 {
		sc.Notes = append(sc.Notes, "no graded predictions yet")
	}
	return sc
}

// PredictionSummary is the predictions part of the briefing.
type PredictionSummary struct {
	Scorecard30d Scorecard        `json:"scorecard_30d"`
	Scorecard90d Scorecard        `json:"scorecard_90d"`
	RecentGraded []map[string]any `json:"recent_graded"`
	Open         []map[string]any `json:"open"`
	Metrics      []MetricDef      `json:"metrics"`
	// Challenge is the weekly challenge slot, kept out of the scorecards.
	Challenge *ChallengeSummary `json:"challenge,omitempty"`
}

// PredictionBrief renders rows for the agent: one sentence plus the facts.
func PredictionBrief(r PredictionRow) map[string]any {
	m := map[string]any{
		"proposal": r.ProposalID, "chan_id": r.ChanID, "type": r.Type,
		"prediction": r.Statement(), "status": r.Status,
	}
	if r.Challenge {
		m["challenge"] = true
		m["if"] = "done"
		if r.Kind == PredIfNothing {
			m["if"] = "nothing"
		}
	}
	if r.Start != "" {
		m["start"] = r.Start
	}
	if r.Due != "" {
		m["due"] = r.Due
	}
	if r.Baseline != nil {
		m["baseline"] = *r.Baseline
	}
	if r.Actual != nil {
		m["actual"] = *r.Actual
	}
	if r.Note != "" {
		m["note"] = r.Note
	}
	return m
}

// BuildPredictionSummary reads the predictions part of the briefing.
func (s *Store) BuildPredictionSummary(now time.Time) (*PredictionSummary, error) {
	all90, err := s.Predictions("", "", now.Add(-90*24*time.Hour).Unix(), 1000)
	if err != nil {
		return nil, err
	}
	var rows90, slot []PredictionRow
	for _, r := range all90 {
		if r.Challenge {
			slot = append(slot, r)
		} else {
			rows90 = append(rows90, r)
		}
	}
	since30 := now.Add(-30 * 24 * time.Hour).Unix()
	var rows30 []PredictionRow
	for _, r := range rows90 {
		if r.CreatedTS >= since30 {
			rows30 = append(rows30, r)
		}
	}
	ps := &PredictionSummary{
		Scorecard30d: BuildScorecard(rows30, 30),
		Scorecard90d: BuildScorecard(rows90, 90),
		RecentGraded: []map[string]any{},
		Open:         []map[string]any{},
		Metrics:      PredictionMetrics,
	}
	weekAgo := now.Add(-7 * 24 * time.Hour).Unix()
	ps.Challenge = buildChallengeSummary(slot, weekAgo)
	for _, r := range rows90 {
		switch {
		case (r.Status == PredHit || r.Status == PredMiss) && r.DueTS >= weekAgo && len(ps.RecentGraded) < 10:
			ps.RecentGraded = append(ps.RecentGraded, PredictionBrief(r))
		case r.Status == PredOpen && len(ps.Open) < 10:
			ps.Open = append(ps.Open, PredictionBrief(r))
		}
	}
	return ps, nil
}

// BalanceSide describes where a channel's balance sits, in words, so that
// the agent does not have to reason about local/remote direction.
func BalanceSide(localRatio float64) string {
	switch {
	case localRatio < 0.1:
		return "our side nearly empty: we can barely forward OUT through this channel"
	case localRatio < 0.2:
		return "our side low: OUT capacity is short"
	case localRatio > 0.9:
		return "our side nearly full: we can barely receive IN through this channel"
	case localRatio > 0.8:
		return "our side high: IN capacity is short"
	}
	return "balanced"
}
