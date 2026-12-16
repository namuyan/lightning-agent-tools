package ops

import (
	"database/sql"
	"encoding/json"
)

// Write helpers used by the collector (collect mode) and the executor
// (execute mode). serve never calls these: it opens ops.db read-only.

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// InsertNodeUptime records one node liveness sample.
func (s *Store) InsertNodeUptime(ts int64, online, syncedChain, syncedGraph bool,
	height, peers int64, version string, planned bool) error {
	_, err := s.DB.Exec(`INSERT INTO node_uptime(ts, online, synced_chain, synced_graph,
		block_height, num_peers, version, planned) VALUES(?,?,?,?,?,?,?,?)`,
		ts, b2i(online), b2i(syncedChain), b2i(syncedGraph), height, peers, version, b2i(planned))
	return err
}

// InsertChannelSnapshots records a batch of channel snapshots in one tx.
func (s *Store) InsertChannelSnapshots(rows []ChannelState) error {
	return s.tx(func(tx *sql.Tx) error {
		st, err := tx.Prepare(`INSERT INTO channel_snapshots(ts, chan_id, channel_point,
			peer_pubkey, peer_alias, capacity_sat, local_sat, remote_sat, active, private)
			VALUES(?,?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer st.Close()
		for _, c := range rows {
			if _, err := st.Exec(c.TS, c.ChanID, c.ChannelPoint, c.PeerPubkey, c.PeerAlias,
				c.CapacitySat, c.LocalSat, c.RemoteSat, b2i(c.Active), b2i(c.Private)); err != nil {
				return err
			}
		}
		return nil
	})
}

// InsertPeerUptime records peer liveness samples.
func (s *Store) InsertPeerUptime(ts int64, online map[string]bool) error {
	return s.tx(func(tx *sql.Tx) error {
		for pk, on := range online {
			if _, err := tx.Exec(`INSERT INTO peer_uptime(ts, pubkey, online) VALUES(?,?,?)`,
				ts, pk, b2i(on)); err != nil {
				return err
			}
		}
		return nil
	})
}

// PolicyRow is one policy snapshot to insert.
type PolicyRow struct {
	ChanID string
	Side   string
	Policy
}

// InsertPolicies records policy snapshots.
func (s *Store) InsertPolicies(ts int64, rows []PolicyRow) error {
	return s.tx(func(tx *sql.Tx) error {
		for _, r := range rows {
			if _, err := tx.Exec(`INSERT INTO policy_snapshots(ts, chan_id, side, fee_ppm,
				base_fee_msat, inbound_fee_ppm, inbound_base_fee_msat, min_htlc_msat,
				max_htlc_msat, time_lock_delta, disabled, last_update)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
				ts, r.ChanID, r.Side, r.FeePPM, r.BaseFeeMsat, r.InboundFeePPM,
				r.InboundBaseFeeMsat, r.MinHTLCMsat, r.MaxHTLCMsat, r.TimeLockDelta,
				b2i(r.Disabled), r.LastUpdate); err != nil {
				return err
			}
		}
		return nil
	})
}

// HTLCRow is one currently pending HTLC.
type HTLCRow struct {
	ChanID           string
	HashLock         string
	Incoming         bool
	AmountSat        int64
	ExpirationHeight int64
}

// UpsertHTLCs updates first/last seen for pending HTLCs.
func (s *Store) UpsertHTLCs(ts int64, rows []HTLCRow) error {
	return s.tx(func(tx *sql.Tx) error {
		for _, h := range rows {
			if _, err := tx.Exec(`INSERT INTO htlc_seen(chan_id, hash_lock, incoming, amount_sat,
				expiration_height, first_seen, last_seen) VALUES(?,?,?,?,?,?,?)
				ON CONFLICT(chan_id, hash_lock, incoming) DO UPDATE SET last_seen=excluded.last_seen`,
				h.ChanID, h.HashLock, b2i(h.Incoming), h.AmountSat, h.ExpirationHeight, ts, ts); err != nil {
				return err
			}
		}
		// Forget HTLCs resolved more than 7 days ago.
		_, err := tx.Exec(`DELETE FROM htlc_seen WHERE last_seen < ?`, ts-7*86400)
		return err
	})
}

