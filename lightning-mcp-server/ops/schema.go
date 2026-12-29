package ops

// SchemaVersion is bumped whenever the DDL below changes.
//
//	v1: initial tables and views
//	v2: liquidity_costs, graph_nodes, ab_groups, experiment columns; views
//	    are dropped and recreated on every migration.
//	v3: predictions
//	v4: liquidity_costs.origin (agent | owner); the budget counts only
//	    the agent's costs, the 90-day net counts all
//	v5: predictions.kind and .challenge (the weekly challenge slot)
//	v6: probes; failed_htlcs.mark (rows that are no sign of demand)
const SchemaVersion = 6

// tablesSQL creates the ops.db tables (PROJECT.md §9).
//
// Conventions: timestamps are unix seconds (INTEGER), chan_id is stored as
// TEXT (decimal short channel id) to stay JSON-safe, amounts are sat unless
// the column name says msat.
//
// The database deliberately uses the default rollback journal (not WAL) so
// that the agent user can open it with mode=ro without write access to the
// directory.
const tablesSQL = `
CREATE TABLE IF NOT EXISTS meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS node_uptime (
  ts            INTEGER NOT NULL,
  online        INTEGER NOT NULL,
  synced_chain  INTEGER NOT NULL DEFAULT 0,
  synced_graph  INTEGER NOT NULL DEFAULT 0,
  block_height  INTEGER NOT NULL DEFAULT 0,
  num_peers     INTEGER NOT NULL DEFAULT 0,
  version       TEXT NOT NULL DEFAULT '',
  planned       INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_node_uptime_ts ON node_uptime(ts);

CREATE TABLE IF NOT EXISTS channel_snapshots (
  ts            INTEGER NOT NULL,
  chan_id       TEXT NOT NULL,
  channel_point TEXT NOT NULL DEFAULT '',
  peer_pubkey   TEXT NOT NULL,
  peer_alias    TEXT NOT NULL DEFAULT '',
  capacity_sat  INTEGER NOT NULL,
  local_sat     INTEGER NOT NULL,
  remote_sat    INTEGER NOT NULL,
  active        INTEGER NOT NULL,
  private       INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_chan_snap ON channel_snapshots(chan_id, ts);
CREATE INDEX IF NOT EXISTS idx_chan_snap_ts ON channel_snapshots(ts);

CREATE TABLE IF NOT EXISTS peer_uptime (
  ts      INTEGER NOT NULL,
  pubkey  TEXT NOT NULL,
  online  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_peer_uptime ON peer_uptime(pubkey, ts);

CREATE TABLE IF NOT EXISTS policy_snapshots (
  ts                     INTEGER NOT NULL,
  chan_id                TEXT NOT NULL,
  side                   TEXT NOT NULL CHECK (side IN ('local','remote')),
  fee_ppm                INTEGER NOT NULL,
  base_fee_msat          INTEGER NOT NULL,
  inbound_fee_ppm        INTEGER NOT NULL DEFAULT 0,
  inbound_base_fee_msat  INTEGER NOT NULL DEFAULT 0,
  min_htlc_msat          INTEGER NOT NULL DEFAULT 0,
  max_htlc_msat          INTEGER NOT NULL DEFAULT 0,
  time_lock_delta        INTEGER NOT NULL DEFAULT 0,
  disabled               INTEGER NOT NULL DEFAULT 0,
  last_update            INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_policy ON policy_snapshots(chan_id, side, ts);

CREATE TABLE IF NOT EXISTS htlc_seen (
  chan_id            TEXT NOT NULL,
  hash_lock          TEXT NOT NULL,
  incoming           INTEGER NOT NULL,
  amount_sat         INTEGER NOT NULL,
  expiration_height  INTEGER NOT NULL,
  first_seen         INTEGER NOT NULL,
  last_seen          INTEGER NOT NULL,
  PRIMARY KEY (chan_id, hash_lock, incoming)
);

CREATE TABLE IF NOT EXISTS closed_channels (
  chan_id          TEXT PRIMARY KEY,
  peer_pubkey      TEXT NOT NULL,
  capacity_sat     INTEGER NOT NULL,
  close_height     INTEGER NOT NULL,
  close_type       TEXT NOT NULL,
  open_initiator   TEXT NOT NULL,
  close_initiator  TEXT NOT NULL,
  closing_tx       TEXT NOT NULL DEFAULT '',
  first_seen       INTEGER NOT NULL,
  postmortem       TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS forwards (
  ts_ns         INTEGER NOT NULL,
  ts            INTEGER NOT NULL,
  chan_in       TEXT NOT NULL,
  chan_out      TEXT NOT NULL,
  amt_in_msat   INTEGER NOT NULL,
  amt_out_msat  INTEGER NOT NULL,
  fee_msat      INTEGER NOT NULL,
  PRIMARY KEY (ts_ns, chan_in, chan_out, amt_out_msat)
);
CREATE INDEX IF NOT EXISTS idx_fwd_ts ON forwards(ts);
CREATE INDEX IF NOT EXISTS idx_fwd_out ON forwards(chan_out, ts);
CREATE INDEX IF NOT EXISTS idx_fwd_in ON forwards(chan_in, ts);

CREATE TABLE IF NOT EXISTS failed_htlcs (
  ts          INTEGER NOT NULL,
  chan_in     TEXT NOT NULL DEFAULT '',
  chan_out    TEXT NOT NULL DEFAULT '',
  amount_sat  INTEGER NOT NULL DEFAULT 0,
  reason      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_failed_ts ON failed_htlcs(ts);

CREATE TABLE IF NOT EXISTS probes (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  ts          INTEGER NOT NULL,
  hash        TEXT NOT NULL DEFAULT '',
  from_chan   TEXT NOT NULL,
  to_chan     TEXT NOT NULL,
  amount_sat  INTEGER NOT NULL,
  max_ppm     INTEGER NOT NULL,
  quote_ppm   INTEGER NOT NULL DEFAULT 0,
  status      TEXT NOT NULL,
  ppm         INTEGER NOT NULL DEFAULT 0,
  reason      TEXT NOT NULL DEFAULT '',
  stuck_at    TEXT NOT NULL DEFAULT '',
  stuck_next  TEXT NOT NULL DEFAULT '',
  attempts    INTEGER NOT NULL DEFAULT 0,
  elapsed_ms  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_probes_ts ON probes(ts);

CREATE TABLE IF NOT EXISTS fee_estimates (
  ts           INTEGER NOT NULL,
  conf_target  INTEGER NOT NULL,
  sat_per_vb   REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_fee_est ON fee_estimates(ts);

CREATE TABLE IF NOT EXISTS loop_quotes (
  ts           INTEGER NOT NULL,
  direction    TEXT NOT NULL CHECK (direction IN ('out','in')),
  amount_sat   INTEGER NOT NULL,
  cost_sat     INTEGER NOT NULL,
  detail       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_loop_quotes ON loop_quotes(direction, ts);

CREATE TABLE IF NOT EXISTS channel_daily (
  date          TEXT NOT NULL,
  chan_id       TEXT NOT NULL,
  local_ratio   REAL NOT NULL,
  local_sat     INTEGER NOT NULL,
  capacity_sat  INTEGER NOT NULL,
  PRIMARY KEY (date, chan_id)
);

CREATE TABLE IF NOT EXISTS channel_health (
  date     TEXT NOT NULL,
  chan_id  TEXT NOT NULL,
  label    TEXT NOT NULL,
  reasons  TEXT NOT NULL,
  metrics  TEXT NOT NULL,
  PRIMARY KEY (date, chan_id)
);

CREATE TABLE IF NOT EXISTS candidates (
  id       TEXT PRIMARY KEY,
  date     TEXT NOT NULL,
  kind     TEXT NOT NULL,
  type     TEXT NOT NULL,
  chan_id  TEXT NOT NULL DEFAULT '',
  data     TEXT NOT NULL,
  status   TEXT NOT NULL DEFAULT 'open'
);
CREATE INDEX IF NOT EXISTS idx_cand_date ON candidates(date, kind);

CREATE TABLE IF NOT EXISTS predictions (
  proposal_id  TEXT PRIMARY KEY,
  type         TEXT NOT NULL,
  decision     TEXT NOT NULL,
  chan_id      TEXT NOT NULL,
  metric       TEXT NOT NULL,
  op           TEXT NOT NULL,
  value        REAL NOT NULL,
  by_days      INTEGER NOT NULL,
  confidence   TEXT NOT NULL,
  status       TEXT NOT NULL,
  created_ts   INTEGER NOT NULL,
  start_ts     INTEGER NOT NULL DEFAULT 0,
  due_ts       INTEGER NOT NULL DEFAULT 0,
  baseline     REAL,
  actual       REAL,
  graded_ts    INTEGER NOT NULL DEFAULT 0,
  note         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_pred_status ON predictions(status, due_ts);
CREATE INDEX IF NOT EXISTS idx_pred_chan ON predictions(chan_id, created_ts);

CREATE TABLE IF NOT EXISTS ledger (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  ts           INTEGER NOT NULL,
  proposal_id  TEXT NOT NULL,
  type         TEXT NOT NULL,
  chan_id      TEXT NOT NULL DEFAULT '',
  verdict      TEXT NOT NULL,
  reason       TEXT NOT NULL DEFAULT '',
  amount_sat   INTEGER NOT NULL DEFAULT 0,
  cost_sat     INTEGER NOT NULL DEFAULT 0,
  detail       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_ledger_ts ON ledger(ts);
CREATE INDEX IF NOT EXISTS idx_ledger_chan ON ledger(chan_id, ts);

CREATE TABLE IF NOT EXISTS experiments (
  id                  TEXT PRIMARY KEY,
  status              TEXT NOT NULL DEFAULT 'planned',
  purpose             TEXT NOT NULL DEFAULT 'normal',
  chan_id             TEXT NOT NULL DEFAULT '',
  title               TEXT NOT NULL DEFAULT '',
  start_date          TEXT NOT NULL DEFAULT '',
  end_date            TEXT NOT NULL DEFAULT '',
  kb_path             TEXT NOT NULL DEFAULT '',
  stop_condition_met  INTEGER NOT NULL DEFAULT 0
);

-- Actual liquidity costs, reconciled from lnd payments (circular
-- rebalances), loopd swaps and on-chain transactions. The budget is computed
-- from this table, not from estimates.
CREATE TABLE IF NOT EXISTS liquidity_costs (
  ref         TEXT PRIMARY KEY,
  ts          INTEGER NOT NULL,
  kind        TEXT NOT NULL CHECK (kind IN ('rebalance','loop_out','loop_in','open','close')),
  chan_id     TEXT NOT NULL DEFAULT '',
  amount_sat  INTEGER NOT NULL DEFAULT 0,
  cost_sat    INTEGER NOT NULL DEFAULT 0,
  estimated   INTEGER NOT NULL DEFAULT 0,
  detail      TEXT NOT NULL DEFAULT '',
  origin      TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_liq_ts ON liquidity_costs(ts);

CREATE TABLE IF NOT EXISTS graph_nodes (
  date            TEXT NOT NULL,
  pubkey          TEXT NOT NULL,
  alias           TEXT NOT NULL DEFAULT '',
  num_channels    INTEGER NOT NULL,
  capacity_sat    INTEGER NOT NULL,
  median_fee_ppm  INTEGER NOT NULL,
  last_update     INTEGER NOT NULL,
  has_address     INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (date, pubkey)
);

-- A/B control groups (PROJECT.md §7.3). Group A is managed by LNDg
-- Auto-Fees; the agent and the executor never touch its policies.
CREATE TABLE IF NOT EXISTS ab_groups (
  chan_id      TEXT PRIMARY KEY,
  grp          TEXT NOT NULL CHECK (grp IN ('A','B')),
  pair_id      INTEGER NOT NULL,
  assigned_at  INTEGER NOT NULL,
  synced_at    INTEGER NOT NULL DEFAULT 0
);
`

