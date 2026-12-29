package ops

import (
	"database/sql"
	"encoding/json"
	"strconv"
	"time"
)

// ------------------------------------------------------- failed HTLCs

// FailedHTLC is one failed forward observed on the HTLC event stream.
type FailedHTLC struct {
	TS        int64
	ChanIn    string
	ChanOut   string
	AmountSat int64
	Reason    string // e.g. INSUFFICIENT_BALANCE
}

// InsertFailedHTLC stores a failed forward. One to a channel that is not (or
// no longer) ours gets a mark and is left out wherever demand is measured.
func (s *Store) InsertFailedHTLC(f FailedHTLC) error {
	mark := `''`
	if f.Reason == reasonUnknownNextPeer {
		mark = markUnknownPeerSQL
	}
	_, err := s.DB.Exec(`INSERT INTO failed_htlcs(ts, chan_in, chan_out, amount_sat, reason, mark)
		SELECT ts, chan_in, chan_out, amount_sat, reason, `+mark+`
		FROM (SELECT ? AS ts, ? AS chan_in, ? AS chan_out, ? AS amount_sat, ? AS reason)`,
		f.TS, f.ChanIn, f.ChanOut, f.AmountSat, f.Reason)
	return err
}

// FailedByChan returns count and amount of failures by outgoing channel for
// one reason since a time.
func (s *Store) FailedByChan(reason string, since int64) (map[string][2]int64, error) {
	rows, err := s.DB.Query(`SELECT chan_out, COUNT(*), COALESCE(SUM(amount_sat),0) FROM failed_htlcs
		WHERE reason=? AND ts>=? AND mark='' GROUP BY chan_out`, reason, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][2]int64{}
	for rows.Next() {
		var id string
		var n, amt int64
		if err := rows.Scan(&id, &n, &amt); err != nil {
			return nil, err
		}
		out[id] = [2]int64{n, amt}
	}
	return out, rows.Err()
}

// ------------------------------------------------------ liquidity costs

// Who started a liquidity action.
const (
	OriginAgent = "agent" // an approved lnops proposal
	OriginOwner = "owner" // the owner by hand (loop CLI, a rebalance tool, ...)
)

// LiquidityCost is one actual (or estimated) liquidity expense.
type LiquidityCost struct {
	Ref       string `json:"ref"`
	TS        int64  `json:"ts"`
	Kind      string `json:"kind"`
	ChanID    string `json:"chan_id"`
	AmountSat int64  `json:"amount_sat"`
	CostSat   int64  `json:"cost_sat"`
	Estimated bool   `json:"estimated"`
	Detail    string `json:"detail"`
	// Origin is OriginAgent or OriginOwner ("" = unknown, counted as the
	// agent's). Only the agent's costs use up the liquidity budget.
	Origin string `json:"origin,omitempty"`
}

// UpsertLiquidityCost stores a cost. An actual value replaces an estimate
// with the same ref; an estimate never replaces an actual value. The origin
// is set once: a known origin is never overwritten (the executor records
// its own swaps as the agent's before the swap list is synced).
// It returns the stored origin.
func (s *Store) UpsertLiquidityCost(c LiquidityCost) (string, error) {
	_, err := s.DB.Exec(`INSERT INTO liquidity_costs(ref, ts, kind, chan_id, amount_sat, cost_sat, estimated, detail, origin)
		VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT(ref) DO UPDATE SET cost_sat=excluded.cost_sat, estimated=excluded.estimated,
			detail=excluded.detail, amount_sat=excluded.amount_sat
		WHERE liquidity_costs.estimated = 1`,
		c.Ref, c.TS, c.Kind, c.ChanID, c.AmountSat, c.CostSat, b2i(c.Estimated), c.Detail, c.Origin)
	if err != nil {
		return "", err
	}
	if c.Origin != "" {
		if _, err := s.DB.Exec(`UPDATE liquidity_costs SET origin=? WHERE ref=? AND origin=''`, c.Origin, c.Ref); err != nil {
			return "", err
		}
	}
	var origin string
	err = s.DB.QueryRow(`SELECT origin FROM liquidity_costs WHERE ref=?`, c.Ref).Scan(&origin)
	return origin, err
}

