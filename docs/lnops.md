# lnops: agent-assisted node operations (fork addition)

This fork adds an operations layer to `lightning-mcp-server`, following
`PROJECT.md` (Japanese planning doc in the claude.ai Project) and the agent
instructions in `lightning-mcp-server/deploy/agent/AGENT.md`.

Goal: keep channels from being closed by peers, keep liquidity costs roughly
equal to routing income over 90 days, and learn from small experiments, with
an LLM agent that can **only read and propose**.

## One binary, four modes

| Mode | OS user | Credentials | Does |
|---|---|---|---|
| `serve` | `lnagent` | `readonly.macaroon`, `ops.db` read-only (`mode=ro`) | MCP server for the agent: `ops_*` tools (+ optional `node_*` live checks) |
| `collect` | `lncollect` | `readonly.macaroon`, `ops.db` read-write | Polls lnd, writes `ops.db`, daily health scores + fee candidates, alerts |
| `execute` | `lnexec` | restricted lnd macaroon, rebalance macaroon (can pay), loopd macaroon, LNDg password | Re-validates queued proposals, applies `guardrails.yaml`, executes / queues for approval / rejects, writes the ledger. Also: Loop quotes (`quotes`), A/B groups (`ab-assign`, `ab-sync`). **No MCP.** |
| `notify` | `lnexec` | `notify.yaml` (Telegram / SMTP / webhook secrets) | Sends alerts, agent flags and approval requests; optional Telegram `/approve` `/reject` `/halt` from one chat |

Running the binary without a subcommand keeps the upstream behaviour (LNC
read-only MCP server).

```
lightning-mcp-server serve   --live=grpc|lnc|none --ops --profile=daily|weekly|alert ...
lightning-mcp-server collect [--once=node|channels|htlcs|policies|closed|forwards|fees|derive|all] [--init-db] ...
lightning-mcp-server execute [flags] run | list | approve <id> | reject <id> <reason...> | quotes | ab-assign | ab-sync
lightning-mcp-server notify  [flags] watch | test
```

## Code layout

Upstream code is untouched except for a 4-line hook in `daemon.go` `main()`
and two `go.mod` lines that promote already-present indirect dependencies
(`modernc.org/sqlite`, `gopkg.in/yaml.v3`) to direct.

| Path | Contents |
|---|---|
| `ops/` | Data model, `ops.db` schema & views (§9), health scoring (§2.5), fee candidates, proposal validation (short/free/full forms), briefing (§17.3), kb/queue file handling. Stdlib only. |
| `ops/mcptools/` | The 12 `ops_*` MCP tools (§16.2) and `--profile` filtering |
| `nodegrpc/` | Direct gRPC dial with TLS + macaroon (refuses `admin.macaroon`), read-only `node_*` tools |
| `collector/` | Polling jobs (§4.2), daily derivation, alerts |
| `executor/` | Guardrails (YAML), evaluation, queue processing, approvals, HALT; lnd policy/open/close, Loop swaps, circular rebalances, experiments, A/B pairing |
| `loopclient/` | loopd REST client (no extra Go dependencies) |
| `lndgclient/` | LNDg API client (per-channel `auto_fees`) |
| `notify/` | Telegram / SMTP / webhook delivery and Telegram commands |
| `opsmode.go` | Subcommand wiring |
| `deploy/` | `guardrails.example.yaml`, systemd units, MCP config example, `AGENT.md`, kb templates |

## Data flow

```
collect ──writes──> ops.db <──reads (ro)── serve <──MCP── agent (Muse)
   │                  ▲                      │
   └─ alerts ─> state/alerts/                └─ writes ─> proposals/*.json, state/{runs,flags,diary}, kb/
                      │
execute ──reads proposals/*.json, checks guardrails, lnd UpdateChannelPolicy,
          writes ledger (ops.db), moves to proposals/done/, approvals/pending/
```

## Defaults chosen in this implementation

These were open in PROJECT.md §12 and were set to the planned / safest value.
Change them in `guardrails.yaml` or with flags.

