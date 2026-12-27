package ops

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Decisions for the short (candidate-based) proposal form.
const (
	DecisionAccept = "accept"
	DecisionModify = "modify"
	DecisionSkip   = "skip"
)

// ShortProposal is the candidate-based form the agent normally submits
// (AGENT.md §5.1).
type ShortProposal struct {
	FromCandidate   string         `json:"from_candidate"`
	Decision        string         `json:"decision"`
	Rationale       string         `json:"rationale"`
	ReviewAfterDays int            `json:"review_after_days"`
	Modifications   map[string]any `json:"modifications,omitempty"`
	ExperimentID    string         `json:"experiment_id,omitempty"`
	Prediction      *Prediction    `json:"prediction,omitempty"`
	SummaryJA       string         `json:"summary_ja,omitempty"`
}

// FreeProposal is the free-form proposal (AGENT.md §5.2, weekly job only).
type FreeProposal struct {
	Type            string         `json:"type"`
	Target          Target         `json:"target"`
	Action          map[string]any `json:"action"`
	Rationale       string         `json:"rationale"`
	Evidence        []Evidence     `json:"evidence"`
	ExpectedEffect  string         `json:"expected_effect"`
	ReviewAfterDays int            `json:"review_after_days"`
	ExperimentID    string         `json:"experiment_id,omitempty"`
	Confidence      string         `json:"confidence,omitempty"`
	Alternatives    []string       `json:"alternatives_considered,omitempty"`
	Prediction      *Prediction    `json:"prediction,omitempty"`
	SummaryJA       string         `json:"summary_ja,omitempty"`
	// The challenge slot (challenge.go). Decision is only for it ("skip").
	Challenge           bool        `json:"challenge,omitempty"`
	Decision            string      `json:"decision,omitempty"`
	PredictionIfNothing *Prediction `json:"prediction_if_nothing,omitempty"`
}

// ValidationError collects one-sentence, actionable error messages
// (PROJECT.md §16.3).
type ValidationError struct{ Problems []string }

func (e *ValidationError) Error() string { return strings.Join(e.Problems, "; ") }

func (e *ValidationError) add(format string, a ...any) {
	e.Problems = append(e.Problems, fmt.Sprintf(format, a...))
}

func (e *ValidationError) orNil() error {
	if e == nil || len(e.Problems) == 0 {
		return nil
	}
	return e
}

var numberRe = regexp.MustCompile(`\d+(?:\.\d+)?`)

// CountNumbers counts numeric tokens in s.
func CountNumbers(s string) int { return len(numberRe.FindAllString(s, -1)) }

func checkRationale(ve *ValidationError, r string) {
	r = strings.TrimSpace(r)
	switch {
	case r == "":
		ve.add("rationale is required: explain the decision in 1-3 sentences with numbers")
	case len(r) > 1200:
		ve.add("rationale is too long (%d chars): keep it under 1200 characters", len(r))
	case CountNumbers(r) < 2:
		ve.add("rationale must include at least 2 numbers taken from the candidate or channel card")
	}
}

// MaxSummaryJARunes caps summary_ja (the owner-facing Japanese summary).
const MaxSummaryJARunes = 600

func checkSummaryJA(ve *ValidationError, s string) {
	if n := utf8.RuneCountInString(strings.TrimSpace(s)); n > MaxSummaryJARunes {
		ve.add("summary_ja is too long (%d characters): keep it under %d", n, MaxSummaryJARunes)
	}
}

func checkReview(ve *ValidationError, d int, required bool) {
	if d == 0 && !required {
		return
	}
	if d < 1 || d > 60 {
		ve.add("review_after_days must be between 1 and 60 (got %d)", d)
	}
}

// IsShortForm reports whether a raw submission uses the candidate form.
func IsShortForm(raw map[string]any) bool {
	_, ok := raw["from_candidate"]
	return ok
}