// MarkAgentRebalance records that lnops starts a rebalance into chanID now.
func (s *Store) MarkAgentRebalance(chanID string, ts int64) {
	_ = s.SetMeta("agent_rebalance:"+chanID, strconv.FormatInt(ts, 10))
}

// AgentStartedRebalance reports whether lnops started (or executed) a
// rebalance into chanID shortly before ts, the payment's resolve time. The
// external rebalancer may run up to its timeout.
func (s *Store) AgentStartedRebalance(chanID string, ts int64) bool {
	if v, err := strconv.ParseInt(s.GetMeta("agent_rebalance:"+chanID), 10, 64); err == nil &&
		v <= ts+60 && v >= ts-3600 {
		return true
	}
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM ledger WHERE type='rebalance' AND verdict='executed'
		AND chan_id=? AND ts BETWEEN ? AND ?`, chanID, ts-3600, ts+600).Scan(&n)
	return n > 0
}

// PolicyChangeExplained reports whether lnops changed our policy on chanID
// between from and to: an executed fee / inbound / max_htlc change (from a
// proposal or a charge-lnd run) or an experiment start or stop.
func (s *Store) PolicyChangeExplained(chanID string, from, to int64) bool {
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM ledger WHERE chan_id=? AND verdict='executed' AND ts BETWEEN ? AND ?
		AND type IN ('fee_update','inbound_fee_update','max_htlc_update','experiment_start','experiment_stop')`,
		chanID, from, to).Scan(&n)
	return n > 0
}

