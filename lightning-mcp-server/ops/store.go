package ops

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DriverName is the database/sql driver used for ops.db. The pure-Go
// modernc.org/sqlite driver registers itself under this name; it is imported
// by the binary's main package (see opsmode.go) so that this package stays
// free of driver dependencies.
const DriverName = "sqlite"

// Store wraps ops.db.
type Store struct {
	DB       *sql.DB
	ReadOnly bool
}

// Open opens ops.db. Read-only mode uses SQLite's mode=ro so that even a
// bug in serve cannot write (PROJECT.md §16.3).
func Open(path string, readOnly bool) (*Store, error) {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	if readOnly {
		q.Set("mode", "ro")
	} else {
		q.Add("_pragma", "foreign_keys(1)")
	}
	dsn := "file:" + path + "?" + q.Encode()
	db, err := sql.Open(DriverName, dsn)
	if err != nil {
		return nil, err
	}
	if readOnly {
		db.SetMaxOpenConns(4)
	} else {
		db.SetMaxOpenConns(1)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &Store{DB: db, ReadOnly: readOnly}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.DB.Close() }

// Migrate creates tables, applies column additions and recreates views.
func (s *Store) Migrate() error {
	if s.ReadOnly {
		return fmt.Errorf("cannot migrate a read-only store")
	}
	for _, stmt := range splitSQL(tablesSQL) {
		if _, err := s.DB.Exec(stmt); err != nil {
			return fmt.Errorf("migrate: %w\n%s", err, stmt)
		}
	}
	for _, t := range addedColumns {
		cols, err := s.columns(t.table)
		if err != nil {
			return err
		}
		for _, c := range t.cols {
			if !cols[c.name] {
				if _, err := s.DB.Exec(`ALTER TABLE ` + t.table + ` ADD COLUMN ` + c.name + ` ` + c.ddl); err != nil {
					return fmt.Errorf("migrate %s.%s: %w", t.table, c.name, err)
				}
			}
		}
	}
	// v6: mark the rows recorded before the column existed.
	if v, _ := strconv.Atoi(s.GetMeta("schema_version")); v > 0 && v < 6 {
		if _, err := s.DB.Exec(`UPDATE failed_htlcs SET mark=`+markUnknownPeerSQL+` WHERE reason=?`, reasonUnknownNextPeer); err != nil {
			return fmt.Errorf("migrate failed_htlcs.mark: %w", err)
		}
	}
	for _, v := range viewNames {
		if _, err := s.DB.Exec(`DROP VIEW IF EXISTS ` + v); err != nil {
			return err
		}
	}
	for _, stmt := range splitSQL(viewsSQL) {
		if _, err := s.DB.Exec(stmt); err != nil {
			return fmt.Errorf("migrate view: %w\n%s", err, stmt)
		}
	}
	return s.SetMeta("schema_version", fmt.Sprint(SchemaVersion))
}

func (s *Store) columns(table string) (map[string]bool, error) {
	rows, err := s.DB.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = true
	}
	return out, rows.Err()
}