// experimentColumnsV2 are added to experiments by the v2 migration.
var experimentColumnsV2 = []struct{ name, ddl string }{
	{"variable", "TEXT NOT NULL DEFAULT ''"},
	{"value", "INTEGER NOT NULL DEFAULT 0"},
	{"baseline", "TEXT NOT NULL DEFAULT ''"},
	{"stop_reason", "TEXT NOT NULL DEFAULT ''"},
	{"conclusion", "TEXT NOT NULL DEFAULT ''"},
	{"created_at", "INTEGER NOT NULL DEFAULT 0"},
}

// addedColumns are columns added to existing tables after v1. Migrate adds
// the ones that are missing (CREATE TABLE IF NOT EXISTS does not).
var addedColumns = []struct {
	table string
	cols  []struct{ name, ddl string }
}{
	{"experiments", experimentColumnsV2},
	{"predictions", []struct{ name, ddl string }{{"kind", "TEXT NOT NULL DEFAULT ''"}, {"challenge", "INTEGER NOT NULL DEFAULT 0"}}},
	{"liquidity_costs", []struct{ name, ddl string }{{"origin", "TEXT NOT NULL DEFAULT ''"}}},
	{"failed_htlcs", []struct{ name, ddl string }{{"mark", "TEXT NOT NULL DEFAULT ''"}}},
}

