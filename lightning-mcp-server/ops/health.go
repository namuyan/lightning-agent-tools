package ops

import "fmt"

// HealthThresholds holds the tunable thresholds for channel health scoring.
// Defaults follow PROJECT.md §2.5 ("初期値").
type HealthThresholds struct {
	WatchIdleDays       int     `json:"watch_idle_days" yaml:"watch_idle_days"`
	DangerIdleDays      int     `json:"danger_idle_days" yaml:"danger_idle_days"`
	WatchBandDays       int     `json:"watch_band_days" yaml:"watch_band_days"`
	DangerBandDays      int     `json:"danger_band_days" yaml:"danger_band_days"`
	HealthyUptimePct    float64 `json:"healthy_uptime_pct" yaml:"healthy_uptime_pct"`
	DangerUptimePct     float64 `json:"danger_uptime_pct" yaml:"danger_uptime_pct"`
	CriticalInactiveHrs float64 `json:"critical_inactive_hours" yaml:"critical_inactive_hours"`
	CriticalExpiryBlks  int     `json:"critical_htlc_expiry_blocks" yaml:"critical_htlc_expiry_blocks"`
	// New channels younger than this are not judged on idleness.
	GraceDays int `json:"grace_days" yaml:"grace_days"`
}

// DefaultHealthThresholds returns the initial thresholds.
func DefaultHealthThresholds() HealthThresholds {
	return HealthThresholds{
		WatchIdleDays:       14,
		DangerIdleDays:      30,
		WatchBandDays:       7,
		DangerBandDays:      14,
		HealthyUptimePct:    99,
		DangerUptimePct:     95,
		CriticalInactiveHrs: 24,
		CriticalExpiryBlks:  40,
		GraceDays:           7,
	}
}

// idleDays returns the number of days without a forward in either direction
// (the larger of the two "days since" counters), bounded by channel age.
// "Never" (-1) counts as the channel age.
func idleDays(m ChannelMetrics) int {
	norm := func(d int) int {
		if d < 0 || (m.AgeDays >= 0 && d > m.AgeDays) {
			return m.AgeDays
		}
		return d
	}
	out, in := norm(m.DaysSinceFwdOut), norm(m.DaysSinceFwdIn)
	if out > in {
		return out
	}
	return in
}

// ScoreHealth classifies one channel. It is a pure function so that the
// collector, tests and documentation all agree on the rules.
func ScoreHealth(m ChannelMetrics, t HealthThresholds) HealthResult {
	res := HealthResult{ChanID: m.ChanID, Label: HealthHealthy}
	raise := func(l HealthLabel, reason string) {
		if l.Rank() > res.Label.Rank() {
			res.Label = l
		}
		res.Reasons = append(res.Reasons, string(l)+": "+reason)
	}

	// --- critical ---------------------------------------------------
	if m.StuckHTLCs > 0 {
		raise(HealthCritical, fmt.Sprintf("%d stuck pending HTLC(s)", m.StuckHTLCs))
	}
	if m.MinHTLCExpiryDelta >= 0 && m.MinHTLCExpiryDelta < t.CriticalExpiryBlks {
		raise(HealthCritical, fmt.Sprintf("pending HTLC expires in %d blocks", m.MinHTLCExpiryDelta))
	}
	if m.PeerOnline && m.PeerPolicyDisabled {
		raise(HealthCritical, "peer disabled its policy while online")
	}
	if m.PeerOnline && m.OurPolicyDisabled {
		raise(HealthCritical, "our policy is disabled while peer is online")
	}
	if !m.Active && m.InactiveHours >= t.CriticalInactiveHrs {
		raise(HealthCritical, fmt.Sprintf("channel inactive for %.1f h", m.InactiveHours))
	}

	// --- danger / watch: idleness -------------------------------------
	judgeIdle := m.AgeDays < 0 || m.AgeDays >= t.GraceDays
	idle := idleDays(m)
	if judgeIdle {
		switch {
		case idle >= t.DangerIdleDays:
			raise(HealthDanger, fmt.Sprintf("no forward for %d days", idle))
		case idle >= t.WatchIdleDays:
			raise(HealthWatch, fmt.Sprintf("no forward for %d days", idle))
		}
	}

	// --- danger / watch: balance stuck on one side -------------------
	switch {
	case m.DaysOutsideSevere >= t.DangerBandDays:
		raise(HealthDanger, fmt.Sprintf("local ratio %.2f outside 10-90%% for %d days",
			m.LocalRatio(), m.DaysOutsideSevere))
	case m.DaysOutsideMild >= t.WatchBandDays:
		raise(HealthWatch, fmt.Sprintf("local ratio %.2f outside 20-80%% for %d days",
			m.LocalRatio(), m.DaysOutsideMild))
	}

	// --- peer uptime --------------------------------------------------
	if m.PeerUptime7dPct >= 0 {
		switch {
		case m.PeerUptime7dPct < t.DangerUptimePct:
			raise(HealthDanger, fmt.Sprintf("peer uptime %.1f%% (7d)", m.PeerUptime7dPct))
		case m.PeerUptime7dPct < t.HealthyUptimePct:
			raise(HealthWatch, fmt.Sprintf("peer uptime %.1f%% (7d)", m.PeerUptime7dPct))
		}
	}

	if len(res.Reasons) == 0 {
		res.Reasons = []string{"healthy: flowing, balanced, peer online"}
	}
	return res
}

// TrailingDaysOutside counts trailing consecutive samples (oldest first)
// whose ratio is outside [lo, hi].
func TrailingDaysOutside(ratios []float64, lo, hi float64) int {
	n := 0
	for i := len(ratios) - 1; i >= 0; i-- {
		r := ratios[i]
		if r < lo || r > hi {
			n++
			continue
		}
		break
	}
	return n
}