| Item | Choice |
|---|---|
| DB | SQLite (`modernc.org/sqlite`, pure Go, no CGO). Rollback journal (not WAL) so the agent can open it read-only. |
| lnd connection | Direct gRPC with `readonly.macaroon` (LNC tools still available with `--live=lnc`). |
| LNDg | **Not required.** The collector reads forwards, policies and closes directly from lnd, so Phase 0 can start before LNDg is installed. LNDg (A/B control group, failed HTLC stream) can be added later. |
| Executor | `dry_run: true` by default. Automatic: fee / inbound fee / `max_htlc` changes and experiment start/stop. Rebalance, Loop, open and close always wait for approval (`approval_actions`); open/close can never be automatic. |
| HALT / MAINTENANCE | `/opt/lnops/control/HALT` and `/opt/lnops/control/MAINTENANCE` (PROJECT.md §14 says `config/HALT`; moved to a separate directory so that `lnexec` can create HALT without write access to the directory holding `guardrails.yaml`). |
| Peer kb files | Named by pubkey prefix (`kb/peers/<16 hex>.md`), never by alias (aliases are attacker-controlled). |
| Candidates | Generated once per local day after `--derive-hour` (default 02:00) so ids stay stable for the agent. Valid for that day only. |
| Notifications | Telegram (with optional commands), SMTP e-mail and a generic webhook (ntfy). Configure one or more in `notify.yaml`. |

## Health rules (initial thresholds, `guardrails.yaml: health`)

- **critical**: stuck pending HTLC (> 1 h) or one expiring in < 40 blocks; peer
  disabled its policy while online; our policy disabled while the peer is
  online; channel inactive ≥ 24 h.
- **danger**: no forward (either direction) ≥ 30 days; local ratio outside
  10–90 % for ≥ 14 days; peer uptime < 95 % (7 d).
- **watch**: no forward ≥ 14 days; local ratio outside 20–80 % for ≥ 7 days;
  peer uptime < 99 % (7 d).
- Channels younger than 7 days are not judged on idleness.

## Fee candidates (zero-cost recovery)

Only for `watch` / `danger`, and only if the channel's policy has not changed
in the last 24 h:

| Situation | Candidate |
|---|---|
| local ≥ 80 % | lower outbound fee by ≤ 25 %; remove an inbound discount if present |
| local ≤ 20 % | inbound discount −50 ppm (floor −500); if draining, raise fee ≤ 25 % |
| balanced but idle ≥ 14 d | lower outbound fee by ≤ 25 % |

## Docker (recommended)

`lightning-mcp-server/deploy/docker/` runs `collect`, `execute` (every 15 min),
`quotes` (every 6 h), `feepolicy` (charge-lnd from the approved fee table,
three times a day) and `notify` as one compose stack. `serve` is available as
`mcp-remote` (profile `remote`: HTTP with bearer tokens for a cloud agent, all
proposals need approval, no lnd credentials) and as the stdio `mcp` service
(profile `agent`, for manual tests). One host user owns `/opt/lnops`;
privilege separation is done by mounts (the MCP containers never see the
executor or Loop credentials, `approvals/`, or a writable `ops.db`). lnd,
loopd and LNDg stay outside the stack (`network_mode: host`). See
`deploy/docker/README.md` (Japanese) for setup and daily operation, and
`deploy/node/README.md` for the host-side watchdog and credential sync.

The systemd setup below is kept only as a sketch and is **not maintained**.
Known gaps: the units use `Group=lnops`, which the steps never create; the
policy macaroon below lacks the permissions the executor now needs (use the
list in `deploy/docker/executor.perms`); the `execute` commands need the same
`--lnd-*` and Loop flags as `lnops-execute.service`; there is no unit for the
fee policy runner or the remote MCP server. Use Docker.

## Setup (Phase 0, systemd)

