package ops

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"time"
)

// Probes (IMPL 18.10): payments to ourselves with a random payment hash that
// nobody knows the preimage of. They can never settle; how far one gets tells
// whether a circular route carries a large amount in one piece, and at what
// price. The results are shown next to rebalance candidates and are not used
// for any limit, colour or candidate condition.

// ProbeInterval is the time between two automatic probes. After a failure
// lnd avoids the same route for a while, so it must not be shortened.
const ProbeInterval = 6 * time.Hour

// Probe states.
const (
	ProbePassed   = "passed"    // our own node refused it at the end
	ProbeFailed   = "failed"    // stopped on the way, or no route
	ProbeInFlight = "in_flight" // sent, no result yet
	ProbeError    = "error"     // a fault, not a result; not counted
)

// Reasons for a probe that was not sent because lnd's own quote already
// says that it cannot pass.
const (
	ProbeNoRoute     = "NO_ROUTE_QUOTE"
	ProbeOverCeiling = "QUOTE_OVER_CEILING"
)

// Probe is one row of the probes table.
type Probe struct {
	ID        int64  `json:"id,omitempty"`
	TS        int64  `json:"ts"`
	Hash      string `json:"-"` // "" when nothing was sent
	FromChan  string `json:"from_chan"`
	ToChan    string `json:"to_chan"`
	AmountSat int64  `json:"amount_sat"`
	MaxPPM    int64  `json:"max_ppm"`
	QuotePPM  int64  `json:"quote_ppm"` // 0 = no quote
	Status    string `json:"status"`
	PPM       int64  `json:"ppm,omitempty"`    // passed: fee of the route that worked (0 = unknown)
	Reason    string `json:"reason,omitempty"` // failed: lnd's failure reason and code
	// StuckAt is the alias of the node that refused to forward, StuckNext
	// the node it should have forwarded to.
	StuckAt   string `json:"stuck_at,omitempty"`
	StuckNext string `json:"stuck_next,omitempty"`
	Attempts  int    `json:"attempts"`
	ElapsedMs int64  `json:"elapsed_ms"`
}

// ErrProbeRefused: the 24 h limit is reached or another probe has no result
// yet.
var ErrProbeRefused = errors.New("probe refused: 24 h limit reached or another probe is in flight")

// ClaimProbe stores a probe unless the 24 h limit is reached or another one
// is in flight. It is one statement, so two processes cannot both pass. For
// a probe that is about to be sent it runs before sending: the probe counts
// even if this process dies.
func (s *Store) ClaimProbe(p Probe, dailyMax int) (int64, error) {
	res, err := s.DB.Exec(`INSERT INTO probes(ts, hash, from_chan, to_chan, amount_sat, max_ppm, quote_ppm, status, reason)
		SELECT ?,?,?,?,?,?,?,?,?
		WHERE (SELECT COUNT(*) FROM probes WHERE ts>?) < ?
		  AND NOT EXISTS (SELECT 1 FROM probes WHERE status=?)`,
		p.TS, p.Hash, p.FromChan, p.ToChan, p.AmountSat, p.MaxPPM, p.QuotePPM, p.Status, p.Reason,
		p.TS-86400, dailyMax, ProbeInFlight)
	if err != nil {
		return 0, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		if err == nil {
			err = ErrProbeRefused
		}
		return 0, err
	}
	return res.LastInsertId()
}

// FinishProbe stores the result of a claimed probe.
func (s *Store) FinishProbe(p Probe) error {
	_, err := s.DB.Exec(`UPDATE probes SET status=?, ppm=?, reason=?, stuck_at=?, stuck_next=?, attempts=?, elapsed_ms=? WHERE id=?`,
		p.Status, p.PPM, p.Reason, p.StuckAt, p.StuckNext, p.Attempts, p.ElapsedMs, p.ID)
	return err
}

// ProbesSince counts the probes after ts (all states).
func (s *Store) ProbesSince(ts int64) (int, error) {
	var n int
	err := s.DB.QueryRow(`SELECT COUNT(*) FROM probes WHERE ts>?`, ts).Scan(&n)
	return n, err
}

// OpenProbes lists the probes without a result.
func (s *Store) OpenProbes() ([]Probe, error) {
	return s.probes(`status=?`, ProbeInFlight)
}

