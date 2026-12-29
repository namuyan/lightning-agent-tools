package ops

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// The challenge slot (IMPL 05 §5.10): while proposals are in dry-run, every
// weekly run asks the agent for one bold idea. A proposal in the slot carries
// two predictions, "if it is done" and "if nothing is done". Exactly one of
// them can be graded, depending on whether the proposal takes effect, and the
// result is kept out of the scorecard. Limits, safety rules and the owner's
// approval are the same as for any other proposal. The slot goes away when
// dry-run ends, and what still waits for approval then can not be approved.

// ActionChallengeSkip is the type of a challenge entry without a proposal:
// the ideas the agent looked at and why it proposes none.
const ActionChallengeSkip = "challenge_skip"

// ChallengeTableMinDays is how old the fee table must be before the slot may
// change it (a table change resets what the predictions can teach).
const ChallengeTableMinDays = 7

// Kinds of a prediction row.
const (
	PredIfDone    = ""           // what happens if the proposal is carried out
	PredIfNothing = "if_nothing" // what happens if it is not
)

const nothingSuffix = "+nothing"

// IsChallengeSkip reports whether p is a challenge entry without a proposal.
func IsChallengeSkip(p Proposal) bool { return p.Challenge && p.Decision == DecisionSkip }

func checkIfNothing(ve *ValidationError, p FreeProposal) {
	pn := p.PredictionIfNothing
	if pn == nil {
		ve.add("prediction_if_nothing is required for a challenge: what you expect on this channel if nothing is done (same form as prediction)")
		return
	}
	n := len(ve.Problems)
	checkPrediction(ve, pn, p.Type, DecisionSkip, p.Target.ChanID)
	for i := n; i < len(ve.Problems); i++ {
		ve.Problems[i] = "prediction_if_nothing: " + ve.Problems[i]
	}
}

// ValidateChallenge checks a free-form proposal with "challenge": true.
func ValidateChallenge(p FreeProposal, allowed []string) error {
	ve := &ValidationError{}
	switch p.Decision {
	case "", DecisionAccept:
	case DecisionSkip:
		checkRationale(ve, p.Rationale)
		checkSummaryJA(ve, p.SummaryJA)
		n := 0
		for _, a := range p.Alternatives {
			if strings.TrimSpace(a) != "" {
				n++
			}
			if len(a) > 400 {
				ve.add("each entry of alternatives_considered must be under 400 characters")
			}
		}
		if n < 1 || n > 5 {
			ve.add("alternatives_considered must list the 1-5 ideas you looked at")
		}
		if p.Prediction != nil {
			ve.add("a challenge without a proposal takes only prediction_if_nothing, not prediction")
		}
		checkIfNothing(ve, p)
		return ve.orNil()
	default:
		ve.add("decision must be \"skip\" (no idea worth testing) or left out")
		return ve.orNil()
	}
	switch p.Type {
	case ActionOpenChannel, ActionExperimentStop:
		ve.add("type %q cannot be used in the challenge slot", p.Type)
		return ve.orNil()
	}
	if err := ValidateFree(p, allowed); err != nil {
		ve.Problems = append(ve.Problems, err.(*ValidationError).Problems...)
	}
	if p.Prediction == nil {
		if !PredictionRequired(p.Type, DecisionAccept) {
			ve.add("prediction is required for a challenge, also for this type: what you expect if the proposal is carried out")
		}
	}
	checkIfNothing(ve, p)
	if a, b := p.Prediction, p.PredictionIfNothing; a != nil && b != nil {
		ca, cb := a.ChanID, b.ChanID
		if ca == "" {
			ca = p.Target.ChanID
		}
		if cb == "" {
			cb = p.Target.ChanID
		}
		if ca != cb || a.Metric != b.Metric || a.ByDays != b.ByDays {
			ve.add("prediction and prediction_if_nothing must use the same chan_id, metric and by_days, so that they can be compared")
		}
	}
	return ve.orNil()
}