```bash
# users and groups
sudo useradd -r -s /usr/sbin/nologin lncollect
sudo useradd -r -s /usr/sbin/nologin lnexec
sudo useradd -r -s /usr/sbin/nologin lnagent
sudo groupadd lnopsdb   && sudo usermod -aG lnopsdb lncollect && sudo usermod -aG lnopsdb lnexec
sudo groupadd lnopsq    && sudo usermod -aG lnopsq lnagent    && sudo usermod -aG lnopsq lnexec && sudo usermod -aG lnopsq lncollect

sudo mkdir -p /opt/lnops/{bin,config,control,data,collector,executor/macaroons,approvals/{pending,done}} \
              /opt/lnops/agent/{proposals/done,state/{runs,flags,alerts},kb/{peers,experiments,reports/weekly}}

# ops.db: writable by collector+executor, readable (only) by the agent
sudo chown root:lnopsdb /opt/lnops/data && sudo chmod 2770 /opt/lnops/data
sudo setfacl -m u:lnagent:rx /opt/lnops/data && sudo setfacl -d -m u:lnagent:r /opt/lnops/data

# agent queue/state/kb: shared between agent, executor and collector
sudo chown -R lnagent:lnopsq /opt/lnops/agent && sudo chmod -R 2770 /opt/lnops/agent

# approvals and HALT: executor only (the human uses sudo -u lnexec)
sudo chown -R lnexec:lnexec /opt/lnops/approvals /opt/lnops/control /opt/lnops/executor
sudo chmod 0700 /opt/lnops/executor/macaroons

# config: root-owned, world-unwritable
sudo cp lightning-mcp-server/deploy/guardrails.example.yaml /opt/lnops/config/guardrails.yaml
sudo chown root:root /opt/lnops/config /opt/lnops/config/guardrails.yaml && sudo chmod 0644 /opt/lnops/config/guardrails.yaml

# macaroons
sudo install -o lncollect -m 0400 ~/.lnd/data/chain/bitcoin/mainnet/readonly.macaroon /opt/lnops/collector/
sudo install -o lnagent   -m 0400 ~/.lnd/data/chain/bitcoin/mainnet/readonly.macaroon /opt/lnops/agent/
lncli bakemacaroon --save_to /tmp/policy.macaroon \
  uri:/lnrpc.Lightning/GetInfo uri:/lnrpc.Lightning/GetChanInfo uri:/lnrpc.Lightning/UpdateChannelPolicy
sudo install -o lnexec -m 0400 /tmp/policy.macaroon /opt/lnops/executor/macaroons/ && rm /tmp/policy.macaroon
# tls.cert copies (0444) for each user: /opt/lnops/{collector,executor,agent}/tls.cert

# build and initialise
cd lightning-mcp-server && go build -o /opt/lnops/bin/lightning-mcp-server .
sudo -u lncollect /opt/lnops/bin/lightning-mcp-server collect --init-db
sudo -u lncollect /opt/lnops/bin/lightning-mcp-server collect --once=all \
  --lnd-tlscert=/opt/lnops/collector/tls.cert --lnd-macaroon=/opt/lnops/collector/readonly.macaroon
sudo cp deploy/kb/playbook.md /opt/lnops/agent/kb/ && sudo cp deploy/kb/experiments/TEMPLATE.md /opt/lnops/agent/kb/experiments/
sudo cp deploy/agent/AGENT.md /opt/lnops/agent/AGENT.md

# services
sudo cp deploy/systemd/* /etc/systemd/system/ && sudo systemctl daemon-reload
sudo systemctl enable --now lnops-collect.service lnops-execute.timer
# agent timers once the runner is chosen:
# sudo systemctl enable --now lnops-agent-daily.timer lnops-agent-weekly.timer
```

Human operations:

```bash
sudo -u lnexec lightning-mcp-server execute list                 # approvals waiting
sudo -u lnexec lightning-mcp-server execute approve 20261216-opn-0003
sudo -u lnexec lightning-mcp-server execute reject 20261216-lpo-0004 "too expensive this week"
sudo -u lnexec touch /opt/lnops/control/HALT                     # stop all automatic execution
sudo -u lncollect touch /opt/lnops/control/MAINTENANCE           # planned downtime (needs group write or sudo)
```

## Liquidity, channels, experiments, A/B and notifications

