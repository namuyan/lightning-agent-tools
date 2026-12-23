#!/bin/sh
# lnops lnd watchdog: detects lnd that stays unsynced (or stops answering)
# and restarts it, with diagnostics first and strict rate limits.
#
#   lnd-watchdog.sh run      one check (run by lnops-lnd-watchdog.timer)
#   lnd-watchdog.sh status   print the current state and exit
#   lnd-watchdog.sh test     send a Telegram test message
#   lnd-watchdog.sh shutdown put the automatic MAINTENANCE marker in place
#                            (run by lnops-maintenance.service when the host
#                            goes down; "run" removes it once lnd is synced)
#
# Config: /opt/lnops/node/watchdog.env (see watchdog.env.example).
# Uses only the readonly macaroon. Restarts lnd as a systemd --user unit.
set -eu
umask 077

CONF=${LNOPS_WATCHDOG_CONF:-/opt/lnops/node/watchdog.env}
# shellcheck disable=SC1090
[ -r "$CONF" ] && . "$CONF"

LND_DIR=${LND_DIR:-$HOME/.lnd}
LND_NETWORK=${LND_NETWORK:-mainnet}
LND_UNIT=${LND_UNIT:-lnd.service}
LNCLI=${LNCLI:-lncli}
BITCOIN_CLI=${BITCOIN_CLI:-bitcoin-cli}
MACAROON=${MACAROON:-$LND_DIR/data/chain/bitcoin/$LND_NETWORK/readonly.macaroon}
LND_CONF=${LND_CONF:-$LND_DIR/lnd.conf}

