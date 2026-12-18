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
	// A channel that forwards in one direction only (the other direction
	// has no forward for this many days, or none on record) is "watch".
	WatchOneWayDays int `json:"watch_one_way_days" yaml:"watch_one_way_days"`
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
		WatchOneWayDays:     30,
	}
}

// normDays maps a "days since" counter to a comparable value: -1 ("never
// seen") stays -1, and values above the channel age are capped at the age.
func normDays(m ChannelMetrics, d int) int {
	if d < 0 {
		return -1
	}
	if m.AgeDays >= 0 && d > m.AgeDays {
		return m.AgeDays
	}
	return d
}

// idleDays returns the number of days since the most recent forward in
// either direction. Only when neither direction has a forward on record is
// the channel age used (the channel has never forwarded). A channel that
// forwards in one direction only is not idle; see oneWay.
func idleDays(m ChannelMetrics) int {
	out, in := normDays(m, m.DaysSinceFwdOut), normDays(m, m.DaysSinceFwdIn)
	switch {
	case out < 0 && in < 0:
		return m.AgeDays
	case out < 0:
		return in
	case in < 0:
		return out
	case out < in:
		return out
	default:
		return in
	}
}

// neverForwarded reports whether neither direction has a forward on record.
func neverForwarded(m ChannelMetrics) bool {
	return m.DaysSinceFwdOut < 0 && m.DaysSinceFwdIn < 0
}

// oneWay reports whether the channel forwards in one direction only: one
// direction had a forward within the last `days` days and the other has
// none on record or none for at least `days` days. dir is the direction
// that is missing ("in" or "out") and stale is its day count (-1 = none on
// record).
func oneWay(m ChannelMetrics, days int) (dir string, stale int, ok bool) {
	if days <= 0 {
		return "", 0, false
	}
	out, in := normDays(m, m.DaysSinceFwdOut), normDays(m, m.DaysSinceFwdIn)
	recent := func(d int) bool { return d >= 0 && d < days }
	staleDir := func(d int) bool { return d < 0 || d >= days }
	switch {
	case recent(out) && staleDir(in):
		return "in", in, true
	case recent(in) && staleDir(out):
		return "out", out, true
	}
	return "", 0, false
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
	idleReason := fmt.Sprintf("no forward in either direction for %d days", idle)
	if neverForwarded(m) {
		idleReason = fmt.Sprintf("no forward on record (channel age %d days)", idle)
	}
	if judgeIdle {
		switch {
		case idle >= t.DangerIdleDays:
			raise(HealthDanger, idleReason)
		case idle >= t.WatchIdleDays:
			raise(HealthWatch, idleReason)
		}
		// Flowing, but only one way: the balance will end up on one side.
		if idle < t.WatchIdleDays {
			if dir, stale, ok := oneWay(m, t.WatchOneWayDays); ok {
				flowing := map[string]string{"in": "outbound", "out": "inbound"}[dir]
				missing := "none on record"
				if stale >= 0 {
					missing = fmt.Sprintf("none for %d days", stale)
				}
				raise(HealthWatch, fmt.Sprintf("one-way flow: %s forwards only (%s forwards: %s)",
					flowing, dir+"bound", missing))
			}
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