// ChallengeSummary is what became of the slot's predictions. It is separate
// from the scorecards: a miss here is a lesson, not a bad mark.
type ChallengeSummary struct {
	IfDone       HitRate          `json:"if_done"`
	IfNothing    HitRate          `json:"if_nothing"`
	RecentGraded []map[string]any `json:"recent_graded"`
	Open         []map[string]any `json:"open"`
}

func buildChallengeSummary(rows []PredictionRow, weekAgo int64) *ChallengeSummary {
	if len(rows) == 0 {
		return nil
	}
	c := &ChallengeSummary{RecentGraded: []map[string]any{}, Open: []map[string]any{}}
	for _, r := range rows {
		if r.Kind == PredIfNothing {
			c.IfNothing.add(r.Status)
		} else {
			c.IfDone.add(r.Status)
		}
		switch {
		case (r.Status == PredHit || r.Status == PredMiss) && r.DueTS >= weekAgo && len(c.RecentGraded) < 10:
			c.RecentGraded = append(c.RecentGraded, PredictionBrief(r))
		case r.Status == PredOpen && len(c.Open) < 10:
			c.Open = append(c.Open, PredictionBrief(r))
		}
	}
	return c
}

// ---------------------------------------------------------------- facts

// InflowSource is where the sats sold through a channel came from.
type InflowSource struct {
	ChanIn    string `json:"chan_in"`
	Sat       int64  `json:"sat"`
	Last      string `json:"last"`
	StillOpen bool   `json:"still_open"`
}

// FailedCount counts failed attempts to leave through a channel.
type FailedCount struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
	Sat    int64  `json:"sat"`
}

// RefillCost is what refilling a channel really cost.
type RefillCost struct {
	Kind      string `json:"kind"` // rebalance | loop_in
	Date      string `json:"date"`
	AmountSat int64  `json:"amount_sat"`
	CostPPM   int64  `json:"cost_ppm"`
}

// ChallengeChannel is one channel in the slot's facts.
type ChallengeChannel struct {
	ChanID       string         `json:"chan_id"`
	Health       string         `json:"health"`
	LocalRatio   float64        `json:"local_ratio"`
	FeePPM       int64          `json:"fee_ppm"`
	Top20Pct     bool           `json:"top_20pct_no_experiments"`
	InExperiment bool           `json:"in_experiment,omitempty"`
	SoldFrom     []InflowSource `json:"out_30d_came_from"`
	Failed       []FailedCount  `json:"failed_out_30d"`
	Refills      []RefillCost   `json:"refills_90d"`
	// RebalanceBreakEvenPPM: the last circular refill's cost plus what the
	// cheapest source channel would have earned. Selling below it loses.
	RebalanceBreakEvenPPM int64 `json:"rebalance_break_even_ppm,omitempty"`
}

// PastChallenge is an earlier entry of the slot.
type PastChallenge struct {
	Proposal string `json:"proposal"`
	Date     string `json:"date"`
	Type     string `json:"type"`
	ChanID   string `json:"chan_id"`
	Outcome  string `json:"outcome"`
}

// ChallengeFacts is the material the server gives with the slot, so that
// the agent need not know what it can not see in the channel cards.
type ChallengeFacts struct {
	Channels []ChallengeChannel `json:"channels"`
	Notes    []string           `json:"notes"`
	Limits   map[string]any     `json:"limits"`
	// Past are the slot's last entries, so that an idea is not repeated.
	Past []PastChallenge `json:"past_entries"`
	// FeeTableAllowed: the table is old enough to be changed by the slot.
	FeeTableAllowed bool    `json:"fee_table_allowed"`
	FeeTableAgeDays float64 `json:"fee_table_age_days"`
}

