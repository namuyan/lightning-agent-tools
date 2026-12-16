# lnops: agent-assisted node operations (fork addition)

This fork adds an operations layer to `lightning-mcp-server`, following
`PROJECT.md` (Japanese planning doc in the claude.ai Project) and the agent
instructions in `lightning-mcp-server/deploy/agent/AGENT.md`.

Goal: keep channels from being closed by peers, keep liquidity costs roughly
equal to routing income over 90 days, and learn from small experiments, with
an LLM agent that can **only read and propose**.

## One binary, three modes

| Mode | OS user | Credentials | Does |
|---|---|---|---|
| `serve` | `lnagent` | `readonly.macaroon`, `ops.db` read-only (`mode=ro`) | MCP server for the agent: `ops_*` tools (+ optional `node_*` live checks) |
| `collect` | `lncollect` | `readonly.macaroon`, `ops.db` read-write | Polls lnd, writes `ops.db`, daily health scores + fee candidates, alerts |
| `execute` | `lnexec` | restricted macaroon (`GetInfo`, `GetChanInfo`, `UpdateChannelPolicy`) | Re-validates queued proposals, applies `guardrails.yaml`, executes / queues for approval / rejects, writes the ledger. **No MCP.** |

Running the binary without a subcommand keeps the upstream behaviour (LNC
read-only MCP server).

```
lightning-mcp-server serve   --live=grpc|lnc|none --ops --profile=daily|weekly|alert ...
lightning-mcp-server collect [--once=node|channels|htlcs|policies|closed|forwards|fees|derive|all] [--init-db] ...
lightning-mcp-server execute [flags] run | list | approve <id> | reject <id> <reason...>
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
| `executor/` | Guardrails (YAML), evaluation, queue processing, approvals, HALT, lnd policy updates |
| `opsmode.go` | Subcommand wiring |
| `deploy/` | `guardrails.example.yaml`, systemd units, MCP config example, `AGENT.md`, kb templates |

## Data flow

```
collect ──writes──> ops.db <──reads (ro)── serve <──MCP── agent (Muse)
   │                  ▲                      │
   └─ alerts ─> state/alerts/                └─ writes ─> proposals/*.json, state/runs, state/flags, kb/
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
| Executor | `dry_run: true` by default. Only `fee_update`, `inbound_fee_update`, `max_htlc_update` can be automatic; everything else goes to `approvals/pending`. Approved non-policy actions are recorded but must be executed by hand (no Loop / rebalance / open executor yet). |
| HALT / MAINTENANCE | `/opt/lnops/control/HALT` and `/opt/lnops/control/MAINTENANCE` (PROJECT.md §14 says `config/HALT`; moved to a separate directory so that `lnexec` can create HALT without write access to the directory holding `guardrails.yaml`). |
| Peer kb files | Named by pubkey prefix (`kb/peers/<16 hex>.md`), never by alias (aliases are attacker-controlled). |
| Candidates | Generated once per local day after `--derive-hour` (default 02:00) so ids stay stable for the agent. Valid for that day only. |
| Notifications | Not decided (§12). `collect --alert-cmd=<program>` runs the program with the alert JSON path; agent flags are JSON files in `state/flags/`. |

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

## Setup (Phase 0)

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

## Status / not implemented yet

- Loop quotes (`loop_quotes`) and Loop / rebalance execution (Phase 2).
- Failed-HTLC collection (`failed_htlcs`; needs the router HTLC event stream or LNDg).
- Graph summary and open/close candidates (Phase 3).
- Experiment lifecycle in the executor (`experiment_start/stop` go to approvals; the
  `experiments` table is maintained by hand for now).
- LNDg A/B control group (§7.3).
- Notification channel for approvals (§6.5).
