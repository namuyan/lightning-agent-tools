package ops

import "fmt"

// The conditions for a paid balance action (rebalance or Loop). They are
// used for the candidates and to tell why a channel has none.
const (
	liquidityLowRatio  = 0.2
	liquidityHighRatio = 0.8
	liquidityDays      = 7
)

// earnsOut reports whether the channel sells its balance (or could not serve
// a request for lack of it).
func earnsOut(m ChannelMetrics) bool { return m.Flow30dOutSat > 0 || m.FailedInsufficient30d > 0 }

// Standby says how far a channel is from a paid balance action, in Japanese
// for the owner's diary and in English for the agent. candidates is the
// number of rebalance and Loop candidates it has today.
func Standby(m ChannelMetrics, label HealthLabel, candidates int) (ja, en string) {
	r := m.LocalRatio() * 100
	switch {
	case label == HealthCritical:
		return "重大の対応が先（自動では何もしない）", "critical: flag it, propose nothing"
	case candidates > 0:
		return fmt.Sprintf("条件に当たり、今日の候補が %d 件", candidates), fmt.Sprintf("%d paid candidate(s) today", candidates)
	}
	low := m.LocalRatio() <= liquidityLowRatio
	if !low && m.LocalRatio() < liquidityHighRatio {
		return fmt.Sprintf("条件に当たらない（自分側 %.1f%%。%.0f%% 以下か %.0f%% 以上が%d日続くと検討）",
				r, liquidityLowRatio*100, liquidityHighRatio*100, liquidityDays),
			fmt.Sprintf("our side is %.1f%%; a paid action needs <= %.0f%% or >= %.0f%% for %d days",
				r, liquidityLowRatio*100, liquidityHighRatio*100, liquidityDays)
	}
	side, sideEN := fmt.Sprintf("%.0f%% 以上", liquidityHighRatio*100), fmt.Sprintf(">= %.0f%%", liquidityHighRatio*100)
	act, need, needEN := "Loop Out", "入ってくる流れ", "inflow"
	flows := m.Flow30dInSat > 0
	if low {
		side, sideEN = fmt.Sprintf("%.0f%% 以下", liquidityLowRatio*100), fmt.Sprintf("<= %.0f%%", liquidityLowRatio*100)
		act, need, needEN = "補充", "売れた実績", "sales"
		flows = earnsOut(m)
	}
	switch {
	case m.DaysOutsideMild < liquidityDays:
		return fmt.Sprintf("様子見（自分側 %.1f%%。%sが %d 日目、%d日で%sを検討）", r, side, m.DaysOutsideMild, liquidityDays, act),
			fmt.Sprintf("our side is %.1f%% (%s) for %d of the %d days a paid action needs", r, sideEN, m.DaysOutsideMild, liquidityDays)
	case !flows:
		return fmt.Sprintf("見送り（自分側 %.1f%%。%sが %d 日続くが、直近30日に%sがない）", r, side, m.DaysOutsideMild, need),
			fmt.Sprintf("our side is %.1f%% (%s) for %d days, but there was no %s in 30 days, so a paid action would not pay", r, sideEN, m.DaysOutsideMild, needEN)
	}
	return fmt.Sprintf("条件には当たるが候補なし（自分側 %.1f%%、%sが %d 日。送り元・経路・見積もり・予算のどれかがそろわない）", r, side, m.DaysOutsideMild),
		fmt.Sprintf("our side is %.1f%% (%s) for %d days, but no source, route, quote or budget fits today", r, sideEN, m.DaysOutsideMild)
}

// liquidityCandidates counts today's rebalance and Loop candidates per
// channel.
func liquidityCandidates(cands []Candidate) map[string]int {
	n := map[string]int{}
	for _, c := range cands {
		if c.Kind == "rebalance" || c.Kind == "loop" {
			n[c.ChanID]++
		}
	}
	return n
}
