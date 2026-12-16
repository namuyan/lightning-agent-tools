package ops

import (
	"fmt"
	"math"
	"sort"
)

// Limits are the agent-facing limits. The Executor enforces its own copy
// (guardrails.yaml); these are used to keep candidates inside them.
type Limits struct {
	MaxProposalsDaily  int   `json:"max_proposals_daily" yaml:"max_proposals_daily"`
	MaxProposalsWeekly int   `json:"max_proposals_weekly" yaml:"max_proposals_weekly"`
	FeeStepMaxPct      int   `json:"fee_step_max_pct" yaml:"fee_step_max_pct"`
	FeeStepFromZeroPPM int64 `json:"fee_step_from_zero_ppm" yaml:"fee_step_from_zero_ppm"`
	FeeMinPPM          int64 `json:"fee_min_ppm" yaml:"fee_min_ppm"`
	FeeMaxPPM          int64 `json:"fee_max_ppm" yaml:"fee_max_ppm"`
	InboundMinPPM      int64 `json:"inbound_min_ppm" yaml:"inbound_min_ppm"`
	InboundStepPPM     int64 `json:"inbound_step_ppm" yaml:"inbound_step_ppm"`
	MinChangeHours     int   `json:"min_change_interval_hours" yaml:"min_change_interval_hours"`
	FixedMarginSat     int64 `json:"fixed_margin_sat" yaml:"fixed_margin_sat"`
}

// DefaultLimits returns the initial values from PROJECT.md §6.2.
func DefaultLimits() Limits {
	return Limits{
		MaxProposalsDaily:  5,
		MaxProposalsWeekly: 8,
		FeeStepMaxPct:      25,
		FeeStepFromZeroPPM: 50,
		FeeMinPPM:          0,
		FeeMaxPPM:          2500,
		InboundMinPPM:      -500,
		InboundStepPPM:     50,
		MinChangeHours:     24,
		FixedMarginSat:     0,
	}
}

// MaxProposals returns the per-run proposal limit for a job.
func (l Limits) MaxProposals(job Job) int {
	switch job {
	case JobDaily:
		return l.MaxProposalsDaily
	case JobWeekly:
		return l.MaxProposalsWeekly
	default:
		return 0
	}
}

// FeeDown returns the next lower fee within the step limit.
func (l Limits) FeeDown(cur int64) int64 {
	n := int64(math.Floor(float64(cur) * (1 - float64(l.FeeStepMaxPct)/100)))
	if n >= cur {
		n = cur - 1
	}
	if n < l.FeeMinPPM {
		n = l.FeeMinPPM
	}
	return n
}

// FeeUp returns the next higher fee within the step limit.
func (l Limits) FeeUp(cur int64) int64 {
	var n int64
	if cur <= 0 {
		n = l.FeeStepFromZeroPPM
	} else {
		n = int64(math.Floor(float64(cur) * (1 + float64(l.FeeStepMaxPct)/100)))
		if n <= cur {
			n = cur + 1
		}
	}
	if n > l.FeeMaxPPM {
		n = l.FeeMaxPPM
	}
	return n
}