// viewNames lists every view so that migrations can drop and recreate them.
var viewNames = []string{
	"v_channel_flow_7d", "v_channel_flow_30d", "v_failed_htlc_7d", "v_failed_htlc_30d",
	"v_rebalance_cost", "v_channel_pnl", "v_budget_status", "v_ab_compare",
}

const nowSQL = `CAST(strftime('%s','now') AS INTEGER)`

const viewsSQL = `
CREATE VIEW v_channel_flow_7d AS
WITH f AS (SELECT * FROM forwards WHERE ts >= ` + nowSQL + ` - 7*86400)
SELECT chan_id,
       SUM(out_sat) AS out_sat, SUM(in_sat) AS in_sat,
       CAST(SUM(fee_msat)/1000 AS INTEGER) AS fee_sat,
       SUM(n_out) AS forwards_out, SUM(n_in) AS forwards_in
FROM (
  SELECT chan_out AS chan_id, amt_out_msat/1000 AS out_sat, 0 AS in_sat, fee_msat, 1 AS n_out, 0 AS n_in FROM f
  UNION ALL
  SELECT chan_in, 0, amt_in_msat/1000, 0, 0, 1 FROM f
) GROUP BY chan_id;

CREATE VIEW v_channel_flow_30d AS
WITH f AS (SELECT * FROM forwards WHERE ts >= ` + nowSQL + ` - 30*86400)
SELECT chan_id,
       SUM(out_sat) AS out_sat, SUM(in_sat) AS in_sat,
       CAST(SUM(fee_msat)/1000 AS INTEGER) AS fee_sat,
       SUM(n_out) AS forwards_out, SUM(n_in) AS forwards_in
FROM (
  SELECT chan_out AS chan_id, amt_out_msat/1000 AS out_sat, 0 AS in_sat, fee_msat, 1 AS n_out, 0 AS n_in FROM f
  UNION ALL
  SELECT chan_in, 0, amt_in_msat/1000, 0, 0, 1 FROM f
) GROUP BY chan_id;

CREATE VIEW v_failed_htlc_7d AS
SELECT chan_out AS chan_id, reason, COUNT(*) AS n, SUM(amount_sat) AS amount_sat
FROM failed_htlcs
WHERE mark = '' AND ts >= ` + nowSQL + ` - 7*86400
GROUP BY chan_out, reason;

CREATE VIEW v_failed_htlc_30d AS
SELECT chan_out AS chan_id, reason, COUNT(*) AS n, SUM(amount_sat) AS amount_sat
FROM failed_htlcs
WHERE mark = '' AND ts >= ` + nowSQL + ` - 30*86400
GROUP BY chan_out, reason;

CREATE VIEW v_rebalance_cost AS
SELECT kind AS method, COUNT(*) AS n, SUM(amount_sat) AS amount_sat, SUM(cost_sat) AS cost_sat,
       CASE WHEN SUM(amount_sat) > 0 THEN CAST(SUM(cost_sat)*1000000/SUM(amount_sat) AS INTEGER) ELSE NULL END AS cost_ppm
FROM liquidity_costs
WHERE kind IN ('rebalance','loop_out','loop_in') AND ts >= ` + nowSQL + ` - 90*86400
GROUP BY kind;

CREATE VIEW v_channel_pnl AS
WITH inc AS (
  SELECT chan_out AS chan_id, CAST(SUM(fee_msat)/1000 AS INTEGER) AS income_sat
  FROM forwards WHERE ts >= ` + nowSQL + ` - 30*86400
  GROUP BY chan_out
), cost AS (
  SELECT chan_id, SUM(cost_sat) AS cost_sat
  FROM liquidity_costs WHERE ts >= ` + nowSQL + ` - 30*86400
  GROUP BY chan_id
)
SELECT inc.chan_id, inc.income_sat, COALESCE(cost.cost_sat,0) AS cost_sat,
       inc.income_sat - COALESCE(cost.cost_sat,0) AS pnl_30d_sat
FROM inc LEFT JOIN cost ON cost.chan_id = inc.chan_id;

CREATE VIEW v_budget_status AS
SELECT
  (SELECT COALESCE(CAST(SUM(fee_msat)/1000 AS INTEGER),0) FROM forwards
     WHERE ts >= ` + nowSQL + ` - 30*86400) AS income_30d_sat,
  (SELECT COALESCE(SUM(cost_sat),0) FROM liquidity_costs
     WHERE origin <> 'owner' AND ts >= ` + nowSQL + ` - 30*86400) AS cost_30d_sat,
  (SELECT COALESCE(CAST(SUM(fee_msat)/1000 AS INTEGER),0) FROM forwards
     WHERE ts >= ` + nowSQL + ` - 90*86400) AS income_90d_sat,
  (SELECT COALESCE(SUM(cost_sat),0) FROM liquidity_costs
     WHERE ts >= ` + nowSQL + ` - 90*86400) AS cost_90d_sat,
  (SELECT COALESCE(SUM(cost_sat),0) FROM liquidity_costs
     WHERE kind = 'rebalance' AND origin <> 'owner' AND ts >= ` + nowSQL + ` - 86400) AS rebalance_24h_sat,
  (SELECT COALESCE(SUM(cost_sat),0) FROM liquidity_costs
     WHERE origin = 'owner' AND ts >= ` + nowSQL + ` - 30*86400) AS owner_cost_30d_sat,
  (SELECT COALESCE(SUM(cost_sat),0) FROM liquidity_costs
     WHERE origin = 'owner' AND ts >= ` + nowSQL + ` - 90*86400) AS owner_cost_90d_sat;

CREATE VIEW v_ab_compare AS
WITH fw AS (
  SELECT chan_out AS chan_id, amt_out_msat/1000 AS out_sat, 0 AS in_sat, fee_msat
  FROM forwards WHERE ts >= ` + nowSQL + ` - 30*86400
  UNION ALL
  SELECT chan_in, 0, amt_in_msat/1000, 0
  FROM forwards WHERE ts >= ` + nowSQL + ` - 30*86400
), per_chan AS (
  SELECT g.chan_id, g.grp,
         COALESCE((SELECT SUM(out_sat + in_sat) FROM fw WHERE fw.chan_id = g.chan_id), 0) AS volume_sat,
         COALESCE((SELECT CAST(SUM(fee_msat)/1000 AS INTEGER) FROM fw WHERE fw.chan_id = g.chan_id), 0) AS income_sat,
         (SELECT COUNT(*) FROM channel_daily d WHERE d.chan_id = g.chan_id
            AND d.date >= date('now','-30 days') AND (d.local_ratio < 0.2 OR d.local_ratio > 0.8)) AS days_outside_band,
         COALESCE((SELECT SUM(cost_sat) FROM liquidity_costs c WHERE c.chan_id = g.chan_id
            AND c.ts >= ` + nowSQL + ` - 30*86400), 0) AS cost_sat
  FROM ab_groups g
)
SELECT grp, COUNT(*) AS channels, SUM(volume_sat) AS volume_30d_sat, SUM(income_sat) AS income_30d_sat,
       SUM(cost_sat) AS cost_30d_sat, SUM(income_sat) - SUM(cost_sat) AS net_30d_sat,
       ROUND(AVG(days_outside_band), 1) AS avg_days_outside_20_80
FROM per_chan GROUP BY grp;
`

// QueryableViews lists the views ops_query_view may read, with the columns
// that may be used as equality filters.
var QueryableViews = map[string][]string{
	"v_channel_flow_7d":  {"chan_id"},
	"v_channel_flow_30d": {"chan_id"},
	"v_failed_htlc_7d":   {"chan_id", "reason"},
	"v_failed_htlc_30d":  {"chan_id", "reason"},
	"v_rebalance_cost":   {"method"},
	"v_channel_pnl":      {"chan_id"},
	"v_budget_status":    {},
	"v_ab_compare":       {"grp"},
}
