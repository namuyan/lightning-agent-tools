package ops

import (
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"time"
)

// DeriveResult summarises a daily derivation run.
type DeriveResult struct {
	Date            string         `json:"date"`
	Channels        int            `json:"channels"`
	Labels          map[string]int `json:"labels"`
	NewCritical     []string       `json:"new_critical"`
	CandidatesSaved int            `json:"candidates_saved"`
	CandidatesKept  bool           `json:"candidates_kept"`
	// ExperimentEvents lists stop conditions met / experiments ended.
	ExperimentEvents []string `json:"experiment_events,omitempty"`
	// PredictionsGraded is the number of predictions graded in this run.
	PredictionsGraded int    `json:"predictions_graded"`
	PredictionError   string `json:"prediction_error,omitempty"`
}

// ChanHeight extracts the funding block height from a short channel id.
func ChanHeight(chanID string) int64 {
	v, err := strconv.ParseUint(chanID, 10, 64)
	if err != nil {
		return 0
	}
	return int64(v >> 40)
}

// Derive computes daily balance samples, channel metrics, health labels and
// fee candidates for date. Candidates are generated once per date so that
// their ids stay stable for the agent; pass force to regenerate. quote (may
// be nil) prices circular rebalances.
func (s *Store) Derive(now time.Time, date string, t HealthThresholds, l Limits,
	force bool, quote RebalanceQuoter) (DeriveResult, error) {

	res := DeriveResult{Date: date, Labels: map[string]int{}}
	chans, err := s.LatestChannels()
	if err != nil {
		return res, err
	}
	res.Channels = len(chans)
	if err := s.SaveDaily(date, chans); err != nil {
		return res, err
	}

	_, prev, _ := s.LatestHealth()
	metrics, err := s.ComputeMetrics(now, chans)
	if err != nil {
		return res, err
	}

	health := map[string]HealthResult{}
	var rows []HealthRow
	for _, m := range metrics {
		h := ScoreHealth(m, t)
		health[m.ChanID] = h
		res.Labels[string(h.Label)]++
		rows = append(rows, HealthRow{Date: date, Result: h, Metrics: m})
		if h.Label == HealthCritical {
			if p, ok := prev[m.ChanID]; !ok || p.Result.Label != HealthCritical {
				res.NewCritical = append(res.NewCritical, m.ChanID)
			}
		}
	}
	if err := s.SaveHealth(date, rows); err != nil {
		return res, err
	}

	res.ExperimentEvents = s.monitorExperiments(date, health)

	// Grading must not block health and candidates: record the error only.
	if n, err := s.GradePredictions(now); err != nil {
		res.PredictionError = err.Error()
	} else {
		res.PredictionsGraded = n
	}

	if s.HasCandidates(date) && !force {
		res.CandidatesKept = true
		return res, nil
	}
	cands := GenerateFeeCandidates(date, metrics, health, l)
	budget, err := s.Budget(l.FixedMarginSat)
	if err != nil {
		return res, err
	}
	lin := LiquidityInput{Date: date, Metrics: metrics, Health: health, Budget: budget, Limits: l,
		LoopTerms: s.GetLoopTerms(), FeeRateSatVB: s.LatestFeeEstimate(144), Onchain: s.GetOnchainBalance(now)}
	lin.LoopOut, _ = s.LatestLoopQuotes("out")
	lin.LoopIn, _ = s.LatestLoopQuotes("in")
	lin.Graph, _ = s.LatestGraphNodes()
	lin.Quote, lin.Rebalances = quote, map[string]RebalanceRecord{}
	for _, m := range metrics {
		if r, err := s.RebalanceRecord(m.ChanID, now); err == nil {
			lin.Rebalances[m.ChanID] = r
		}
	}
	cands = append(cands, GenerateLiquidityCandidates(lin)...)
	NumberCandidates(date, cands)
	if err := s.ReplaceCandidates(date, cands); err != nil {
		return res, err
	}
	res.CandidatesSaved = len(cands)
	return res, nil
}

// monitorExperiments applies the experiment safety rules (PROJECT.md §7.5):
// a running experiment whose channel falls to danger or critical gets its
// stop condition set; one past its end date moves to "ended".
func (s *Store) monitorExperiments(date string, health map[string]HealthResult) []string {
	var events []string
	exps, err := s.Experiments("running")
	if err != nil {
		return events
	}
	for _, e := range exps {
		if h, ok := health[e.ChanID]; ok && !e.StopConditionMet &&
			(h.Label == HealthDanger || h.Label == HealthCritical) {
			reason := fmt.Sprintf("channel health fell to %s", h.Label)
			if s.MarkExperimentStop(e.ID, reason) == nil {
				events = append(events, e.ID+": stop condition met ("+reason+")")
			}
			continue
		}
		if e.EndDate != "" && e.EndDate < date {
			if s.MarkExperimentEnded(e.ID) == nil {
				events = append(events, e.ID+": ended, waiting for conclusion")
			}
		}
	}
	return events
}