UNSYNCED_MINUTES=${UNSYNCED_MINUTES:-15}       # unsynced (and not catching up) this long -> restart
NORESPONSE_MINUTES=${NORESPONSE_MINUTES:-10}   # unit active but getinfo failing this long -> restart
RESTART_INTERVAL_MINUTES=${RESTART_INTERVAL_MINUTES:-60}
MAX_RESTARTS_PER_DAY=${MAX_RESTARTS_PER_DAY:-3}
REMIND_MINUTES=${REMIND_MINUTES:-60}           # repeat a "needs a human" message at most this often
DRY_RUN=${DRY_RUN:-0}                          # 1 = never restart, only report
MAINTENANCE_FILE=${MAINTENANCE_FILE:-/opt/lnops/control/MAINTENANCE}
AUTO_MAINT_MINUTES=${AUTO_MAINT_MINUTES:-30}   # after a reboot, wait this long for lnd before giving up the marker
STATE_DIR=${STATE_DIR:-${XDG_STATE_HOME:-$HOME/.local/state}/lnops-watchdog}
NOTIFY_YAML=${NOTIFY_YAML:-/opt/lnops/notify/notify.yaml}
WATCHDOG_TELEGRAM=${WATCHDOG_TELEGRAM:-1}
TG_API=${TG_API:-https://api.telegram.org}
HOST=$(hostname)

mkdir -p "$STATE_DIR"
now=$(date +%s)

log() { printf '%s %s\n' "$(date '+%F %T')" "$*"; }

# ---------------------------------------------------------------- state
st_get() { cat "$STATE_DIR/$1" 2>/dev/null || true; }
st_set() { printf '%s\n' "$2" > "$STATE_DIR/$1"; }
st_del() { rm -f "$STATE_DIR/$1"; }

# ---------------------------------------------------------------- telegram
yaml_get() { # key
  sed -n "s/^[[:space:]]*$1:[[:space:]]*\"\{0,1\}\([^\"#]*[^\"# ]\)\"\{0,1\}.*/\1/p" "$NOTIFY_YAML" 2>/dev/null | head -n1
}
say() {
  log "notify: $1"
  [ "$WATCHDOG_TELEGRAM" = 1 ] || return 0
  token=$(yaml_get bot_token); chat=$(yaml_get chat_id)
  if [ -z "$token" ] || [ -z "$chat" ]; then log "telegram: no bot_token/chat_id in $NOTIFY_YAML"; return 0; fi
  printf 'url = "%s/bot%s/sendMessage"\n' "$TG_API" "$token" |
    curl -fsS -m 30 -o /dev/null -K - --form-string "chat_id=$chat" \
      --form-string "text=[watchdog $HOST] $1" || log "telegram: send failed"
}
# say_once KEY MESSAGE: at most once per REMIND_MINUTES for the same key.
say_once() {
  last=$(st_get "said_$1")
  if [ -z "$last" ] || [ $((now - last)) -ge $((REMIND_MINUTES * 60)) ]; then
    say "$2"; st_set "said_$1" "$now"
  fi
}

# ---------------------------------------------------------------- probes
lnc() {
  timeout 30 "$LNCLI" --lnddir="$LND_DIR" --network="$LND_NETWORK" \
    --macaroonpath="$MACAROON" --tlscertpath="$LND_DIR/tls.cert" "$@"
}
json_val() { # key, reads pretty JSON on stdin
  sed -n "s/^[[:space:]]*\"$1\":[[:space:]]*\"\{0,1\}\([^\",]*\)\"\{0,1\},\{0,1\}[[:space:]]*$/\1/p" | head -n1
}
unit_state() { systemctl --user is-active "$LND_UNIT" 2>/dev/null || true; }
auto_unlock_configured() {
  # Set AUTO_UNLOCK_CHECK=0 only if lnd is unlocked some other way at start.
  [ "${AUTO_UNLOCK_CHECK:-1}" = 0 ] && return 0
  grep -Eq '^[[:space:]]*wallet-unlock-password-file[[:space:]]*=' "$LND_CONF" 2>/dev/null
}

collect_diag() { # reason -> path
  f="$STATE_DIR/diag-$(date +%Y%m%d-%H%M%S).txt"
  {
    echo "reason: $1"; date -u; timedatectl 2>/dev/null || true
    echo "--- unit"; systemctl --user status "$LND_UNIT" --no-pager 2>&1 | head -n 20
    echo "--- getinfo"; lnc getinfo 2>&1 || true
    echo "--- bitcoind"; timeout 30 "$BITCOIN_CLI" getblockchaininfo 2>&1 || true
    echo "--- best header"; timeout 30 "$BITCOIN_CLI" getblockheader "$(timeout 30 "$BITCOIN_CLI" getbestblockhash 2>/dev/null)" 2>&1 || true
    echo "--- connections"; timeout 30 "$BITCOIN_CLI" getconnectioncount 2>&1 || true
    echo "--- zmq settings (no passwords)"; grep -iE "zmq" "$LND_CONF" "$HOME/.bitcoin/bitcoin.conf" 2>/dev/null || true
    echo "--- lnd journal"; journalctl --user -u "$LND_UNIT" --since "1 hour ago" --no-pager 2>&1 | tail -n 120
  } > "$f" 2>&1
  # keep the newest 20
  # shellcheck disable=SC2012
  ls -1t "$STATE_DIR"/diag-*.txt 2>/dev/null | tail -n +21 | while read -r old; do rm -f "$old"; done
  echo "$f"
}

# restart_lnd REASON: diagnostics, rate limits, auto-unlock check, restart.
restart_lnd() {
  reason=$1
  if ! auto_unlock_configured; then
    say_once no_unlock "lnd needs a restart ($reason), but wallet-unlock-password-file is not set in $LND_CONF. A restart would leave the wallet locked, so I am NOT restarting. Please check by hand."
    return 0
  fi
  last=$(st_get last_restart)
  if [ -n "$last" ] && [ $((now - last)) -lt $((RESTART_INTERVAL_MINUTES * 60)) ]; then
    say_once interval "lnd still needs attention ($reason), but it was restarted $(( (now - last) / 60 )) min ago. Not restarting again yet. Please check by hand."
    return 0
  fi
  day=$(date +%F); count=0
  [ "$(st_get restart_day)" = "$day" ] && count=$(st_get restart_count)
  if [ "${count:-0}" -ge "$MAX_RESTARTS_PER_DAY" ]; then
    say_once daily "lnd needs a restart ($reason), but it was already restarted $count times today. Stopping automatic restarts until tomorrow. Please check by hand."
    return 0
  fi
  diag=$(collect_diag "$reason")
  if [ "$DRY_RUN" = 1 ]; then
    say_once dry "DRY_RUN: would restart lnd now ($reason). Diagnostics: $diag"
    return 0
  fi
  log "restarting $LND_UNIT: $reason (diag: $diag)"
  if systemctl --user restart "$LND_UNIT"; then
    st_set last_restart "$now"; st_set restart_day "$day"; st_set restart_count $((${count:-0} + 1))
    st_set pending_recovery "$reason"
    st_del unsynced_since; st_del noresp_since; st_del last_height
    say "restarted lnd ($reason). Diagnostics saved to $diag. I will report when it is synced again."
  else
    say "FAILED to restart lnd ($reason). Diagnostics: $diag"
  fi
}

# ---------------------------------------------------------------- maintenance
# The first line of the marker says who put it there. Only "auto-shutdown"
# markers are ever removed here; one set by a human stays until he removes it.
AUTO_MARK="auto-shutdown"
marker_is_auto() { case "$(head -n1 "$MAINTENANCE_FILE" 2>/dev/null)" in "$AUTO_MARK"*) return 0 ;; esac; return 1; }