| Feature | How it works |
|---|---|
| Failed HTLCs | `collect` subscribes to lnd's HTLC event stream (readonly macaroon) and stores link failures with their `FailureDetail` (`INSUFFICIENT_BALANCE`, ...) in `failed_htlcs`. An `UNKNOWN_NEXT_PEER` failure to a channel that is not ours gets a `mark` (`closed_channel` or `probe_suspected`) and is left out of the views, candidates and the diary. |
| Actual liquidity costs | `liquidity_costs` is the budget's source of truth: circular rebalances are reconciled from lnd payments to ourselves (`collect`, job `payments`), Loop swaps from loopd `ListSwaps` (`execute quotes`), opens from the funding tx fee. Executor estimates are replaced by actual values. |
| Rebalance candidates | Local ≤ 20 % for ≥ 7 days, watch/danger, and the channel earns (30 d outflow or insufficient-balance failures). Source = a channel ≥ 60 % local. lnd is asked for the cheapest circular route from each source (`QueryRoutes`, halving the amount when there is none); the source with the lowest quote + own fee wins. Fee ceiling = quote × `rebalance_quote_factor` (2), never above target fee ppm × `rebalance_fee_factor` (0.8); the amount is shrunk to fit the budget and the 24 h cap. No quote, no candidate. |
| Rebalance execution | `execute` pays an invoice of its own with lnd's `SendPaymentV2` (outgoing channel, last hop, fee limit, self-payment). Absolute limits, checked again on approval with live data: fee ceiling, amount, 24 h spend, budget, source keeps ≥ 50 % and target stays ≤ 50 %, both channels active / enabled / not critical. Guide limits (colour on Telegram): cost rate = (quote + source fee) ÷ target fee (`rebalance_cost_guide_pct`), days of stock after the refill (`rebalance_stock_guide_days`). The worst case is reserved in `liquidity_costs` before paying and replaced by the actual cost; a payment without a result after 5 min stays reserved until `collect` sees one. Predictions must be about sales (`fwd_out_sat`, `fee_earned_sat`). Needs `rebalance.macaroon` (`deploy/docker/rebalance.perms`). |
| Probes | With `limits.probe_enabled: true`, `execute run` sends one every 6 h (at most `probe_daily_max` in 24 h; by hand, without the interval: `execute probe`): a payment to ourselves with a random payment hash, in one part, from the source a rebalance would use into the channel with the least local balance (< 50 %). No invoice is created and no preimage exists, and `LookupInvoice` must answer "not found" before anything is sent, so it cannot settle. `INCORRECT_PAYMENT_DETAILS` from our own node = the route works. Runs in dry-run too, not on HALT / MAINTENANCE; uses no budget and notifies nobody. Results are in `probes`; a 7-day summary is shown on rebalance approvals and candidates (`route_tests_7d`) and is used for no limit. An HTLC that a peer holds stays locked until it returns; no other probe is sent meanwhile. Needs `LookupInvoice` in `rebalance.macaroon`: with one made before, delete it, run `deploy/docker/setup-host.sh` and `deploy/node/install.sh`. |
| Loop candidates | Loop Out for local ≥ 80 % channels with inbound flow; Loop In (last hop = that peer) for local ≤ 20 % when no rebalance source exists. Costs from the newest quotes (`execute quotes`, every 6 h), stored as the worst case the executor enforces: swap fee + 3 × miner fee + routing caps. The executor re-quotes before each swap and refuses if the worst case exceeds `max_cost_sat`. |
| Close candidates | Danger channels idle ≥ `close_idle_days` (or peer uptime < 80 % and idle ≥ 30 d), never top-20 % channels. Cooperative only. |
| Open candidates | Only when no channel is danger/critical, budget remains and on-chain fees ≤ `open_max_sat_per_vb`. Demand-driven: ≥ 5 insufficient-balance failures in 30 d on a reliable peer with payback ≤ `open_max_payback_days`. Up to 2 exploratory candidates from the daily graph summary (top nodes by capacity, ≥ 50 channels). |
| Approval | Rebalance / Loop / open / close go to `approvals/pending`; static limits are checked before queueing and again at approval time with fresh data. |
| Experiments | `experiment_start` (weekly, one variable, healthy non-top-20 % channel, ≤ 2 running) is applied automatically and recorded with the baseline policy; the collector flags the stop condition when the channel falls to danger/critical and marks experiments `ended` after their end date; `experiment_stop` reverts to the baseline (exempt from step limits, not from absolute bounds) and records the conclusion. Start/stop are notified. |
| A/B (§7.3) | `execute ab-assign` pairs channels by capacity and 30 d volume (excluding danger/critical, experiments and top-20 %) and splits each pair A/B. `execute ab-sync` sets LNDg `auto_fees` on for A and off for everything else (`LNDG_URL`, `LNDG_USER`, `LNDG_PASSWORD_FILE`). Group A gets no candidates and the executor rejects any change to it. Compare with view `v_ab_compare`. Enable `AF-Enabled` in LNDg once. |
| Challenge slot | Only while guardrails.yaml has `dry_run: true`: the scheduled weekly todo asks for one bold proposal (`"challenge": true`) with two predictions, `prediction` and `prediction_if_nothing`. One of them is graded, outside the scorecard. Same limits and approval; once dry-run ends the item disappears and waiting ones are dropped. |
| Chat runs | `ops_get_briefing(job, chat=true)`: not handed over to the next scheduled run, shown as a chat in the diary. |
| Owner's diary | `ops_end_run` takes `diary_ja` (Japanese text by the agent); the server adds a facts section from ops.db and renders `state/diary/<date>.md` and `index.md`. One entry per run_id. No `ops_*` tool and no briefing reads it back. `/diary` shows it on Telegram on request. |
| Notifications | `notify watch` (as `lnexec`) sends new files from `state/alerts` (collector) and `state/flags` (agent and executor: approvals needed, executions, failures, HALT). Telegram commands are opt-in and accepted only from the configured chat. `lnops-alert.path` starts the agent's alert job when an alert file appears. |

