package ops

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Guardrails come in two kinds (IMPL 17.4/17.5):
//
//   - absolute limits (fee range, budget, amounts, stale proposals, ...)
//     are never exceeded, not even with the owner's approval;
//   - guide limits (fee step per update, minimum interval between policy
//     changes) stop automatic execution, but a proposal that the owner must
//     approve anyway may exceed them. How far it goes beyond them is shown
//     as a risk level.
//
// ratio = actual / guide (for the interval: guide / actual); the largest
// ratio decides the level: <= 1 green, <= 2 yellow, > 2 red.

// Risk levels.
const (
	RiskGreen  = "green"
	RiskYellow = "yellow"
	RiskRed    = "red"
)

// RiskLevel maps a ratio to a level.
func RiskLevel(ratio float64) string {
	switch {
	case ratio <= 1+1e-9:
		return RiskGreen
	case ratio <= 2+1e-9:
		return RiskYellow
	}
	return RiskRed
}

// RiskItem is one guide limit that was exceeded.
type RiskItem struct {
	Ratio float64 `json:"ratio"`
	Text  string  `json:"text"`    // English (ledger, agent)
	JA    string  `json:"text_ja"` // Japanese (Telegram)
}

// Risk summarises how far a proposal goes beyond the guide limits.
type Risk struct {
	Level string     `json:"level"`
	Ratio float64    `json:"ratio"`
	Items []RiskItem `json:"items,omitempty"`
	// Notes are facts for the owner's approval screen (Japanese).
	Notes []string `json:"notes,omitempty"`
}

func (r *Risk) add(ratio float64, text, ja string) {
	if ratio > r.Ratio {
		r.Ratio = math.Round(ratio*100) / 100
	}
	if ratio > 1+1e-9 {
		r.Items = append(r.Items, RiskItem{Ratio: math.Round(ratio*100) / 100, Text: text, JA: ja})
	}
	r.Level = RiskLevel(r.Ratio)
}

// Exceeded reports whether any guide limit is exceeded.
func (r Risk) Exceeded() bool { return len(r.Items) > 0 }

// First returns the first exceeded item's English text.
func (r Risk) First() string {
	if len(r.Items) == 0 {
		return ""
	}
	return r.Items[0].Text
}

// Text is a one-line English summary for the ledger.
func (r Risk) Text() string {
	lv := r.Level
	if lv == "" {
		lv = RiskGreen
	}
	if len(r.Items) == 0 {
		return "risk " + lv + " (within guide limits)"
	}
	var parts []string
	for _, it := range r.Items {
		parts = append(parts, it.Text)
	}
	return "risk " + lv + ": " + strings.Join(parts, "; ")
}

// LineJA is the one-line Japanese summary for Telegram.
func (r Risk) LineJA() string {
	mark := map[string]string{RiskGreen: "🟢 低", RiskYellow: "🟡 中", RiskRed: "🔴 高"}[r.Level]
	if mark == "" {
		mark = "🟢 低"
	}
	if len(r.Items) == 0 {
		return "リスク: " + mark + "（目安の範囲内）"
	}
	var parts []string
	for _, it := range r.Items {
		parts = append(parts, it.JA)
	}
	return "リスク: " + mark + "（" + strings.Join(parts, "、") + "）"
}

// PolicyRisk checks the guide limits of a policy change (fee, inbound fee)
// against the current policy and the time of the last change.
func PolicyRisk(typ string, action map[string]any, curFee, curInbound int64, lastChange, now time.Time, l Limits) Risk {
	r := Risk{Level: RiskGreen}
	if !lastChange.IsZero() && l.MinChangeHours > 0 {
		since := now.Sub(lastChange)
		if since < time.Duration(l.MinChangeHours)*time.Hour {
			h := math.Max(since.Hours(), 0.1)
			r.add(float64(l.MinChangeHours)/h,
				fmt.Sprintf("policy changed %.1f h ago; minimum interval is %d h", since.Hours(), l.MinChangeHours),
				fmt.Sprintf("前回の変更から %.1f 時間（目安 %d 時間）", since.Hours(), l.MinChangeHours))
		}
	}
	switch typ {
	case ActionFeeUpdate:
		f, ok := toFloat(action["fee_ppm"])
		if !ok {
			break
		}
		fee := int64(math.Round(f))
		if curFee > 0 {
			step := math.Abs(float64(fee-curFee)) / float64(curFee) * 100
			if l.FeeStepMaxPct > 0 {
				r.add(step/float64(l.FeeStepMaxPct),
					fmt.Sprintf("fee step %.1f%% exceeds %d%% (current %d ppm)", step, l.FeeStepMaxPct, curFee),
					fmt.Sprintf("変化幅 %.0f%%（目安 %d%%、%d → %d ppm）", step, l.FeeStepMaxPct, curFee, fee))
			}
		} else if l.FeeStepFromZeroPPM > 0 && fee > 0 {
			r.add(float64(fee)/float64(l.FeeStepFromZeroPPM),
				fmt.Sprintf("from 0 ppm the first step may be at most %d ppm", l.FeeStepFromZeroPPM),
				fmt.Sprintf("0 ppm からの変更 %d ppm（目安 %d ppm）", fee, l.FeeStepFromZeroPPM))
		}
	case ActionInboundFeeUpdate:
		f, ok := toFloat(action["inbound_fee_ppm"])
		if !ok || l.InboundStepPPM <= 0 {
			break
		}
		d := int64(math.Round(f)) - curInbound
		lim := 2 * l.InboundStepPPM
		r.add(math.Abs(float64(d))/float64(lim),
			fmt.Sprintf("inbound step %d ppm exceeds %d ppm", d, lim),
			fmt.Sprintf("インバウンドの変化 %d ppm（目安 %d ppm）", d, lim))
	}
	return r
}

// StaleFields compares the values a proposal was made with (its
// "current" map, copied from the candidate) to the live values. It returns
// one description per field that changed since.
func StaleFields(recorded map[string]any, live map[string]int64) []string {
	var out []string
	for _, k := range []string{"fee_ppm", "base_fee_msat", "inbound_fee_ppm", "max_htlc_msat"} {
		lv, ok := live[k]
		if !ok {
			continue
		}
		rv, ok := toFloat(recorded[k])
		if !ok {
			continue
		}
		if int64(math.Round(rv)) != lv {
			out = append(out, fmt.Sprintf("%s is now %d (was %d when the candidate was made)", k, lv, int64(math.Round(rv))))
		}
	}
	return out
}