func splitSQL(src string) []string {
	var out []string
	for _, part := range strings.Split(src, ";\n") {
		var lines []string
		for _, l := range strings.Split(part, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(l), "--") {
				lines = append(lines, l)
			}
		}
		if p := strings.TrimSpace(strings.Join(lines, "\n")); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// SetMeta upserts a meta key.
func (s *Store) SetMeta(k, v string) error {
	_, err := s.DB.Exec(`INSERT INTO meta(key,value) VALUES(?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v)
	return err
}

// GetMeta returns a meta value ("" if missing).
func (s *Store) GetMeta(k string) string {
	var v string
	_ = s.DB.QueryRow(`SELECT value FROM meta WHERE key=?`, k).Scan(&v)
	return v
}

// ---------------------------------------------------------------- reads

// ChannelState is the latest snapshot of one open channel.
type ChannelState struct {
	TS           int64  `json:"ts"`
	ChanID       string `json:"chan_id"`
	ChannelPoint string `json:"channel_point"`
	PeerPubkey   string `json:"peer_pubkey"`
	PeerAlias    string `json:"-"`
	CapacitySat  int64  `json:"capacity_sat"`
	LocalSat     int64  `json:"local_sat"`
	RemoteSat    int64  `json:"remote_sat"`
	Active       bool   `json:"active"`
	Private      bool   `json:"private"`
}

// LatestChannels returns channels present in the most recent snapshot batch.
func (s *Store) LatestChannels() ([]ChannelState, error) {
	rows, err := s.DB.Query(`
		SELECT cs.ts, cs.chan_id, cs.channel_point, cs.peer_pubkey, cs.peer_alias,
		       cs.capacity_sat, cs.local_sat, cs.remote_sat, cs.active, cs.private
		FROM channel_snapshots cs
		JOIN (SELECT chan_id, MAX(ts) AS mts FROM channel_snapshots GROUP BY chan_id) m
		  ON cs.chan_id = m.chan_id AND cs.ts = m.mts
		WHERE cs.ts >= (SELECT MAX(ts) FROM channel_snapshots) - 3600
		  AND cs.chan_id NOT IN (SELECT chan_id FROM closed_channels)
		ORDER BY cs.chan_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChannelState
	for rows.Next() {
		var c ChannelState
		var active, priv int
		if err := rows.Scan(&c.TS, &c.ChanID, &c.ChannelPoint, &c.PeerPubkey,
			&c.PeerAlias, &c.CapacitySat, &c.LocalSat, &c.RemoteSat,
			&active, &priv); err != nil {
			return nil, err
		}
		c.Active, c.Private = active == 1, priv == 1
		out = append(out, c)
	}
	return out, rows.Err()
}

// Policy is one side's routing policy.
type Policy struct {
	TS                 int64 `json:"ts"`
	FeePPM             int64 `json:"fee_ppm"`
	BaseFeeMsat        int64 `json:"base_fee_msat"`
	InboundFeePPM      int64 `json:"inbound_fee_ppm"`
	InboundBaseFeeMsat int64 `json:"inbound_base_fee_msat"`
	MinHTLCMsat        int64 `json:"min_htlc_msat"`
	MaxHTLCMsat        int64 `json:"max_htlc_msat"`
	TimeLockDelta      int64 `json:"time_lock_delta"`
	Disabled           bool  `json:"disabled"`
	LastUpdate         int64 `json:"last_update"`
}

// PolicyHistory returns up to limit policy rows (newest first) for one side,
// with consecutive duplicates removed.
func (s *Store) PolicyHistory(chanID, side string, limit int) ([]Policy, error) {
	rows, err := s.DB.Query(`
		SELECT ts, fee_ppm, base_fee_msat, inbound_fee_ppm, inbound_base_fee_msat,
		       min_htlc_msat, max_htlc_msat, time_lock_delta, disabled, last_update
		FROM policy_snapshots WHERE chan_id=? AND side=? ORDER BY ts DESC LIMIT 500`,
		chanID, side)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Policy
	for rows.Next() {
		var p Policy
		var dis int
		if err := rows.Scan(&p.TS, &p.FeePPM, &p.BaseFeeMsat, &p.InboundFeePPM,
			&p.InboundBaseFeeMsat, &p.MinHTLCMsat, &p.MaxHTLCMsat,
			&p.TimeLockDelta, &dis, &p.LastUpdate); err != nil {
			return nil, err
		}
		p.Disabled = dis == 1
		if n := len(out); n > 0 && samePolicy(out[n-1], p) {
			out[n-1].TS = p.TS // keep the earliest ts of an unchanged run
			continue
		}
		out = append(out, p)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func samePolicy(a, b Policy) bool {
	return a.FeePPM == b.FeePPM && a.BaseFeeMsat == b.BaseFeeMsat &&
		a.InboundFeePPM == b.InboundFeePPM && a.MaxHTLCMsat == b.MaxHTLCMsat &&
		a.MinHTLCMsat == b.MinHTLCMsat && a.Disabled == b.Disabled &&
		a.TimeLockDelta == b.TimeLockDelta
}

// FeeIgnores returns the channels charge-lnd must not touch, with the
// reason: A/B group A (LNDg Auto-Fees) and channels with a running fee_ppm
// experiment (the experiment owns that fee until it stops).
func (s *Store) FeeIgnores() map[string]string {
	out := map[string]string{}
	if ab, err := s.ABGroups(); err == nil {
		for id, a := range ab {
			if a.Group == "A" {
				out[id] = "A/B control group"
			}
		}
	}
	if running, err := s.Experiments("running"); err == nil {
		for _, x := range running {
			if x.Variable == "fee_ppm" && x.ChanID != "" {
				out[x.ChanID] = "fee_ppm experiment " + x.ID
			}
		}
	}
	return out
}

// MarkFeeIgnores sets Ignore on the channels charge-lnd must not touch and
// returns their ids.
func MarkFeeIgnores(chs []FeeChannel, ignores map[string]string) []string {
	var ids []string
	for i := range chs {
		if note, ok := ignores[chs[i].ChanID]; ok {
			chs[i].Ignore, chs[i].IgnoreNote = true, note
			ids = append(ids, chs[i].ChanID)
		}
	}
	return ids
}

// FeeChannels returns our open channels (latest snapshot) with our current
// fee; channels charge-lnd must not touch (FeeIgnores) are marked.
func (s *Store) FeeChannels() ([]FeeChannel, error) {
	chans, err := s.LatestChannels()
	if err != nil {
		return nil, err
	}
	out := make([]FeeChannel, 0, len(chans))
	for _, c := range chans {
		f := FeeChannel{ChanID: c.ChanID, CapacitySat: c.CapacitySat, LocalSat: c.LocalSat,
			RemoteSat: c.RemoteSat}
		if lp, ok := s.LatestPolicy(c.ChanID, "local"); ok {
			f.FeePPM = lp.FeePPM
		}
		out = append(out, f)
	}
	MarkFeeIgnores(out, s.FeeIgnores())
	return out, nil
}

// LastFeePolicyChange returns when the last fee policy was applied.
func (s *Store) LastFeePolicyChange() (int64, bool) {
	var ts sql.NullInt64
	_ = s.DB.QueryRow(`SELECT MAX(ts) FROM ledger WHERE type='fee_policy_update' AND verdict='executed'`).Scan(&ts)
	return ts.Int64, ts.Valid
}

// LatestPolicy returns the newest policy row for one side.
func (s *Store) LatestPolicy(chanID, side string) (Policy, bool) {
	h, err := s.PolicyHistory(chanID, side, 1)
	if err != nil || len(h) == 0 {
		return Policy{}, false
	}
	return h[0], true
}

// DailyRatio is one point of balance history.
type DailyRatio struct {
	Date       string  `json:"date"`
	LocalRatio float64 `json:"local_ratio"`
}

// BalanceHistory returns daily local ratios, oldest first.
func (s *Store) BalanceHistory(chanID string, days int) ([]DailyRatio, error) {
	rows, err := s.DB.Query(`SELECT date, local_ratio FROM channel_daily
		WHERE chan_id=? ORDER BY date DESC LIMIT ?`, chanID, days)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DailyRatio
	for rows.Next() {
		var d DailyRatio
		if err := rows.Scan(&d.Date, &d.LocalRatio); err != nil {
			return nil, err
		}
		d.LocalRatio = round2(d.LocalRatio)
		out = append(out, d)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

// HealthRow is a stored health result plus the metrics it was computed from.
type HealthRow struct {
	Date    string         `json:"date"`
	Result  HealthResult   `json:"result"`
	Metrics ChannelMetrics `json:"metrics"`
}

// LatestHealth returns the health rows of the most recent scoring date.
func (s *Store) LatestHealth() (string, map[string]HealthRow, error) {
	var date sql.NullString
	if err := s.DB.QueryRow(`SELECT MAX(date) FROM channel_health`).Scan(&date); err != nil {
		return "", nil, err
	}
	out := map[string]HealthRow{}
	if !date.Valid {
		return "", out, nil
	}
	rows, err := s.DB.Query(`SELECT chan_id, label, reasons, metrics FROM channel_health WHERE date=?`, date.String)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, label, reasons, metrics string
		if err := rows.Scan(&id, &label, &reasons, &metrics); err != nil {
			return "", nil, err
		}
		hr := HealthRow{Date: date.String}
		hr.Result.ChanID = id
		hr.Result.Label = HealthLabel(label)
		_ = json.Unmarshal([]byte(reasons), &hr.Result.Reasons)
		_ = json.Unmarshal([]byte(metrics), &hr.Metrics)
		out[id] = hr
	}
	return date.String, out, rows.Err()
}

// Candidates returns candidates for a date (newest date if empty) and kind
// (all if empty).
func (s *Store) Candidates(date, kind string) (string, []Candidate, error) {
	if date == "" {
		var d sql.NullString
		// The last day that was calculated, not the last day that had
		// candidates: a day with none leaves no row here, and older
		// candidates must not pass as current.
		if err := s.DB.QueryRow(`SELECT COALESCE((SELECT MAX(date) FROM channel_health),
			(SELECT MAX(date) FROM candidates))`).Scan(&d); err != nil {
			return "", nil, err
		}
		if !d.Valid {
			return "", nil, nil
		}
		date = d.String
	}
	q := `SELECT data FROM candidates WHERE date=? AND status='open'`
	args := []any{date}
	if kind != "" {
		q += ` AND kind=?`
		args = append(args, kind)
	}
	q += ` ORDER BY id`
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return date, nil, err
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return date, nil, err
		}
		var c Candidate
		if json.Unmarshal([]byte(data), &c) == nil {
			out = append(out, c)
		}
	}
	return date, out, rows.Err()
}

// CandidateByID looks up one candidate.
func (s *Store) CandidateByID(id string) (Candidate, bool) {
	var data string
	if err := s.DB.QueryRow(`SELECT data FROM candidates WHERE id=?`, id).Scan(&data); err != nil {
		return Candidate{}, false
	}
	var c Candidate
	if json.Unmarshal([]byte(data), &c) != nil {
		return Candidate{}, false
	}
	return c, true
}

// Ledger returns ledger rows newer than since (unix), newest first.
func (s *Store) Ledger(since int64, limit int) ([]LedgerEntry, error) {
	rows, err := s.DB.Query(`SELECT ts, proposal_id, type, chan_id, verdict, reason, cost_sat, detail
		FROM ledger WHERE ts >= ? ORDER BY ts DESC, id DESC LIMIT ?`, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LedgerEntry
	for rows.Next() {
		var e LedgerEntry
		if err := rows.Scan(&e.TS, &e.ProposalID, &e.Type, &e.ChanID, &e.Verdict,
			&e.Reason, &e.CostSat, &e.Detail); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// LastPolicyChange returns the unix time of the last executed (or dry-run)
// policy change for a channel, and whether one exists.
func (s *Store) LastPolicyChange(chanID string, includeDryRun bool) (int64, bool) {
	verdicts := `('executed')`
	if includeDryRun {
		verdicts = `('executed','dry_run')`
	}
	var ts sql.NullInt64
	_ = s.DB.QueryRow(`SELECT MAX(ts) FROM ledger WHERE chan_id=? AND verdict IN `+verdicts+`
		AND type IN ('fee_update','inbound_fee_update','max_htlc_update')`, chanID).Scan(&ts)
	return ts.Int64, ts.Valid
}

// BudgetTotals is the row of v_budget_status.
type BudgetTotals struct {
	Income30, Cost30, Income90, Cost90, Rebalance24h, OwnerCost30, OwnerCost90 int64
}

// BudgetTotals returns income/cost totals for the budget. Cost30 and
// Rebalance24h are the agent's costs only; Cost90 is every cost.
func (s *Store) BudgetTotals() (BudgetTotals, error) {
	var t BudgetTotals
	err := s.DB.QueryRow(`SELECT income_30d_sat, cost_30d_sat, income_90d_sat, cost_90d_sat, rebalance_24h_sat,
		owner_cost_30d_sat, owner_cost_90d_sat FROM v_budget_status`).
		Scan(&t.Income30, &t.Cost30, &t.Income90, &t.Cost90, &t.Rebalance24h, &t.OwnerCost30, &t.OwnerCost90)
	return t, err
}

// Budget computes the liquidity budget.
func (s *Store) Budget(margin int64) (Budget, error) {
	t, err := s.BudgetTotals()
	if err != nil {
		return Budget{}, err
	}
	b := ComputeBudget(t.Income30, t.Cost30, t.Income90, t.Cost90, margin)
	b.Rebalance24hSat = t.Rebalance24h
	b.OwnerSpent30dSat = t.OwnerCost30
	b.OwnerCost90dSat = t.OwnerCost90
	return b, nil
}

// NodeStatus summarises node availability.
type NodeStatus struct {
	Online      bool    `json:"online"`
	Synced      bool    `json:"synced"`
	LastSeen    string  `json:"last_seen"`
	BlockHeight int64   `json:"block_height"`
	NumPeers    int64   `json:"num_peers"`
	Version     string  `json:"version"`
	Uptime7dPct float64 `json:"uptime_7d_pct"` // answered getinfo, planned stops excluded
	// SyncedUptime7dPct also requires synced_to_chain: an unsynced node
	// answers but is useless to peers. This is the KPI (IMPL_12 §12.1).
	SyncedUptime7dPct float64 `json:"synced_uptime_7d_pct"`
	// OnchainSpendableSat funds opens and Loop In (-1 = unknown).
	OnchainSpendableSat int64 `json:"onchain_spendable_sat"`
	DataStale           bool  `json:"data_stale"`
}

// NodeStatus returns the latest node status.
func (s *Store) NodeStatus(now time.Time) (NodeStatus, error) {
	var ns NodeStatus
	var ts int64
	var online, sc, sg int
	err := s.DB.QueryRow(`SELECT ts, online, synced_chain, synced_graph, block_height, num_peers, version
		FROM node_uptime ORDER BY ts DESC LIMIT 1`).
		Scan(&ts, &online, &sc, &sg, &ns.BlockHeight, &ns.NumPeers, &ns.Version)
	if err == sql.ErrNoRows {
		ns.DataStale = true
		return ns, nil
	}
	if err != nil {
		return ns, err
	}
	ns.Online = online == 1
	ns.Synced = sc == 1 && sg == 1
	ns.LastSeen = time.Unix(ts, 0).UTC().Format(time.RFC3339)
	ns.DataStale = now.Unix()-ts > 600
	var avg, synced sql.NullFloat64
	_ = s.DB.QueryRow(`SELECT AVG(online), AVG(CASE WHEN online=1 AND synced_chain=1 THEN 1.0 ELSE 0.0 END)
		FROM node_uptime WHERE planned=0 AND ts >= ?`,
		now.Add(-7*24*time.Hour).Unix()).Scan(&avg, &synced)
	ns.Uptime7dPct = round2(avg.Float64 * 100)
	ns.SyncedUptime7dPct = round2(synced.Float64 * 100)
	ns.OnchainSpendableSat = s.GetOnchainBalance(now).factValue()
	return ns, nil
}

// Experiment is one experiment row.
type Experiment struct {
	ID               string `json:"id"`
	Status           string `json:"status"` // planned | running | ended | stopped | concluded
	Purpose          string `json:"purpose"`
	ChanID           string `json:"chan_id"`
	Title            string `json:"title"`
	StartDate        string `json:"start_date"`
	EndDate          string `json:"end_date"`
	KBPath           string `json:"kb_path"`
	StopConditionMet bool   `json:"stop_condition_met"`
	Variable         string `json:"variable"`
	Value            int64  `json:"value"`
	Baseline         string `json:"baseline,omitempty"`
	StopReason       string `json:"stop_reason,omitempty"`
	Conclusion       string `json:"conclusion,omitempty"`
}

const expCols = `id, status, purpose, chan_id, title, start_date, end_date, kb_path, stop_condition_met,
	variable, value, baseline, stop_reason, conclusion`

func scanExperiment(sc interface{ Scan(...any) error }) (Experiment, error) {
	var e Experiment
	var stop int
	err := sc.Scan(&e.ID, &e.Status, &e.Purpose, &e.ChanID, &e.Title, &e.StartDate, &e.EndDate,
		&e.KBPath, &stop, &e.Variable, &e.Value, &e.Baseline, &e.StopReason, &e.Conclusion)
	e.StopConditionMet = stop == 1
	return e, err
}

// Experiments returns experiments with the given statuses (all if none).
func (s *Store) Experiments(statuses ...string) ([]Experiment, error) {
	q := `SELECT ` + expCols + ` FROM experiments`
	var args []any
	if len(statuses) > 0 {
		q += ` WHERE status IN (` + strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",") + `)`
		for _, st := range statuses {
			args = append(args, st)
		}
	}
	q += ` ORDER BY id`
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Experiment
	for rows.Next() {
		e, err := scanExperiment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ExperimentByID returns one experiment.
func (s *Store) ExperimentByID(id string) (Experiment, bool) {
	e, err := scanExperiment(s.DB.QueryRow(`SELECT `+expCols+` FROM experiments WHERE id=?`, id))
	return e, err == nil
}

// ClosedChannel is one closed_channels row.
type ClosedChannel struct {
	ChanID         string `json:"chan_id"`
	PeerPubkey     string `json:"peer_pubkey"`
	CapacitySat    int64  `json:"capacity_sat"`
	CloseHeight    int64  `json:"close_height"`
	CloseType      string `json:"close_type"`
	OpenInitiator  string `json:"open_initiator"`
	CloseInitiator string `json:"close_initiator"`
	FirstSeen      int64  `json:"first_seen"`
	Postmortem     string `json:"postmortem"`
}

// ClosedSince returns channels first seen closed at or after since.
func (s *Store) ClosedSince(since int64) ([]ClosedChannel, error) {
	rows, err := s.DB.Query(`SELECT chan_id, peer_pubkey, capacity_sat, close_height, close_type,
		open_initiator, close_initiator, first_seen, postmortem
		FROM closed_channels WHERE first_seen >= ? ORDER BY first_seen DESC`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ClosedChannel
	for rows.Next() {
		var c ClosedChannel
		if err := rows.Scan(&c.ChanID, &c.PeerPubkey, &c.CapacitySat, &c.CloseHeight,
			&c.CloseType, &c.OpenInitiator, &c.CloseInitiator, &c.FirstSeen,
			&c.Postmortem); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// QueryView reads a whitelisted view with optional equality filters.
func (s *Store) QueryView(view string, filters map[string]string, limit int) ([]map[string]any, error) {
	allowed, ok := QueryableViews[view]
	if !ok {
		names := make([]string, 0, len(QueryableViews))
		for k := range QueryableViews {
			names = append(names, k)
		}
		sort.Strings(names)
		return nil, fmt.Errorf("unknown view %q; allowed views: %s", view, strings.Join(names, ", "))
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	q := `SELECT * FROM ` + view
	var where []string
	var args []any
	fkeys := make([]string, 0, len(filters))
	for k := range filters {
		fkeys = append(fkeys, k)
	}
	sort.Strings(fkeys)
	for _, k := range fkeys {
		if !contains(allowed, k) {
			return nil, fmt.Errorf("filter %q is not allowed on %s (allowed: %s)", k, view, strings.Join(allowed, ", "))
		}
		where = append(where, k+" = ?")
		args = append(args, filters[k])
	}
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += fmt.Sprintf(` LIMIT %d`, limit)
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := map[string]any{}
		for i, c := range cols {
			if b, ok := vals[i].([]byte); ok {
				m[c] = string(b)
			} else {
				m[c] = vals[i]
			}
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