// GenerateFeeCandidates builds zero-cost recovery candidates (fee and inbound
// fee changes) for channels labelled watch or danger. Healthy and critical
// channels never get candidates: healthy ones need none, critical ones go to
// the human.
//
// Direction conventions (local ratio = local / capacity):
//   - local heavy (>= 0.8): we need outbound flow → lower outbound fee,
//     and remove any inbound discount that keeps pulling liquidity in.
//   - local light (<= 0.2): we need inbound flow → add an inbound discount;
//     if the channel is actively draining, also offer a modest fee raise.
//   - balanced but idle: lower outbound fee to restart flow.
func GenerateFeeCandidates(date string, metrics []ChannelMetrics,
	health map[string]HealthResult, l Limits) []Candidate {

	sorted := append([]ChannelMetrics(nil), metrics...)
	sort.SliceStable(sorted, func(i, j int) bool {
		hi, hj := health[sorted[i].ChanID].Label.Rank(), health[sorted[j].ChanID].Label.Rank()
		if hi != hj {
			return hi > hj
		}
		return sorted[i].ChanID < sorted[j].ChanID
	})

	var out []Candidate
	seq := 0
	add := func(c Candidate) {
		seq++
		c.ID = fmt.Sprintf("cand-%s-%04d", compactDate(date), seq)
		c.Date = date
		c.Kind = "fee"
		out = append(out, c)
	}

	for _, m := range sorted {
		h := health[m.ChanID]
		if h.Label != HealthWatch && h.Label != HealthDanger {
			continue
		}
		if m.HoursSinceChange >= 0 && m.HoursSinceChange < float64(l.MinChangeHours) {
			continue
		}
		ratio := m.LocalRatio()
		facts := map[string]any{
			"local_ratio":        round2(ratio),
			"capacity_sat":       m.CapacitySat,
			"days_since_fwd_out": m.DaysSinceFwdOut,
			"days_since_fwd_in":  m.DaysSinceFwdIn,
			"flow_7d_out_sat":    m.Flow7dOutSat,
			"flow_7d_in_sat":     m.Flow7dInSat,
			"fee_30d_sat":        m.Fee30dSat,
			"health_reasons":     h.Reasons,
		}
		current := map[string]any{
			"fee_ppm":         m.FeePPM,
			"base_fee_msat":   m.BaseFeeMsat,
			"inbound_fee_ppm": m.InboundFeePPM,
			"local_ratio":     round2(ratio),
		}
		base := Candidate{ChanID: m.ChanID, PeerPubkey: m.PeerPubkey,
			Current: current, Facts: facts, Health: h.Label}

		switch {
		case ratio >= 0.8:
			if m.FeePPM > l.FeeMinPPM {
				c := base
				c.Type = ActionFeeUpdate
				nf := l.FeeDown(m.FeePPM)
				c.Action = map[string]any{"fee_ppm": nf}
				c.Reason = "local_heavy_lower_fee"
				c.ExpectedEffect = fmt.Sprintf(
					"Cheaper outbound route (%d→%d ppm) should restart outbound flow and lower local ratio from %.2f.",
					m.FeePPM, nf, ratio)
				add(c)
			}
			if m.InboundFeePPM < 0 {
				c := base
				c.Type = ActionInboundFeeUpdate
				c.Action = map[string]any{"inbound_fee_ppm": int64(0)}
				c.Reason = "local_heavy_remove_inbound_discount"
				c.ExpectedEffect = fmt.Sprintf(
					"Removing inbound discount (%d→0 ppm) stops attracting more inbound flow into a channel already at %.2f local.",
					m.InboundFeePPM, ratio)
				add(c)
			}
		case ratio <= 0.2:
			if m.InboundFeePPM > l.InboundMinPPM {
				c := base
				c.Type = ActionInboundFeeUpdate
				ni := m.InboundFeePPM - l.InboundStepPPM
				if ni > 0 {
					ni = 0
				}
				if ni < l.InboundMinPPM {
					ni = l.InboundMinPPM
				}
				c.Action = map[string]any{"inbound_fee_ppm": ni}
				c.Reason = "local_light_inbound_discount"
				c.ExpectedEffect = fmt.Sprintf(
					"Inbound discount (%d→%d ppm) makes routes entering via this channel cheaper, raising local ratio from %.2f at no cost.",
					m.InboundFeePPM, ni, ratio)
				add(c)
			}
			if m.Flow7dOutSat > 0 && m.FeePPM < l.FeeMaxPPM {
				c := base
				c.Type = ActionFeeUpdate
				nf := l.FeeUp(m.FeePPM)
				c.Action = map[string]any{"fee_ppm": nf}
				c.Reason = "local_light_draining_raise_fee"
				c.ExpectedEffect = fmt.Sprintf(
					"Raising fee (%d→%d ppm) slows the outbound drain (%d sat/7d) while earning more per forward.",
					m.FeePPM, nf, m.Flow7dOutSat)
				add(c)
			}
		default:
			if idleDays(m) >= 14 && m.FeePPM > l.FeeMinPPM {
				c := base
				c.Type = ActionFeeUpdate
				nf := l.FeeDown(m.FeePPM)
				c.Action = map[string]any{"fee_ppm": nf}
				c.Reason = "idle_lower_fee"
				c.ExpectedEffect = fmt.Sprintf(
					"Channel idle for %d days; lowering fee (%d→%d ppm) should bring forwards back.",
					idleDays(m), m.FeePPM, nf)
				add(c)
			}
		}
	}
	return out
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }

func compactDate(d string) string {
	out := make([]byte, 0, len(d))
	for i := 0; i < len(d); i++ {
		if d[i] != '-' {
			out = append(out, d[i])
		}
	}
	return string(out)
}