// UpsertClosed records a closed channel. It returns true if the channel was
// not known before (i.e. newly detected).
func (s *Store) UpsertClosed(c ClosedChannel) (bool, error) {
	res, err := s.DB.Exec(`INSERT OR IGNORE INTO closed_channels(chan_id, peer_pubkey,
		capacity_sat, close_height, close_type, open_initiator, close_initiator, closing_tx, first_seen)
		VALUES(?,?,?,?,?,?,?,?,?)`, c.ChanID, c.PeerPubkey, c.CapacitySat, c.CloseHeight,
		c.CloseType, c.OpenInitiator, c.CloseInitiator, "", c.FirstSeen)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Forward is one forwarding event.
type Forward struct {
	TSNs       int64
	ChanIn     string
	ChanOut    string
	AmtInMsat  int64
	AmtOutMsat int64
	FeeMsat    int64
}

// InsertForwards stores forwarding events (duplicates ignored).
func (s *Store) InsertForwards(rows []Forward) error {
	return s.tx(func(tx *sql.Tx) error {
		for _, f := range rows {
			if _, err := tx.Exec(`INSERT OR IGNORE INTO forwards(ts_ns, ts, chan_in, chan_out,
				amt_in_msat, amt_out_msat, fee_msat) VALUES(?,?,?,?,?,?,?)`,
				f.TSNs, f.TSNs/1e9, f.ChanIn, f.ChanOut, f.AmtInMsat, f.AmtOutMsat, f.FeeMsat); err != nil {
				return err
			}
		}
		return nil
	})
}

// LastForwardTSNs returns the newest stored forward timestamp (ns).
func (s *Store) LastForwardTSNs() int64 {
	var v sql.NullInt64
	_ = s.DB.QueryRow(`SELECT MAX(ts_ns) FROM forwards`).Scan(&v)
	return v.Int64
}

// InsertFeeEstimate stores an on-chain fee estimate.
func (s *Store) InsertFeeEstimate(ts int64, conf int, satPerVB float64) error {
	_, err := s.DB.Exec(`INSERT INTO fee_estimates(ts, conf_target, sat_per_vb) VALUES(?,?,?)`,
		ts, conf, satPerVB)
	return err
}

// InsertLedger appends a ledger entry.
func (s *Store) InsertLedger(e LedgerEntry, amountSat int64) error {
	_, err := s.DB.Exec(`INSERT INTO ledger(ts, proposal_id, type, chan_id, verdict, reason,
		amount_sat, cost_sat, detail) VALUES(?,?,?,?,?,?,?,?,?)`,
		e.TS, e.ProposalID, e.Type, e.ChanID, e.Verdict, e.Reason, amountSat, e.CostSat, e.Detail)
	return err
}

// SaveHealth upserts health rows for a date.
func (s *Store) SaveHealth(date string, rows []HealthRow) error {
	return s.tx(func(tx *sql.Tx) error {
		for _, r := range rows {
			reasons, _ := json.Marshal(r.Result.Reasons)
			metrics, _ := json.Marshal(r.Metrics)
			if _, err := tx.Exec(`INSERT INTO channel_health(date, chan_id, label, reasons, metrics)
				VALUES(?,?,?,?,?) ON CONFLICT(date, chan_id) DO UPDATE SET
				label=excluded.label, reasons=excluded.reasons, metrics=excluded.metrics`,
				date, r.Result.ChanID, string(r.Result.Label), string(reasons), string(metrics)); err != nil {
				return err
			}
		}
		return nil
	})
}

// SaveDaily upserts daily balance samples.
func (s *Store) SaveDaily(date string, chans []ChannelState) error {
	return s.tx(func(tx *sql.Tx) error {
		for _, c := range chans {
			ratio := 0.0
			if c.CapacitySat > 0 {
				ratio = float64(c.LocalSat) / float64(c.CapacitySat)
			}
			if _, err := tx.Exec(`INSERT INTO channel_daily(date, chan_id, local_ratio, local_sat, capacity_sat)
				VALUES(?,?,?,?,?) ON CONFLICT(date, chan_id) DO UPDATE SET
				local_ratio=excluded.local_ratio, local_sat=excluded.local_sat, capacity_sat=excluded.capacity_sat`,
				date, c.ChanID, ratio, c.LocalSat, c.CapacitySat); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReplaceCandidates replaces the open candidates of a date.
func (s *Store) ReplaceCandidates(date string, cands []Candidate) error {
	return s.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`DELETE FROM candidates WHERE date=? AND status='open'`, date); err != nil {
			return err
		}
		for _, c := range cands {
			data, _ := json.Marshal(c)
			if _, err := tx.Exec(`INSERT INTO candidates(id, date, kind, type, chan_id, data)
				VALUES(?,?,?,?,?,?)`, c.ID, date, c.Kind, c.Type, c.ChanID, string(data)); err != nil {
				return err
			}
		}
		return nil
	})
}

// HasCandidates reports whether candidates exist for a date.
func (s *Store) HasCandidates(date string) bool {
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM candidates WHERE date=?`, date).Scan(&n)
	return n > 0
}

func (s *Store) tx(fn func(*sql.Tx) error) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}