### Credentials for the executor

```bash
# lnd: one macaroon for policy changes and approved channel operations
lncli bakemacaroon --save_to /tmp/executor.macaroon \
  uri:/lnrpc.Lightning/GetInfo uri:/lnrpc.Lightning/GetChanInfo uri:/lnrpc.Lightning/UpdateChannelPolicy \
  uri:/lnrpc.Lightning/ListPeers uri:/lnrpc.Lightning/GetNodeInfo uri:/lnrpc.Lightning/ConnectPeer \
  uri:/lnrpc.Lightning/OpenChannelSync uri:/lnrpc.Lightning/CloseChannel uri:/lnrpc.Lightning/GetTransactions
sudo install -o lnexec -m 0400 /tmp/executor.macaroon /opt/lnops/executor/macaroons/ && rm /tmp/executor.macaroon

# loopd has no restricted macaroons: copy loop.macaroon for lnexec only
sudo install -o lnexec -m 0400 ~/.loop/mainnet/loop.macaroon /opt/lnops/executor/macaroons/loop.macaroon
sudo install -o lnexec -m 0444 ~/.loop/mainnet/tls.cert /opt/lnops/executor/loop-tls.cert

# notifications
sudo install -o lnexec -m 0400 lightning-mcp-server/deploy/notify.example.yaml /opt/lnops/executor/notify.yaml  # then edit
sudo -u lnexec lightning-mcp-server notify --config /opt/lnops/executor/notify.yaml test
sudo systemctl enable --now lnops-notify.service lnops-quotes.timer lnops-alert.path
```

## Not implemented / known limits

- Nostr DM notifications (NIP-17 needs NIP-44 encryption and gift wrapping; use Telegram, e-mail or an ntfy webhook for now).
- Exploratory open candidates use a simple capacity ranking, not centrality or route overlap.
- `max_htlc` candidates (EXP-005) are not generated; `max_htlc_update` can still be proposed free-form in the weekly job.
- lnd cannot restrict a macaroon to payments to ourselves: `rebalance.macaroon` can pay anyone. The code only pays invoices it has just created, and sends probes that cannot settle.
- lnd is told the last hop's node, not the channel, so a target whose peer has several channels with us gets no rebalances.
- The Loop worst-case model (3 × miner fee) is stricter than the loop CLI (250 × sweep fee); a swap may be refused during fee spikes. That is intended.
- Not tested against a live node yet: run everything with `dry_run: true` and approvals first.