shutdown_marker() {
  if [ -e "$MAINTENANCE_FILE" ]; then
    case "$(head -n1 "$MAINTENANCE_FILE" 2>/dev/null)" in
      "$AUTO_MARK"*|"creds-sync renew"*) ;;   # ours, or a renewal cut off by this shutdown: take over
      *) log "MAINTENANCE was set by hand, leaving it alone"; return 0 ;;
    esac
  fi
  st_del auto_maint_seen
  printf '%s %s\n' "$AUTO_MARK" "$(date '+%F %T')" > "$MAINTENANCE_FILE"
  log "MAINTENANCE on (automatic, host or user services are stopping)"
}

# auto_maintenance: returns 0 while the automatic marker must stay, 1 when it
# was removed and the normal check should go on.
auto_maintenance() {
  seen=$(st_get auto_maint_seen)
  [ -n "$seen" ] || { seen=$now; st_set auto_maint_seen "$now"; }
  mins=$(( (now - seen) / 60 ))
  if out=$(lnc getinfo 2>/dev/null) && [ "$(printf '%s\n' "$out" | json_val synced_to_chain)" = true ]; then
    rm -f "$MAINTENANCE_FILE"; st_del auto_maint_seen
    say "back after a restart: lnd is synced (height $(printf '%s\n' "$out" | json_val block_height), active channels $(printf '%s\n' "$out" | json_val num_active_channels), peers $(printf '%s\n' "$out" | json_val num_peers)). MAINTENANCE off automatically."
    return 1
  fi
  if [ "$mins" -ge "$AUTO_MAINT_MINUTES" ]; then
    rm -f "$MAINTENANCE_FILE"; st_del auto_maint_seen
    say "lnd is still NOT ready $mins min after a restart (unit: $(unit_state)). MAINTENANCE off automatically, normal monitoring is on again. Please check: lnopsctl"
    return 1
  fi
  log "automatic maintenance: waiting for lnd to be synced ($mins of $AUTO_MAINT_MINUTES min)"
  return 0
}

# ---------------------------------------------------------------- main
status() {
  echo "state dir: $STATE_DIR"
  for k in unsynced_since noresp_since last_height last_restart restart_day restart_count pending_recovery; do
    printf '  %-16s %s\n' "$k" "$(st_get "$k")"
  done
  echo "unit: $(unit_state)   auto-unlock: $(auto_unlock_configured && echo yes || echo NO)   dry_run: $DRY_RUN"
}