func ymd(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02") }

// FeeTableAgeDays returns the days since the table last changed (-1: never).
func (s *Store) FeeTableAgeDays(now time.Time) float64 {
	ts, ok := s.LastFeePolicyChange()
	if !ok {
		return -1
	}
	return math.Round(now.Sub(time.Unix(ts, 0)).Hours()/24*10) / 10
}

// FeeTableTooNew reports whether the slot must leave the table alone.
func (s *Store) FeeTableTooNew(now time.Time) bool {
	ts, ok := s.LastFeePolicyChange()
	return ok && now.Sub(time.Unix(ts, 0)) < ChallengeTableMinDays*24*time.Hour
}

// FeePolicyWaiting returns a fee table proposal that waits for approval.
func (s *Store) FeePolicyWaiting() string {
	var id string
	_ = s.DB.QueryRow(`SELECT proposal_id FROM ledger WHERE verdict='pending_approval' AND type=?
		AND id IN (SELECT MAX(id) FROM ledger GROUP BY proposal_id) ORDER BY id DESC LIMIT 1`, ActionFeePolicyUpdate).Scan(&id)
	return id
}

// ChallengeFacts collects the slot's material from ops.db.
func (s *Store) ChallengeFacts(l Limits, now time.Time) (*ChallengeFacts, error) {
	chs, err := s.FeeChannels()
	if err != nil {
		return nil, err
	}
	_, health, err := s.LatestHealth()
	if err != nil {
		return nil, err
	}
	f := &ChallengeFacts{Channels: []ChallengeChannel{}, FeeTableAllowed: !s.FeeTableTooNew(now), FeeTableAgeDays: s.FeeTableAgeDays(now),
		Limits: map[string]any{
			"fee_table_guide_step_pct":      l.FeeStepMaxPct,
			"inbound_max_step_ppm":          2 * l.InboundStepPPM,
			"rebalance_max_fee_factor":      l.RebalanceFeeFactor,
			"rebalance_daily_budget_sat":    l.RebalanceDailyBudgetSat,
			"experiment_min_days":           l.ExperimentMinDays,
			"rebalance_keep_ratio_each_end": RebalanceKeepRatio,
		},
		Notes: []string{
			"out_30d_came_from: sold sats must first come in. If still_open is false that entrance is gone, so past sales may not repeat at any price.",
			"failed_out_30d: DOWNSTREAM_FAIL means the sender accepted our fee and the payment failed after our peer; a lower fee does not fix that. No failures and no sales does not tell whether the price or the demand is the reason.",
			"rebalance_break_even_ppm: selling below it loses money on refilled sats. loop_in is cheap only while there are on-chain funds (node.onchain_spendable_sat).",
			"A fee table override comes before the bands: it also replaces the high fee of an \"empty\" band. ops_check_fee_policy warns about it.",
		}}
	f.Past = []PastChallenge{}
	if err := s.each(`SELECT proposal_id, created_ts, type, chan_id FROM predictions
		WHERE challenge=1 AND kind=? ORDER BY created_ts DESC LIMIT 5`, func(scan func(...any) error) error {
		var p PastChallenge
		var ts int64
		if err := scan(&p.Proposal, &ts, &p.Type, &p.ChanID); err != nil {
			return err
		}
		p.Proposal, p.Date = strings.TrimSuffix(p.Proposal, nothingSuffix), ymd(ts)
		f.Past = append(f.Past, p)
		return nil
	}, PredIfNothing); err != nil {
		return nil, err
	}
	for i := range f.Past {
		f.Past[i].Outcome = s.lastVerdict(f.Past[i].Proposal)
	}
	open := map[string]bool{}
	ratio := map[string]float64{}
	for _, c := range chs {
		open[c.ChanID] = true
		if t := c.LocalSat + c.RemoteSat; t > 0 {
			ratio[c.ChanID] = math.Round(float64(c.LocalSat)/float64(t)*1000) / 1000
		}
	}
	since30, since90 := now.Add(-30*24*time.Hour).Unix(), now.Add(-90*24*time.Hour).Unix()
	for _, c := range chs {
		h := health[c.ChanID]
		x := ChallengeChannel{ChanID: c.ChanID, Health: string(h.Result.Label), LocalRatio: ratio[c.ChanID], FeePPM: c.FeePPM,
			Top20Pct: h.Metrics.Important, InExperiment: h.Metrics.InExperiment,
			SoldFrom: []InflowSource{}, Failed: []FailedCount{}, Refills: []RefillCost{}}
		err := s.each(`SELECT chan_in, CAST(SUM(amt_out_msat)/1000 AS INTEGER), MAX(ts) FROM forwards
			WHERE chan_out=? AND ts>=? GROUP BY chan_in ORDER BY 2 DESC LIMIT 5`, func(scan func(...any) error) error {
			var i InflowSource
			var ts int64
			if err := scan(&i.ChanIn, &i.Sat, &ts); err != nil {
				return err
			}
			i.Last, i.StillOpen = ymd(ts), open[i.ChanIn]
			x.SoldFrom = append(x.SoldFrom, i)
			return nil
		}, c.ChanID, since30)
		if err != nil {
			return nil, err
		}
		if err := s.each(`SELECT reason, COUNT(*), SUM(amount_sat) FROM failed_htlcs
			WHERE chan_out=? AND ts>=? AND mark='' GROUP BY reason ORDER BY 2 DESC LIMIT 5`, func(scan func(...any) error) error {
			var i FailedCount
			if err := scan(&i.Reason, &i.Count, &i.Sat); err != nil {
				return err
			}
			x.Failed = append(x.Failed, i)
			return nil
		}, c.ChanID, since30); err != nil {
			return nil, err
		}
		if err := s.each(`SELECT kind, ts, amount_sat, cost_sat FROM liquidity_costs WHERE chan_id=? AND ts>=?
			AND kind IN ('rebalance','loop_in') AND estimated=0 AND amount_sat>0 AND cost_sat>0 ORDER BY ts DESC LIMIT 5`, func(scan func(...any) error) error {
			var i RefillCost
			var ts, cost int64
			if err := scan(&i.Kind, &ts, &i.AmountSat, &cost); err != nil {
				return err
			}
			i.Date, i.CostPPM = ymd(ts), cost*1_000_000/i.AmountSat
			x.Refills = append(x.Refills, i)
			return nil
		}, c.ChanID, since90); err != nil {
			return nil, err
		}
		for _, r := range x.Refills {
			if r.Kind != ActionRebalance {
				continue
			}
			src := int64(-1)
			for _, o := range chs {
				if o.ChanID != c.ChanID && ratio[o.ChanID] >= 0.6 && (src < 0 || o.FeePPM < src) {
					src = o.FeePPM
				}
			}
			if src >= 0 {
				x.RebalanceBreakEvenPPM = r.CostPPM + src
			}
			break
		}
		f.Channels = append(f.Channels, x)
	}
	return f, nil
}

func (s *Store) each(q string, row func(scan func(...any) error) error, args ...any) error {
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := row(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}

func challengeNote(f *ChallengeFacts) string {
	table := "A fee_policy_update is allowed; it uses up this run's only fee table proposal, and if the owner approves it, it is applied for real (the fee table is not in dry-run)."
	if f == nil || !f.FeeTableAllowed {
		table = fmt.Sprintf("Do not use fee_policy_update this time: the table changed less than %d days ago.", ChallengeTableMinDays)
	}
	return "one bold idea, asked for every week while proposals are in dry-run (AGENT.md 5.9). Choose the idea that would teach us the most, even if you are unsure: a wrong forecast here is a lesson and does not count in your scorecard. " +
		"All limits and hard rules still hold. Read `facts` first. Submit ONE free-form proposal (5.2) with \"challenge\": true and two predictions with the same chan_id, metric and by_days: " +
		"`prediction` (if it is done) and `prediction_if_nothing` (if it is not). " + table + " open_channel is not possible here. " +
		"If no idea is worth testing, submit instead {\"challenge\": true, \"decision\": \"skip\", \"alternatives_considered\": [\"idea 1\", ...], \"rationale\": \"why none, with at least 2 numbers\", \"prediction_if_nothing\": {\"chan_id\": \"...\", ...}}; it needs no approval and does not count as a proposal"
}