// DecodeInto converts a generic map into a typed struct via JSON.
func DecodeInto(raw map[string]any, v any) error {
	b, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// ValidateShort checks the structure of a candidate-based proposal.
func ValidateShort(p ShortProposal) error {
	ve := &ValidationError{}
	if !strings.HasPrefix(p.FromCandidate, "cand-") {
		ve.add("from_candidate must be a candidate id like \"cand-20261216-0001\" from ops_get_candidates or the channel card")
	}
	switch p.Decision {
	case DecisionAccept, DecisionSkip:
		if len(p.Modifications) > 0 {
			ve.add("modifications are only allowed with decision \"modify\"")
		}
	case DecisionModify:
		if len(p.Modifications) == 0 {
			ve.add("decision \"modify\" needs a non-empty \"modifications\" object")
		}
	default:
		ve.add("decision must be one of accept, modify, skip (got %q)", p.Decision)
	}
	checkRationale(ve, p.Rationale)
	checkSummaryJA(ve, p.SummaryJA)
	checkReview(ve, p.ReviewAfterDays, p.Decision != DecisionSkip)
	return ve.orNil()
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// ExpandShort turns an accepted/modified/skipped candidate into a full
// proposal. Modifications may only make the action smaller: each modified
// value must lie strictly between the current value and the candidate value
// (or equal the candidate value).
func ExpandShort(p ShortProposal, c Candidate, id, runID string,
	now time.Time) (Proposal, error) {

	if err := ValidateShort(p); err != nil {
		return Proposal{}, err
	}
	ve := &ValidationError{}
	if p.FromCandidate != c.ID {
		ve.add("candidate %q not found: use an id from today's candidates", p.FromCandidate)
		return Proposal{}, ve
	}

	action := map[string]any{}
	for k, v := range c.Action {
		action[k] = v
	}
	if p.Decision == DecisionModify {
		for k, mv := range p.Modifications {
			cv, ok := c.Action[k]
			if !ok {
				ve.add("modification key %q is not part of the candidate action (allowed: %s)",
					k, strings.Join(keys(c.Action), ", "))
				continue
			}
			nv, ok1 := toFloat(mv)
			cvf, ok2 := toFloat(cv)
			curf, ok3 := toFloat(c.Current[k])
			if !ok1 || !ok2 {
				ve.add("modification %q must be a number", k)
				continue
			}
			if !ok3 {
				ve.add("modification %q cannot be checked because the current value is unknown; use accept or skip", k)
				continue
			}
			lo, hi := math.Min(curf, cvf), math.Max(curf, cvf)
			if nv == curf || nv < lo || nv > hi {
				ve.add("modification %q=%v must be smaller than the candidate change: pick a value between %v (current, exclusive) and %v (candidate)",
					k, mv, curf, cvf)
				continue
			}
			action[k] = int64(math.Round(nv))
		}
	}
	checkPrediction(ve, p.Prediction, c.Type, p.Decision, c.ChanID)
	if err := ve.orNil(); err != nil {
		return Proposal{}, err
	}

	review := p.ReviewAfterDays
	if review == 0 {
		review = 7
	}
	evidence := []Evidence{{Source: "candidate", Query: c.ID, ChanID: c.ChanID, Values: c.Facts}}
	return Proposal{
		ID:             id,
		RunID:          runID,
		CreatedAt:      now.UTC(),
		Source:         "agent",
		Decision:       p.Decision,
		FromCandidate:  c.ID,
		Type:           c.Type,
		Target:         Target{ChanID: c.ChanID, PeerPubkey: c.PeerPubkey},
		Action:         action,
		Current:        c.Current,
		Rationale:      strings.TrimSpace(p.Rationale),
		Evidence:       evidence,
		ExpectedEffect: c.ExpectedEffect,
		ReviewAfter:    now.UTC().AddDate(0, 0, review).Format("2006-01-02"),
		ExperimentID:   p.ExperimentID,
		Prediction:     p.Prediction,
		SummaryJA:      strings.TrimSpace(p.SummaryJA),
	}, nil
}

// ValidateFree checks a free-form proposal against the allowed actions.
func ValidateFree(p FreeProposal, allowed []string) error {
	ve := &ValidationError{}
	if !p.Challenge && (p.PredictionIfNothing != nil || p.Decision != "") {
		ve.add("prediction_if_nothing and decision are only for the weekly challenge item (\"challenge\": true)")
	}
	if !contains(allowed, p.Type) {
		ve.add("type %q is not allowed in this run (allowed: %s)", p.Type, strings.Join(allowed, ", "))
	}
	needsChan := p.Type != ActionOpenChannel && p.Type != ActionExperimentStart && p.Type != ActionExperimentStop &&
		p.Type != ActionFeePolicyUpdate
	if p.Type == ActionFeePolicyUpdate {
		if _, ok := p.Action["policy"]; !ok || len(p.Action) != 1 {
			ve.add("fee_policy_update needs action {\"policy\": {...}} and nothing else")
		}
	}
	if needsChan && p.Target.ChanID == "" {
		ve.add("target.chan_id is required for type %q", p.Type)
	}
	if p.Type == ActionRebalance && p.Action["to_chan"] != p.Target.ChanID {
		ve.add("target.chan_id must be the refilled channel (action.to_chan) for a rebalance")
	}
	if p.Type == ActionOpenChannel && p.Target.PeerPubkey == "" {
		ve.add("target.peer_pubkey is required for open_channel")
	}
	if len(p.Action) == 0 {
		ve.add("action must be a non-empty object, e.g. {\"fee_ppm\": 300}")
	}
	checkRationale(ve, p.Rationale)
	checkSummaryJA(ve, p.SummaryJA)
	if len(p.Evidence) == 0 {
		ve.add("evidence must list at least 1 data reference (source, chan_id, field, value)")
	}
	if strings.TrimSpace(p.ExpectedEffect) == "" {
		ve.add("expected_effect is required: state what should change and by how much")
	}
	checkReview(ve, p.ReviewAfterDays, true)
	checkPrediction(ve, p.Prediction, p.Type, DecisionAccept, p.Target.ChanID)
	return ve.orNil()
}

// ExpandFree converts a validated free-form proposal into a full proposal.
func ExpandFree(p FreeProposal, id, runID string, now time.Time) Proposal {
	if p.Challenge && p.Decision == DecisionSkip {
		return Proposal{
			ID: id, RunID: runID, CreatedAt: now.UTC(), Source: "agent",
			Decision: DecisionSkip, Type: ActionChallengeSkip,
			Target: Target{ChanID: p.PredictionIfNothing.ChanID}, Action: map[string]any{},
			Rationale: strings.TrimSpace(p.Rationale), Evidence: p.Evidence, Alternatives: p.Alternatives,
			SummaryJA: strings.TrimSpace(p.SummaryJA),
			Challenge: true, PredictionIfNothing: p.PredictionIfNothing,
		}
	}
	return Proposal{
		ID:             id,
		RunID:          runID,
		CreatedAt:      now.UTC(),
		Source:         "agent",
		Decision:       DecisionAccept,
		Type:           p.Type,
		Target:         p.Target,
		Action:         p.Action,
		Rationale:      strings.TrimSpace(p.Rationale),
		Evidence:       p.Evidence,
		ExpectedEffect: p.ExpectedEffect,
		ReviewAfter:    now.UTC().AddDate(0, 0, p.ReviewAfterDays).Format("2006-01-02"),
		ExperimentID:   p.ExperimentID,
		Confidence:     p.Confidence,
		Alternatives:   p.Alternatives,
		Prediction:     p.Prediction,
		SummaryJA:      strings.TrimSpace(p.SummaryJA),

		Challenge:           p.Challenge,
		PredictionIfNothing: p.PredictionIfNothing,
	}
}

// ValidateFull is the schema check the Executor runs on every queued
// proposal (P4): rationale, evidence, expected_effect and review_after must
// be present.
func ValidateFull(p Proposal) error {
	ve := &ValidationError{}
	if p.ID == "" {
		ve.add("id is required")
	}
	if !contains(AllActions, p.Type) {
		ve.add("unknown type %q", p.Type)
	}
	switch p.Decision {
	case DecisionAccept, DecisionModify, DecisionSkip:
	default:
		ve.add("decision must be accept, modify or skip")
	}
	if p.Decision != DecisionSkip {
		if len(p.Action) == 0 {
			ve.add("action is empty")
		}
		if len(p.Evidence) == 0 {
			ve.add("evidence is empty")
		}
		if strings.TrimSpace(p.ExpectedEffect) == "" {
			ve.add("expected_effect is empty")
		}
		if _, err := time.Parse("2006-01-02", p.ReviewAfter); err != nil {
			ve.add("review_after must be a YYYY-MM-DD date")
		}
	}
	if p.Prediction != nil {
		checkPrediction(ve, p.Prediction, p.Type, p.Decision, p.Target.ChanID)
	}
	checkRationale(ve, p.Rationale)
	return ve.orNil()
}

// ProposalIDPrefix returns the type abbreviation used in proposal ids.
func ProposalIDPrefix(t string) string {
	switch t {
	case ActionFeeUpdate:
		return "fee"
	case ActionInboundFeeUpdate:
		return "inb"
	case ActionMaxHTLCUpdate:
		return "mxh"
	case ActionRebalance:
		return "reb"
	case ActionLoopOut:
		return "lpo"
	case ActionLoopIn:
		return "lpi"
	case ActionOpenChannel:
		return "opn"
	case ActionCloseChannel:
		return "cls"
	case ActionExperimentStart:
		return "exs"
	case ActionExperimentStop:
		return "ext"
	case ActionFeePolicyUpdate:
		return "fpl"
	case ActionChallengeSkip:
		return "chs"
	}
	return "prp"
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