run() {
  if [ -e "$MAINTENANCE_FILE" ]; then
    st_del unsynced_since; st_del noresp_since
    if ! marker_is_auto; then log "maintenance file present, skipping"; return 0; fi
    if auto_maintenance; then return 0; fi
  fi
  us=$(unit_state)
  case "$us" in
    active) ;;
    activating|reloading)
      log "unit is $us, waiting"; return 0 ;;
    *)
      # Not running at all. systemd's Restart= should handle crashes; a
      # stopped unit is usually a human decision, so only report it.
      say_once unit_down "$LND_UNIT is '$us'. Not touching it (stopped on purpose? systemd Restart= handles crashes)."
      return 0 ;;
  esac

  if ! out=$(lnc getinfo 2>&1); then
    if printf '%s' "$out" | grep -qi "locked"; then
      say_once locked "lnd wallet is locked. Unlock it by hand (lncli unlock). Not restarting."
      return 0
    fi
    since=$(st_get noresp_since)
    [ -n "$since" ] || { since=$now; st_set noresp_since "$now"; }
    mins=$(( (now - since) / 60 ))
    log "getinfo failed for $mins min: $(printf '%s' "$out" | head -n1)"
    if [ "$mins" -ge "$NORESPONSE_MINUTES" ]; then
      restart_lnd "no answer from getinfo for $mins min"
    fi
    return 0
  fi
  st_del noresp_since

  synced=$(printf '%s\n' "$out" | json_val synced_to_chain)
  height=$(printf "%s\n" "$out" | json_val block_height); height=${height:-0}

  if [ "$synced" = true ]; then
    if [ -n "$(st_get unsynced_since)" ]; then
      log "synced again at height $height"
    fi
    st_del unsynced_since; st_del last_height
    pending=$(st_get pending_recovery)
    if [ -n "$pending" ]; then
      say "lnd is synced again (height $height) after the restart for: $pending"
      st_del pending_recovery
    fi
    return 0
  fi

  # Unsynced. Is bitcoind itself ready? If not, restarting lnd does not help.
  bci=$(timeout 30 "$BITCOIN_CLI" getblockchaininfo 2>/dev/null || true)
  ibd=$(printf '%s\n' "$bci" | json_val initialblockdownload)
  blocks=$(printf '%s\n' "$bci" | json_val blocks)
  headers=$(printf '%s\n' "$bci" | json_val headers)
  if [ -z "$blocks" ] || [ "$ibd" = true ] || [ "${headers:-0}" -gt $((${blocks:-0} + 1)) ]; then
    say_once btc "lnd is unsynced, but bitcoind is not ready either (blocks=$blocks headers=$headers ibd=$ibd). Not restarting lnd."
    st_del unsynced_since
    return 0
  fi

  # Still catching up (height moved since last check)? Then give it time.
  last_h=$(st_get last_height); st_set last_height "$height"
  since=$(st_get unsynced_since)
  if [ -z "$since" ] || { [ -n "$last_h" ] && [ "$height" != "$last_h" ] && [ "$height" -lt "$blocks" ]; }; then
    st_set unsynced_since "$now"; since=$now
  fi
  mins=$(( (now - since) / 60 ))
  log "unsynced for $mins min (lnd height $height, bitcoind $blocks)"
  if [ "$mins" -ge "$UNSYNCED_MINUTES" ]; then
    restart_lnd "synced_to_chain=false for $mins min (lnd height $height, bitcoind $blocks)"
  fi
}

case "${1:-run}" in
  run) run ;;
  status) status ;;
  shutdown) shutdown_marker ;;
  test) say "test message from lnd-watchdog"; ;;
  *) echo "usage: $0 run|status|test|shutdown" >&2; exit 2 ;;
esac