func (s *Store) probes(where string, args ...any) ([]Probe, error) {
	rows, err := s.DB.Query(`SELECT id, ts, hash, from_chan, to_chan, amount_sat, max_ppm, quote_ppm, status, ppm, reason,
		stuck_at, stuck_next, attempts, elapsed_ms FROM probes WHERE `+where+` ORDER BY ts, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Probe
	for rows.Next() {
		var p Probe
		if err := rows.Scan(&p.ID, &p.TS, &p.Hash, &p.FromChan, &p.ToChan, &p.AmountSat, &p.MaxPPM, &p.QuotePPM, &p.Status,
			&p.PPM, &p.Reason, &p.StuckAt, &p.StuckNext, &p.Attempts, &p.ElapsedMs); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ProbeSummary condenses the probes into one channel over 7 days.
type ProbeSummary struct {
	Total, Passed int
	MedianPPM     int64  // of the probes that passed
	MainBlock     string // where most of the failed ones stopped
	Latest        *Probe // only if recent (probe_fresh_min)
}

// blockJA names the place where a failed probe stopped ("" = unknown).
func (p Probe) blockJA() string {
	switch {
	case p.StuckAt != "" && p.StuckNext != "":
		return p.StuckAt + " → " + p.StuckNext
	case p.StuckAt != "":
		return p.StuckAt
	case p.Reason == ProbeNoRoute:
		return "経路なし"
	case p.Reason == ProbeOverCeiling:
		return "上限内の経路なし"
	}
	return ""
}

// ProbeSummary reads the summary for a target channel. Probes without a
// result and faults are left out.
func (s *Store) ProbeSummary(toChan string, now time.Time, freshMin int) (ProbeSummary, error) {
	var r ProbeSummary
	ps, err := s.probes(`to_chan=? AND ts>? AND status IN (?,?)`, toChan, now.Add(-7*24*time.Hour).Unix(), ProbePassed, ProbeFailed)
	if err != nil {
		return r, err
	}
	var ppms []int64
	blocks := map[string]int{}
	for _, p := range ps {
		r.Total++
		if p.Status == ProbePassed {
			r.Passed++
			if p.PPM > 0 {
				ppms = append(ppms, p.PPM)
			}
			continue
		}
		b := p.blockJA()
		if b == "" {
			continue
		}
		blocks[b]++
		if n := blocks[b]; r.MainBlock == "" || n > blocks[r.MainBlock] || n == blocks[r.MainBlock] && b < r.MainBlock {
			r.MainBlock = b
		}
	}
	if n := len(ppms); n > 0 {
		sort.Slice(ppms, func(i, j int) bool { return ppms[i] < ppms[j] })
		r.MedianPPM = (ppms[(n-1)/2] + ppms[n/2]) / 2
	}
	if n := len(ps); n > 0 && now.Unix()-ps[n-1].TS <= int64(freshMin)*60 {
		r.Latest = &ps[n-1]
	}
	return r, nil
}

// LineJA is the one line for the approval screen ("" without any probe). The
// latest result carries its clock time, because the message is read later
// than it is written.
func (r ProbeSummary) LineJA() string {
	if r.Total == 0 {
		return ""
	}
	s := fmt.Sprintf("探査（7日）: %d回中%d回通過", r.Total, r.Passed)
	if r.MedianPPM > 0 {
		s += fmt.Sprintf("、中央値 %s ppm", fmtSat(r.MedianPPM))
	}
	if r.MainBlock != "" {
		s += "、主な詰まり " + r.MainBlock
	}
	if p := r.Latest; p != nil {
		s += "、最新 " + time.Unix(p.TS, 0).Format("15:04")
		if p.Status == ProbePassed {
			s += " に通過"
			if p.PPM > 0 {
				s += fmt.Sprintf("（%s ppm）", fmtSat(p.PPM))
			}
		} else {
			s += " に不通過"
		}
	}
	return s
}

// Facts is the same summary as numbers for the agent (nil without any probe).
func (r ProbeSummary) Facts() map[string]any {
	if r.Total == 0 {
		return nil
	}
	f := map[string]any{"tests": r.Total, "passed": r.Passed}
	if r.MedianPPM > 0 {
		f["median_ppm"] = r.MedianPPM
	}
	if r.MainBlock != "" {
		f["main_block"] = r.MainBlock
	}
	if p := r.Latest; p != nil {
		l := map[string]any{"at": time.Unix(p.TS, 0).UTC().Format(time.RFC3339), "passed": p.Status == ProbePassed, "amount_sat": p.AmountSat}
		if p.PPM > 0 {
			l["ppm"] = p.PPM
		}
		f["latest"] = l
	}
	return f
}

// AddProbeFacts adds the current summary to rebalance candidates. It is done
// when they are read: candidates are calculated once a day.
func (s *Store) AddProbeFacts(cs []Candidate, now time.Time, freshMin int) {
	for i, c := range cs {
		if c.Type != ActionRebalance {
			continue
		}
		r, err := s.ProbeSummary(c.ChanID, now, freshMin)
		if err != nil {
			return // e.g. ops.db not migrated yet
		}
		if f := r.Facts(); f != nil {
			if c.Facts == nil {
				cs[i].Facts = map[string]any{}
			}
			cs[i].Facts["route_tests_7d"] = f
		}
	}
}

// ProbePlan is what the next probe tests.
type ProbePlan struct {
	From, To  ChannelMetrics
	AmountSat int64
	MaxPPM    int64
	QuotePPM  int64
	// Reason is set when there is no point in sending: lnd knows no route,
	// or none within MaxPPM.
	Reason string
}

// PlanProbe picks the channel with the least balance on our side and, like
// the rebalance candidates, the source with the lowest quote + own fee. nil
// means nothing to test; why says so.
func PlanProbe(ms []ChannelMetrics, health map[string]HealthResult, l Limits, quote RebalanceQuoter) (plan *ProbePlan, why string) {
	usable := func(m ChannelMetrics) bool {
		return eligible(m, health[m.ChanID]) && !m.OurPolicyDisabled && !m.PeerPolicyDisabled
	}
	peerChans := peerChannelCount(ms)
	var to *ChannelMetrics
	for i, m := range ms {
		if usable(m) && m.CapacitySat > 0 && m.LocalRatio() < RebalanceKeepRatio && peerChans[m.PeerPubkey] == 1 &&
			(to == nil || m.LocalRatio() < to.LocalRatio()) {
			to = &ms[i]
		}
	}
	if to == nil {
		return nil, "no usable channel below 50 % on our side"
	}
	ceiling := l.RebalanceMaxPPM(to.FeePPM)
	if ceiling <= 0 {
		return nil, "the target channel sells at 0 ppm"
	}
	var best *ProbePlan
	better := func(a, b *ProbePlan) bool { // a route beats no route, then the cheaper one
		if (a.QuotePPM > 0) != (b.QuotePPM > 0) {
			return a.QuotePPM > 0
		}
		return a.QuotePPM+a.From.FeePPM < b.QuotePPM+b.From.FeePPM
	}
	for _, m := range ms {
		excess, ok := rebalanceSourceExcess(m)
		if !ok || !usable(m) || m.PeerPubkey == to.PeerPubkey {
			continue
		}
		amt := min64(l.ProbeAmountSat, excess)
		if amt <= 0 || amt < l.RebalanceMinAmountSat {
			continue
		}
		p := &ProbePlan{From: m, To: *to, AmountSat: amt, MaxPPM: ceiling, Reason: ProbeNoRoute}
		if q, ok := quote(m, *to, amt); ok {
			// 0 means "no quote" in the table; a free route is stored as 1.
			p.QuotePPM, p.Reason = max64(q, 1), ""
			if q > ceiling {
				p.Reason = ProbeOverCeiling
			}
		}
		if best == nil || better(p, best) {
			best = p
		}
	}
	if best == nil {
		return nil, "no source with enough balance above 50 %"
	}
	return best, ""
}

// PPMOf returns feeMsat as ppm of amtSat, rounded up.
func PPMOf(feeMsat, amtSat int64) int64 {
	if amtSat <= 0 {
		return 0
	}
	return int64(math.Ceil(float64(feeMsat) * 1000 / float64(amtSat)))
}

// ---------------------------------------------------------------- received

// Marks of failed_htlcs rows that say nothing about demand.
const (
	MarkClosedChannel  = "closed_channel"  // the sender's map is old
	MarkProbeSuspected = "probe_suspected" // a channel that never existed
)

// markUnknownPeerSQL decides the mark of an UNKNOWN_NEXT_PEER failure. An
// empty or zero outgoing channel (lnd does not name one when the next hop was
// given as a node) stays unmarked: nothing is known about it.
const markUnknownPeerSQL = `CASE
	WHEN chan_out IN ('', '0') THEN ''
	WHEN EXISTS (SELECT 1 FROM closed_channels c WHERE c.chan_id=chan_out) THEN '` + MarkClosedChannel + `'
	WHEN EXISTS (SELECT 1 FROM channel_snapshots c WHERE c.chan_id=chan_out) THEN ''
	ELSE '` + MarkProbeSuspected + `' END`

const reasonUnknownNextPeer = "UNKNOWN_NEXT_PEER"