type flow struct{ out, in, fee int64 }

func (s *Store) flows(view string) (map[string]flow, error) {
	rows, err := s.DB.Query(`SELECT chan_id, COALESCE(out_sat,0), COALESCE(in_sat,0), COALESCE(fee_sat,0) FROM ` + view)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]flow{}
	for rows.Next() {
		var id string
		var f flow
		if err := rows.Scan(&id, &f.out, &f.in, &f.fee); err != nil {
			return nil, err
		}
		out[id] = f
	}
	return out, rows.Err()
}

func daysSince(now time.Time, ts sql.NullInt64) int {
	if !ts.Valid || ts.Int64 == 0 {
		return -1
	}
	return int(now.Sub(time.Unix(ts.Int64, 0)).Hours() / 24)
}

// OwnOutageGrace is how long after our own node was down or unsynced a
// peer that is offline is not counted against the peer (reconnecting,
// especially over Tor, takes a few minutes). It matches the 15-minute
// peer sampling interval.
const OwnOutageGrace = 15 * time.Minute

// ComputeMetrics builds ChannelMetrics for the given open channels.
func (s *Store) ComputeMetrics(now time.Time, chans []ChannelState) ([]ChannelMetrics, error) {
	f7, err := s.flows("v_channel_flow_7d")
	if err != nil {
		return nil, err
	}
	f30, err := s.flows("v_channel_flow_30d")
	if err != nil {
		return nil, err
	}

	var height int64
	_ = s.DB.QueryRow(`SELECT block_height FROM node_uptime WHERE block_height > 0 ORDER BY ts DESC LIMIT 1`).Scan(&height)
	var latestSnap int64
	_ = s.DB.QueryRow(`SELECT MAX(ts) FROM channel_snapshots`).Scan(&latestSnap)

	ab, _ := s.ABGroups()
	failed, _ := s.FailedByChan("INSUFFICIENT_BALANCE", now.Add(-30*24*time.Hour).Unix())

	running := map[string]bool{}
	if exps, err := s.Experiments("running"); err == nil {
		for _, e := range exps {
			running[e.ChanID] = true
		}
	}

	// Importance: top 20% by 30d volume.
	type vol struct {
		id string
		v  int64
	}
	var vols []vol
	for _, c := range chans {
		f := f30[c.ChanID]
		vols = append(vols, vol{c.ChanID, f.out + f.in})
	}
	sort.Slice(vols, func(i, j int) bool { return vols[i].v > vols[j].v })
	important := map[string]bool{}
	top := (len(vols) + 4) / 5
	for i := 0; i < top && i < len(vols); i++ {
		if vols[i].v > 0 {
			important[vols[i].id] = true
		}
	}

	out := make([]ChannelMetrics, 0, len(chans))
	for _, c := range chans {
		m := ChannelMetrics{
			ChanID: c.ChanID, PeerPubkey: c.PeerPubkey, CapacitySat: c.CapacitySat,
			LocalSat: c.LocalSat, RemoteSat: c.RemoteSat, Active: c.Active,
			AgeDays: -1, Important: important[c.ChanID], InExperiment: running[c.ChanID],
			PeerUptime7dPct: -1, MinHTLCExpiryDelta: -1, HoursSinceChange: -1,
			ABGroup:               ab[c.ChanID].Group,
			FailedInsufficient30d: int(failed[c.ChanID][0]), FailedInsufficientSat30d: failed[c.ChanID][1],
		}
		if h := ChanHeight(c.ChanID); h > 0 && height > h {
			m.AgeDays = int((height - h) * 10 / 1440)
		}

		var lastOut, lastIn sql.NullInt64
		_ = s.DB.QueryRow(`SELECT MAX(ts) FROM forwards WHERE chan_out=?`, c.ChanID).Scan(&lastOut)
		_ = s.DB.QueryRow(`SELECT MAX(ts) FROM forwards WHERE chan_in=?`, c.ChanID).Scan(&lastIn)
		m.DaysSinceFwdOut, m.DaysSinceFwdIn = daysSince(now, lastOut), daysSince(now, lastIn)

		m.Flow7dOutSat, m.Flow7dInSat = f7[c.ChanID].out, f7[c.ChanID].in
		m.Flow30dOutSat, m.Flow30dInSat = f30[c.ChanID].out, f30[c.ChanID].in
		m.Fee30dSat = f30[c.ChanID].fee

		if hist, err := s.BalanceHistory(c.ChanID, 60); err == nil {
			ratios := make([]float64, len(hist))
			for i, d := range hist {
				ratios[i] = d.LocalRatio
			}
			m.DaysOutsideMild = TrailingDaysOutside(ratios, 0.2, 0.8)
			m.DaysOutsideSevere = TrailingDaysOutside(ratios, 0.1, 0.9)
		}

		// Peer uptime over 7 days, ignoring samples taken while our own
		// node was down, unsynced or in a planned stop (or had been within
		// the previous OwnOutageGrace): peers drop off during our own
		// restarts, and that is not the peer's fault.
		var avg sql.NullFloat64
		_ = s.DB.QueryRow(`SELECT AVG(p.online) FROM peer_uptime p
			WHERE p.pubkey=? AND p.ts>=?
			  AND NOT EXISTS (SELECT 1 FROM node_uptime n
			    WHERE n.ts BETWEEN p.ts - ? AND p.ts
			      AND (n.online=0 OR n.synced_chain=0 OR n.planned=1))`,
			c.PeerPubkey, now.Add(-7*24*time.Hour).Unix(),
			int64(OwnOutageGrace/time.Second)).Scan(&avg)
		if avg.Valid {
			m.PeerUptime7dPct = round2(avg.Float64 * 100)
		}
		var on sql.NullInt64
		_ = s.DB.QueryRow(`SELECT online FROM peer_uptime WHERE pubkey=? ORDER BY ts DESC LIMIT 1`,
			c.PeerPubkey).Scan(&on)
		m.PeerOnline = on.Valid && on.Int64 == 1

		if !c.Active {
			var lastActive, firstSeen sql.NullInt64
			_ = s.DB.QueryRow(`SELECT MAX(ts) FROM channel_snapshots WHERE chan_id=? AND active=1`, c.ChanID).Scan(&lastActive)
			_ = s.DB.QueryRow(`SELECT MIN(ts) FROM channel_snapshots WHERE chan_id=?`, c.ChanID).Scan(&firstSeen)
			from := lastActive
			if !from.Valid {
				from = firstSeen
			}
			if from.Valid {
				m.InactiveHours = round2(now.Sub(time.Unix(from.Int64, 0)).Hours())
			}
		}

		if lp, ok := s.LatestPolicy(c.ChanID, "local"); ok {
			m.FeePPM, m.BaseFeeMsat = lp.FeePPM, lp.BaseFeeMsat
			m.InboundFeePPM, m.MaxHTLCMsat = lp.InboundFeePPM, lp.MaxHTLCMsat
			m.OurPolicyDisabled = lp.Disabled
		}
		if rp, ok := s.LatestPolicy(c.ChanID, "remote"); ok {
			m.PeerPolicyDisabled = rp.Disabled
		}

		// Last policy change: executor ledger or an observed change.
		var lastChange int64
		if ts, ok := s.LastPolicyChange(c.ChanID, false); ok {
			lastChange = ts
		}
		if hist, err := s.PolicyHistory(c.ChanID, "local", 2); err == nil && len(hist) == 2 {
			if hist[0].TS > lastChange {
				lastChange = hist[0].TS
			}
		}
		if lastChange > 0 {
			m.HoursSinceChange = round2(now.Sub(time.Unix(lastChange, 0)).Hours())
		}

		// Pending HTLCs still present in the latest htlc snapshot.
		var stuck int
		var minExp sql.NullInt64
		_ = s.DB.QueryRow(`SELECT COUNT(*) FROM htlc_seen WHERE chan_id=? AND last_seen >= ? AND last_seen - first_seen >= 3600`,
			c.ChanID, latestSnap-900).Scan(&stuck)
		_ = s.DB.QueryRow(`SELECT MIN(expiration_height) FROM htlc_seen WHERE chan_id=? AND last_seen >= ?`,
			c.ChanID, latestSnap-900).Scan(&minExp)
		m.StuckHTLCs = stuck
		if minExp.Valid && height > 0 {
			m.MinHTLCExpiryDelta = int(minExp.Int64 - height)
		}

		out = append(out, m)
	}
	return out, nil
}