// ChannelsOfPeer returns the channels with a peer seen in the last day of
// snapshots.
func (s *Store) ChannelsOfPeer(pubkey string) ([]string, error) {
	rows, err := s.DB.Query(`SELECT DISTINCT chan_id FROM channel_snapshots
		WHERE peer_pubkey=? AND ts >= (SELECT MAX(ts) FROM channel_snapshots) - 86400`, pubkey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------ loop quotes

// LoopQuote is one stored quote.
type LoopQuote struct {
	TS        int64  `json:"ts"`
	Direction string `json:"direction"`
	AmountSat int64  `json:"amount_sat"`
	CostSat   int64  `json:"cost_sat"`
	Detail    string `json:"detail,omitempty"`
}

// CostPPM returns the quote cost in ppm of the amount.
func (q LoopQuote) CostPPM() int64 {
	if q.AmountSat <= 0 {
		return 0
	}
	return q.CostSat * 1_000_000 / q.AmountSat
}

// InsertLoopQuote stores a quote.
func (s *Store) InsertLoopQuote(q LoopQuote) error {
	_, err := s.DB.Exec(`INSERT INTO loop_quotes(ts, direction, amount_sat, cost_sat, detail) VALUES(?,?,?,?,?)`,
		q.TS, q.Direction, q.AmountSat, q.CostSat, q.Detail)
	return err
}

// LatestLoopQuotes returns the newest quote batch for a direction (quotes
// within one hour of the newest), sorted by amount.
func (s *Store) LatestLoopQuotes(direction string) ([]LoopQuote, error) {
	rows, err := s.DB.Query(`SELECT ts, direction, amount_sat, cost_sat, detail FROM loop_quotes
		WHERE direction=? AND ts >= (SELECT COALESCE(MAX(ts),0) FROM loop_quotes WHERE direction=?) - 3600
		ORDER BY amount_sat`, direction, direction)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LoopQuote
	for rows.Next() {
		var q LoopQuote
		if err := rows.Scan(&q.TS, &q.Direction, &q.AmountSat, &q.CostSat, &q.Detail); err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, rows.Err()
}

// LoopTerms are swap limits stored in meta by the executor.
type LoopTerms struct {
	OutMinSat int64 `json:"out_min_sat"`
	OutMaxSat int64 `json:"out_max_sat"`
	InMinSat  int64 `json:"in_min_sat"`
	InMaxSat  int64 `json:"in_max_sat"`
	UpdatedAt int64 `json:"updated_at"`
}

// SetLoopTerms stores the terms.
func (s *Store) SetLoopTerms(t LoopTerms) error {
	b, _ := json.Marshal(t)
	return s.SetMeta("loop_terms", string(b))
}

// GetLoopTerms returns the stored terms (zero if unknown).
func (s *Store) GetLoopTerms() LoopTerms {
	var t LoopTerms
	_ = json.Unmarshal([]byte(s.GetMeta("loop_terms")), &t)
	return t
}

// OnchainBalance is the wallet balance recorded by collect.
type OnchainBalance struct {
	Known          bool  `json:"-"`
	ConfirmedSat   int64 `json:"confirmed_sat"`
	UnconfirmedSat int64 `json:"unconfirmed_sat"`
	ReservedAnchor int64 `json:"reserved_anchor_sat"`
	SpendableSat   int64 `json:"spendable_sat"` // confirmed minus the anchor reserve
	UpdatedAt      int64 `json:"updated_at"`
}

// covers reports whether need sat can be paid on-chain (always true when
// the balance is unknown, so an old collector filters nothing).
func (b OnchainBalance) covers(need int64) bool {
	return !b.Known || b.SpendableSat >= need
}

// factValue is the spendable balance for candidate facts (-1 = unknown).
func (b OnchainBalance) factValue() int64 {
	if !b.Known {
		return -1
	}
	return b.SpendableSat
}

// SetOnchainBalance stores the latest wallet balance.
func (s *Store) SetOnchainBalance(b OnchainBalance) error {
	if b.SpendableSat = b.ConfirmedSat - b.ReservedAnchor; b.SpendableSat < 0 {
		b.SpendableSat = 0
	}
	j, _ := json.Marshal(b)
	return s.SetMeta("onchain_balance", string(j))
}

// GetOnchainBalance returns the stored balance; Known is false if none was
// recorded in the last 2 days.
func (s *Store) GetOnchainBalance(now time.Time) OnchainBalance {
	return parseOnchainBalance(s.GetMeta("onchain_balance"), now)
}

func parseOnchainBalance(raw string, now time.Time) OnchainBalance {
	var b OnchainBalance
	if err := json.Unmarshal([]byte(raw), &b); err != nil || b.UpdatedAt == 0 {
		return OnchainBalance{}
	}
	b.Known = now.Unix()-b.UpdatedAt <= 2*24*3600
	return b
}

// LatestFeeEstimate returns the newest sat/vB estimate for a conf target
// (0 if none).
func (s *Store) LatestFeeEstimate(conf int) float64 {
	var v sql.NullFloat64
	_ = s.DB.QueryRow(`SELECT sat_per_vb FROM fee_estimates WHERE conf_target=? ORDER BY ts DESC LIMIT 1`, conf).Scan(&v)
	return v.Float64
}

// ------------------------------------------------------------ graph

// GraphNode is a summarised node from the network graph.
type GraphNode struct {
	Pubkey       string `json:"pubkey"`
	Alias        string `json:"-"`
	NumChannels  int64  `json:"num_channels"`
	CapacitySat  int64  `json:"capacity_sat"`
	MedianFeePPM int64  `json:"median_fee_ppm"`
	LastUpdate   int64  `json:"last_update"`
	HasAddress   bool   `json:"has_address"`
}

// SaveGraphNodes replaces the graph summary of a date and prunes old ones.
func (s *Store) SaveGraphNodes(date string, nodes []GraphNode) error {
	return s.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM graph_nodes WHERE date=? OR date < date(?, '-30 days')`, date, date); err != nil {
			return err
		}
		for _, n := range nodes {
			if _, err := tx.Exec(`INSERT INTO graph_nodes(date, pubkey, alias, num_channels, capacity_sat,
				median_fee_ppm, last_update, has_address) VALUES(?,?,?,?,?,?,?,?)`,
				date, n.Pubkey, n.Alias, n.NumChannels, n.CapacitySat, n.MedianFeePPM, n.LastUpdate, b2i(n.HasAddress)); err != nil {
				return err
			}
		}
		return nil
	})
}

// LatestGraphNodes returns the newest graph summary.
func (s *Store) LatestGraphNodes() ([]GraphNode, error) {
	rows, err := s.DB.Query(`SELECT pubkey, alias, num_channels, capacity_sat, median_fee_ppm, last_update, has_address
		FROM graph_nodes WHERE date = (SELECT MAX(date) FROM graph_nodes) ORDER BY capacity_sat DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GraphNode
	for rows.Next() {
		var n GraphNode
		var addr int
		if err := rows.Scan(&n.Pubkey, &n.Alias, &n.NumChannels, &n.CapacitySat, &n.MedianFeePPM, &n.LastUpdate, &addr); err != nil {
			return nil, err
		}
		n.HasAddress = addr == 1
		out = append(out, n)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------ experiments

// InsertExperiment creates a running experiment.
func (s *Store) InsertExperiment(e Experiment, now time.Time) error {
	_, err := s.DB.Exec(`INSERT INTO experiments(id, status, purpose, chan_id, title, start_date, end_date, kb_path,
		stop_condition_met, variable, value, baseline, created_at) VALUES(?,?,?,?,?,?,?,?,0,?,?,?,?)`,
		e.ID, e.Status, e.Purpose, e.ChanID, e.Title, e.StartDate, e.EndDate, e.KBPath,
		e.Variable, e.Value, e.Baseline, now.Unix())
	return err
}

// FinishExperiment sets a final status with reason and conclusion.
func (s *Store) FinishExperiment(id, status, reason, conclusion string) error {
	_, err := s.DB.Exec(`UPDATE experiments SET status=?, stop_reason=?, conclusion=CASE WHEN ?='' THEN conclusion ELSE ? END
		WHERE id=?`, status, reason, conclusion, conclusion, id)
	return err
}

// MarkExperimentStop flags that a stop condition is met.
func (s *Store) MarkExperimentStop(id, reason string) error {
	_, err := s.DB.Exec(`UPDATE experiments SET stop_condition_met=1, stop_reason=? WHERE id=? AND stop_condition_met=0`, reason, id)
	return err
}

// MarkExperimentEnded moves a running experiment past its end date to ended.
func (s *Store) MarkExperimentEnded(id string) error {
	_, err := s.DB.Exec(`UPDATE experiments SET status='ended' WHERE id=? AND status='running'`, id)
	return err
}

// ------------------------------------------------------------ A/B groups

// ABAssignment is one channel's group.
type ABAssignment struct {
	ChanID     string `json:"chan_id"`
	Group      string `json:"group"`
	PairID     int64  `json:"pair_id"`
	AssignedAt int64  `json:"assigned_at"`
	SyncedAt   int64  `json:"synced_at"`
}

// ABGroups returns all assignments keyed by chan_id.
func (s *Store) ABGroups() (map[string]ABAssignment, error) {
	rows, err := s.DB.Query(`SELECT chan_id, grp, pair_id, assigned_at, synced_at FROM ab_groups`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ABAssignment{}
	for rows.Next() {
		var a ABAssignment
		if err := rows.Scan(&a.ChanID, &a.Group, &a.PairID, &a.AssignedAt, &a.SyncedAt); err != nil {
			return nil, err
		}
		out[a.ChanID] = a
	}
	return out, rows.Err()
}

// ReplaceABGroups replaces all assignments.
func (s *Store) ReplaceABGroups(as []ABAssignment) error {
	return s.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM ab_groups`); err != nil {
			return err
		}
		for _, a := range as {
			if _, err := tx.Exec(`INSERT INTO ab_groups(chan_id, grp, pair_id, assigned_at) VALUES(?,?,?,?)`,
				a.ChanID, a.Group, a.PairID, a.AssignedAt); err != nil {
				return err
			}
		}
		return nil
	})
}

// MarkABSynced records a successful LNDg sync for a channel.
func (s *Store) MarkABSynced(chanID string, ts int64) error {
	_, err := s.DB.Exec(`UPDATE ab_groups SET synced_at=? WHERE chan_id=?`, ts, chanID)
	return err
}
