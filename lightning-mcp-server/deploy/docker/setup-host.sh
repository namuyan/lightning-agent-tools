#!/bin/sh
# Prepares /opt/lnops on the host for the Docker stack.
# Run as the main user (the one that runs lncli), from deploy/docker:
#
#   ./setup-host.sh
#
# Safe to run again: existing config, kb and credentials are kept.
# Environment overrides: LNOPS_DIR, LND_DIR, LND_NETWORK, LOOP_DIR.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
deploy=$(dirname "$here")

LNOPS_DIR=${LNOPS_DIR:-/opt/lnops}
LND_DIR=${LND_DIR:-$HOME/.lnd}
LND_NETWORK=${LND_NETWORK:-mainnet}
LOOP_DIR=${LOOP_DIR:-$HOME/.loop}
macdir="$LND_DIR/data/chain/bitcoin/$LND_NETWORK"

say() { printf '%s\n' "$*"; }

# 1. Base directory owned by this user.
if [ ! -d "$LNOPS_DIR" ]; then
  sudo install -d -o "$(id -u)" -g "$(id -g)" -m 0750 "$LNOPS_DIR"
fi

umask 077
mkdir -p \
  "$LNOPS_DIR/data" \
  "$LNOPS_DIR/config" \
  "$LNOPS_DIR/control" \
  "$LNOPS_DIR/approvals/pending" "$LNOPS_DIR/approvals/done" \
  "$LNOPS_DIR/notify" \
  "$LNOPS_DIR/agent/proposals/done" \
  "$LNOPS_DIR/agent/state/runs" "$LNOPS_DIR/agent/state/flags" "$LNOPS_DIR/agent/state/alerts" \
  "$LNOPS_DIR/agent/kb/peers" "$LNOPS_DIR/agent/kb/experiments" "$LNOPS_DIR/agent/kb/reports/weekly" \
  "$LNOPS_DIR/secrets/readonly" "$LNOPS_DIR/secrets/executor" "$LNOPS_DIR/secrets/loop"

copy_once() { # src dst
  if [ ! -e "$2" ]; then cp "$1" "$2" && say "created  $2"; else say "kept     $2"; fi
}

# 2. Config, agent instructions and kb templates.
copy_once "$deploy/guardrails.example.yaml" "$LNOPS_DIR/config/guardrails.yaml"
copy_once "$deploy/notify.example.yaml"     "$LNOPS_DIR/notify/notify.yaml"
copy_once "$deploy/agent/AGENT.md"          "$LNOPS_DIR/agent/AGENT.md"
copy_once "$deploy/kb/playbook.md"          "$LNOPS_DIR/agent/kb/playbook.md"
copy_once "$deploy/kb/experiments/TEMPLATE.md" "$LNOPS_DIR/agent/kb/experiments/TEMPLATE.md"

# 3. lnd credentials.
copy_once "$LND_DIR/tls.cert"           "$LNOPS_DIR/secrets/readonly/tls.cert"
copy_once "$macdir/readonly.macaroon"   "$LNOPS_DIR/secrets/readonly/readonly.macaroon"
copy_once "$LND_DIR/tls.cert"           "$LNOPS_DIR/secrets/executor/tls.cert"

exec_mac="$LNOPS_DIR/secrets/executor/executor.macaroon"
if [ -e "$exec_mac" ]; then
  say "kept     $exec_mac"
elif command -v lncli >/dev/null 2>&1; then
  lncli --network="$LND_NETWORK" bakemacaroon --save_to "$exec_mac" \
    uri:/lnrpc.Lightning/GetInfo uri:/lnrpc.Lightning/GetChanInfo \
    uri:/lnrpc.Lightning/UpdateChannelPolicy uri:/lnrpc.Lightning/ListPeers \
    uri:/lnrpc.Lightning/GetNodeInfo uri:/lnrpc.Lightning/ConnectPeer \
    uri:/lnrpc.Lightning/OpenChannelSync uri:/lnrpc.Lightning/CloseChannel \
    uri:/lnrpc.Lightning/GetTransactions
  say "created  $exec_mac (restricted)"
else
  say "MISSING  $exec_mac: lncli not found; bake it as in docs/lnops.md"
fi

# 4. Loop credentials (optional; Loop features stay off without them).
if [ -e "$LOOP_DIR/$LND_NETWORK/loop.macaroon" ]; then
  copy_once "$LOOP_DIR/$LND_NETWORK/tls.cert"      "$LNOPS_DIR/secrets/loop/tls.cert"
  copy_once "$LOOP_DIR/$LND_NETWORK/loop.macaroon" "$LNOPS_DIR/secrets/loop/loop.macaroon"
else
  say "skipped  Loop credentials (not found in $LOOP_DIR/$LND_NETWORK)"
fi

# 5. Permissions: only this user can read credentials and notify secrets.
chmod 0700 "$LNOPS_DIR/secrets" "$LNOPS_DIR/secrets"/* "$LNOPS_DIR/notify"
find "$LNOPS_DIR/secrets" "$LNOPS_DIR/notify" -type f -exec chmod 0600 {} +

say ""
say "Next:"
say "  1. edit $LNOPS_DIR/notify/notify.yaml (Telegram token and chat id)"
say "  2. cp .env.example .env   (set LNOPS_UID=$(id -u) LNOPS_GID=$(id -g))"
say "  3. docker compose build && docker compose run --rm collect lnops collect --init-db"
