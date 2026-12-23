#!/bin/sh
# lnops credential sync: keeps /opt/lnops/secrets in step with lnd and loopd,
# proves daily that the copies the containers use still work, and renews the
# tls certificates of lnd and loopd before they expire. Nothing here needs a
# human on the routine path; failures are reported to Telegram.
#
#   creds-sync.sh sync          copy changed files, re-bake executor.macaroon if
#                               lnd rejects it, restart affected containers
#                               (run by lnops-creds.path on every change)
#   creds-sync.sh check         sync + live test of every credential + expiry
#                               check + automatic renewal + daily OK message
#                               (run by lnops-creds-check.timer)
#   creds-sync.sh renew lnd|loop   renew one certificate now (by hand)
#   creds-sync.sh status        print certificates, expiry and test results
#   creds-sync.sh test          send a Telegram test message
#
# Config: /opt/lnops/node/creds.env (see creds.env.example).
# Runs as the user that owns ~/.lnd and /opt/lnops (systemd --user units).
set -eu
umask 077

CONF=${LNOPS_CREDS_CONF:-/opt/lnops/node/creds.env}
# shellcheck disable=SC1090
[ -r "$CONF" ] && . "$CONF"

LNOPS_DIR=${LNOPS_DIR:-/opt/lnops}
LND_DIR=${LND_DIR:-$HOME/.lnd}
LND_NETWORK=${LND_NETWORK:-mainnet}
LND_UNIT=${LND_UNIT:-lnd.service}
LND_CONF=${LND_CONF:-$LND_DIR/lnd.conf}
LOOP_DIR=${LOOP_DIR:-$HOME/.loop}
LOOP_UNIT=${LOOP_UNIT:-loopd.service}
LOOP_RPC=${LOOP_RPC:-localhost:11010}
LNCLI=${LNCLI:-lncli}
LOOP_CLI=${LOOP_CLI:-loop}
COMPOSE_DIR=${COMPOSE_DIR:-}                 # deploy/docker of the clone (set by install.sh)
# Units restarted after lnd gets a new tls.cert (they read it only at start).
# loopd is always restarted. Add Alby Hub / LNDg here if they use the cert file.
LND_DEPENDENT_UNITS=${LND_DEPENDENT_UNITS:-}
# Docker containers (outside the lnops stack) restarted after lnd renewal, e.g. "lndg".
LND_DEPENDENT_CONTAINERS=${LND_DEPENDENT_CONTAINERS:-}
RENEW_DAYS=${RENEW_DAYS:-21}                 # renew when the cert expires within this many days
AUTO_RENEW=${AUTO_RENEW:-1}                  # 0 = only warn
AUTO_REBAKE=${AUTO_REBAKE:-1}                # 0 = only warn when executor.macaroon is rejected
SYNC_WAIT_MINUTES=${SYNC_WAIT_MINUTES:-20}   # after an lnd restart, wait this long for synced_to_chain
LOOP_BACKUP_MAX_HOURS=${LOOP_BACKUP_MAX_HOURS:-36}
LOOP_BACKUP_STATE=${LOOP_BACKUP_STATE:-${XDG_STATE_HOME:-$HOME/.local/state}/lnops-loop-backup}
MAINTENANCE_FILE=${MAINTENANCE_FILE:-$LNOPS_DIR/control/MAINTENANCE}
STATE_DIR=${STATE_DIR:-${XDG_STATE_HOME:-$HOME/.local/state}/lnops-creds}
NOTIFY_YAML=${NOTIFY_YAML:-$LNOPS_DIR/notify/notify.yaml}
CREDS_TELEGRAM=${CREDS_TELEGRAM:-1}
TG_API=${TG_API:-https://api.telegram.org}
PERMS_FILE=${PERMS_FILE:-$LNOPS_DIR/node/executor.perms}
REBALANCE_PERMS_FILE=${REBALANCE_PERMS_FILE:-$LNOPS_DIR/node/rebalance.perms}
HOST=$(hostname)

macdir="$LND_DIR/data/chain/bitcoin/$LND_NETWORK"
loopnet="$LOOP_DIR/$LND_NETWORK"
S="$LNOPS_DIR/secrets"
mkdir -p "$STATE_DIR" "$STATE_DIR/old"

log() { printf '%s %s\n' "$(date '+%F %T')" "$*"; }

# ---------------------------------------------------------------- telegram
yaml_get() { # key
  sed -n "s/^[[:space:]]*$1:[[:space:]]*\"\{0,1\}\([^\"#]*[^\"# ]\)\"\{0,1\}.*/\1/p" "$NOTIFY_YAML" 2>/dev/null | head -n1
}
say() {
  log "notify: $1"
  [ "$CREDS_TELEGRAM" = 1 ] || return 0
  token=$(yaml_get bot_token); chat=$(yaml_get chat_id)
  if [ -z "$token" ] || [ -z "$chat" ]; then log "telegram: no bot_token/chat_id in $NOTIFY_YAML"; return 0; fi
  printf 'url = "%s/bot%s/sendMessage"\n' "$TG_API" "$token" |
    curl -fsS -m 30 -o /dev/null -K - --form-string "chat_id=$chat" \
      --form-string "text=[creds $HOST] $1" || log "telegram: send failed"
}

# ---------------------------------------------------------------- helpers
sha_of() { sha256sum "$1" 2>/dev/null | cut -d' ' -f1; }

lnc() { # macaroon cert args...
  mac=$1; cert=$2; shift 2
  timeout 30 "$LNCLI" --lnddir="$LND_DIR" --network="$LND_NETWORK" \
    --macaroonpath="$mac" --tlscertpath="$cert" "$@"
}
loopc() { # macaroon cert args...
  mac=$1; cert=$2; shift 2
  timeout 30 "$LOOP_CLI" --rpcserver="$LOOP_RPC" --network="$LND_NETWORK" \
    --macaroonpath="$mac" --tlscertpath="$cert" "$@"
}
loop_present() { [ -e "$loopnet/loop.macaroon" ] && [ -d "$S/loop" ]; }

days_left() { # cert -> whole days until notAfter (negative if expired)
  end=$(openssl x509 -enddate -noout -in "$1" 2>/dev/null | cut -d= -f2) || return 1
  [ -n "$end" ] || return 1
  echo $(( ($(date -d "$end" +%s) - $(date +%s)) / 86400 ))
}

# install_file SRC DST: atomic copy, 0600, the old one kept in $STATE_DIR/old.
install_file() {
  [ -d "$(dirname "$2")" ] || return 0
  if [ -e "$2" ]; then cp -p "$2" "$STATE_DIR/old/$(basename "$(dirname "$2")")-$(basename "$2").$(date +%Y%m%d-%H%M%S)"; fi
  cp "$1" "$2.tmp" && chmod 0600 "$2.tmp" && mv "$2.tmp" "$2"
  # keep the newest 10 old copies
  # shellcheck disable=SC2012
  ls -1t "$STATE_DIR"/old/* 2>/dev/null | tail -n +11 | while read -r f; do rm -f "$f"; done
  log "updated $2"
}

RESTART=""          # compose services to restart at the end
CHANGED=""          # human-readable list for the message
add_restart() { for s in "$@"; do case " $RESTART " in *" $s "*) ;; *) RESTART="$RESTART $s" ;; esac; done; }

# copy_if_changed SRC DST SERVICES...
copy_if_changed() {
  src=$1; dst=$2; shift 2
  [ -s "$src" ] || return 0
  [ -d "$(dirname "$dst")" ] || return 0
  if [ "$(sha_of "$src")" != "$(sha_of "$dst")" ]; then
    install_file "$src" "$dst"
    CHANGED="$CHANGED ${dst#"$S"/}"
    add_restart "$@"
  fi
}

restart_containers() {
  [ -n "$RESTART" ] || return 0
  if [ -z "$COMPOSE_DIR" ] || [ ! -f "$COMPOSE_DIR/compose.yaml" ]; then
    say "credentials changed ($CHANGED) but COMPOSE_DIR is not set in $CONF, so containers were NOT restarted. Run: docker compose restart$RESTART"
    return 0
  fi
  running=$(cd "$COMPOSE_DIR" && docker compose ps --services --status running 2>/dev/null || true)
  todo=""
  for s in $RESTART; do
    if printf '%s\n' "$running" | grep -qx "$s"; then todo="$todo $s"; fi
  done
  [ -n "$todo" ] || return 0
  # shellcheck disable=SC2086
  if (cd "$COMPOSE_DIR" && docker compose restart $todo >/dev/null 2>&1); then
    log "restarted containers:$todo"
  else
    say "credentials changed ($CHANGED) but 'docker compose restart$todo' FAILED. Please check."
  fi
}

# ---------------------------------------------------------------- executor macaroon
executor_ok() {
  [ -s "$S/executor/executor.macaroon" ] || return 1
  lnc "$S/executor/executor.macaroon" "$LND_DIR/tls.cert" getinfo >/dev/null 2>&1
}
lnd_answers() { lnc "$macdir/readonly.macaroon" "$LND_DIR/tls.cert" getinfo >/dev/null 2>&1; }

# rebake <dir> <name> <perms file> <services...>: bake secrets/<dir>/<name> again.
rebake() {
  dir=$1; name=$2; perms=$3; shift 3
  dst="$S/$dir/$name"
  [ -d "$S/$dir" ] || return 0
  if [ ! -s "$perms" ]; then say "$name is rejected by lnd and $perms is missing, so I cannot re-bake it. Please run setup-host.sh."; return 1; fi
  if [ "$AUTO_REBAKE" != 1 ]; then say "$name is rejected by lnd (AUTO_REBAKE=0). Delete it and run setup-host.sh."; return 1; fi
  tmp="$STATE_DIR/$name.new"; rm -f "$tmp"
  # shellcheck disable=SC2046
  if timeout 30 "$LNCLI" --lnddir="$LND_DIR" --network="$LND_NETWORK" bakemacaroon --save_to "$tmp" \
       $(grep -v '^#' "$perms") >/dev/null 2>&1 &&
     lnc "$tmp" "$LND_DIR/tls.cert" getinfo >/dev/null 2>&1; then
    install_file "$tmp" "$dst"; rm -f "$tmp"
    CHANGED="$CHANGED $dir/$name(re-baked)"
    add_restart "$@"
    return 0
  fi
  rm -f "$tmp"
  say "$name is rejected by lnd and re-baking it FAILED. Execution and Telegram approvals will not work. Please check."
  return 1
}
rebalance_ok() { lnc "$S/rebalance/rebalance.macaroon" "$LND_DIR/tls.cert" getinfo >/dev/null 2>&1; }

# ---------------------------------------------------------------- sync
do_sync() {
  RESTART=""; CHANGED=""
  copy_if_changed "$LND_DIR/tls.cert"           "$S/readonly/tls.cert"          collect
  copy_if_changed "$macdir/readonly.macaroon"   "$S/readonly/readonly.macaroon" collect
  copy_if_changed "$LND_DIR/tls.cert"           "$S/executor/tls.cert"          execute notify feepolicy
  if loop_present; then
    copy_if_changed "$loopnet/tls.cert"         "$S/loop/tls.cert"              execute quotes notify
    copy_if_changed "$loopnet/loop.macaroon"    "$S/loop/loop.macaroon"         execute quotes notify
  fi
  # executor.macaroon is baked, not copied: if lnd answers but rejects it,
  # lnd's macaroon root key changed (macaroons.db reset). Bake a new one.
  if [ -s "$S/executor/executor.macaroon" ] && ! executor_ok && lnd_answers; then
    rebake executor executor.macaroon "$PERMS_FILE" execute notify feepolicy || true
  fi
  if [ -s "$S/rebalance/rebalance.macaroon" ] && ! rebalance_ok && lnd_answers; then
    rebake rebalance rebalance.macaroon "$REBALANCE_PERMS_FILE" execute notify || true
  fi
  restart_containers
  if [ -n "$CHANGED" ]; then
    say "updated:$CHANGED. Restarted:${RESTART:- nothing}."
  fi
}

# ---------------------------------------------------------------- live tests
# Each prints "ok" or a short reason. Uses the files the containers use.
test_readonly() {
  lnc "$S/readonly/readonly.macaroon" "$S/readonly/tls.cert" getinfo >/dev/null 2>&1 && echo ok || echo "lnd rejects readonly copy"
}
test_executor() {
  [ -s "$S/executor/executor.macaroon" ] || { echo "missing"; return; }
  lnc "$S/executor/executor.macaroon" "$S/executor/tls.cert" getinfo >/dev/null 2>&1 && echo ok || echo "lnd rejects executor copy"
}
test_rebalance() {
  [ -s "$S/rebalance/rebalance.macaroon" ] || { echo "missing"; return; }
  rebalance_ok && echo ok || echo "lnd rejects rebalance.macaroon"
}
test_loop() {
  loop_present || { echo "not installed"; return; }
  loopc "$S/loop/loop.macaroon" "$S/loop/tls.cert" listswaps >/dev/null 2>&1 && echo ok || echo "loopd rejects loop copy (or loopd down)"
}
loop_backup_age() { # hours since the last good Loop DB backup, or "never"
  t=$(cat "$LOOP_BACKUP_STATE/last_ok" 2>/dev/null || true)
  [ -n "$t" ] || { echo never; return; }
  echo $(( ($(date +%s) - t) / 3600 ))
}

# ---------------------------------------------------------------- renewal
lnd_synced() {
  lnc "$macdir/readonly.macaroon" "$LND_DIR/tls.cert" getinfo 2>/dev/null | grep -q '"synced_to_chain":[[:space:]]*true'
}
wait_for() { # seconds command...
  limit=$1; shift; waited=0
  while [ "$waited" -lt "$limit" ]; do
    if "$@"; then return 0; fi
    sleep 15; waited=$((waited + 15))
  done
  return 1
}
auto_unlock_configured() {
  grep -Eq '^[[:space:]]*wallet-unlock-password-file[[:space:]]*=' "$LND_CONF" 2>/dev/null
}

OWN_MAINT=0
maint_on() {
  if [ -e "$MAINTENANCE_FILE" ]; then return 1; fi
  printf 'creds-sync renew %s\n' "$(date '+%F %T')" > "$MAINTENANCE_FILE"; OWN_MAINT=1
}
maint_off() { if [ "$OWN_MAINT" = 1 ]; then rm -f "$MAINTENANCE_FILE"; OWN_MAINT=0; fi; }

# renew_lnd: move tls.cert/tls.key aside, restart lnd (it generates a new
# pair), wait until it answers and is synced. On failure the old pair (still
# valid) is put back and lnd restarted again.
renew_lnd() {
  why=$1
  if ! auto_unlock_configured; then
    say "lnd tls.cert needs renewal ($why), but wallet-unlock-password-file is not set in $LND_CONF; a restart would leave the wallet locked. NOT renewing. Please renew by hand."
    return 1
  fi
  if [ ! -f "$LND_DIR/tls.key" ]; then say "lnd tls.cert needs renewal ($why), but $LND_DIR/tls.key was not found (custom tlskeypath or encrypted key?). NOT renewing. Please renew by hand."; return 1; fi
  if ! lnd_synced; then say "lnd tls.cert needs renewal ($why), but lnd is not synced right now. Will try again tomorrow."; return 1; fi
  if ! maint_on; then say "lnd tls.cert needs renewal ($why), but $MAINTENANCE_FILE exists (maintenance by hand?). Will try again tomorrow."; return 1; fi
  bak="$STATE_DIR/old/lnd-tls-$(date +%Y%m%d-%H%M%S)"
  mkdir -p "$bak"
  mv "$LND_DIR/tls.cert" "$LND_DIR/tls.key" "$bak/"
  log "lnd: old tls pair moved to $bak, restarting $LND_UNIT"
  systemctl --user restart "$LND_UNIT" || true
  if wait_for 900 test -s "$LND_DIR/tls.cert" && wait_for $((SYNC_WAIT_MINUTES * 60)) lnd_synced; then
    for u in $LOOP_UNIT $LND_DEPENDENT_UNITS; do
      systemctl --user is-enabled "$u" >/dev/null 2>&1 && systemctl --user restart "$u" || true
    done
    for c in $LND_DEPENDENT_CONTAINERS; do
      docker restart "$c" >/dev/null 2>&1 || say "lnd tls.cert renewed, but 'docker restart $c' FAILED. Please restart it by hand."
    done
    do_sync
    maint_off
    say "renewed lnd tls.cert ($why). New expiry in $(days_left "$LND_DIR/tls.cert") days. Restarted lnd,$( for u in $LOOP_UNIT $LND_DEPENDENT_UNITS $LND_DEPENDENT_CONTAINERS; do printf ' %s' "$u"; done). Old pair: $bak"
    return 0
  fi
  # roll back
  log "lnd: renewal failed, restoring old pair"
  rm -f "$LND_DIR/tls.cert" "$LND_DIR/tls.key"
  cp -p "$bak/tls.cert" "$bak/tls.key" "$LND_DIR/"
  systemctl --user restart "$LND_UNIT" || true
  if wait_for $((SYNC_WAIT_MINUTES * 60)) lnd_synced; then
    maint_off
    say "lnd tls.cert renewal FAILED ($why). Restored the old certificate (still valid $(days_left "$LND_DIR/tls.cert") days); lnd is synced. Will try again tomorrow; please look at: journalctl --user -u $LND_UNIT"
  else
    maint_off
    say "lnd tls.cert renewal FAILED and lnd is NOT synced after restoring the old certificate. Please check NOW: journalctl --user -u $LND_UNIT  (old pair: $bak)"
  fi
  return 1
}

loop_answers() { loopc "$loopnet/loop.macaroon" "$loopnet/tls.cert" listswaps >/dev/null 2>&1; }

renew_loop() {
  why=$1
  [ -e "$loopnet/tls.cert" ] || return 0
  if [ ! -f "$loopnet/tls.key" ]; then say "loopd tls.cert needs renewal ($why), but $loopnet/tls.key was not found. NOT renewing."; return 1; fi
  bak="$STATE_DIR/old/loop-tls-$(date +%Y%m%d-%H%M%S)"
  mkdir -p "$bak"
  mv "$loopnet/tls.cert" "$loopnet/tls.key" "$bak/"
  log "loop: old tls pair moved to $bak, restarting $LOOP_UNIT"
  systemctl --user restart "$LOOP_UNIT" || true
  if wait_for 300 test -s "$loopnet/tls.cert" && wait_for 300 loop_answers; then
    do_sync
    say "renewed loopd tls.cert ($why). New expiry in $(days_left "$loopnet/tls.cert") days."
    return 0
  fi
  rm -f "$loopnet/tls.cert" "$loopnet/tls.key"
  cp -p "$bak/tls.cert" "$bak/tls.key" "$loopnet/"
  systemctl --user restart "$LOOP_UNIT" || true
  if wait_for 300 loop_answers; then
    say "loopd tls.cert renewal FAILED ($why). Restored the old certificate; loopd answers. Will try again tomorrow: journalctl --user -u $LOOP_UNIT"
  else
    say "loopd tls.cert renewal FAILED and loopd does NOT answer after restoring the old certificate. Loop is down; please check: journalctl --user -u $LOOP_UNIT"
  fi
  return 1
}

# ---------------------------------------------------------------- check
do_check() {
  do_sync
  problems=""
  lnd_days=$(days_left "$LND_DIR/tls.cert" || echo "?")
  loop_days="-"
  loop_present && loop_days=$(days_left "$loopnet/tls.cert" || echo "?")

  if [ "$lnd_days" != "?" ] && [ "$lnd_days" -le "$RENEW_DAYS" ]; then
    if [ "$AUTO_RENEW" = 1 ]; then renew_lnd "expires in $lnd_days days" || problems="$problems; lnd cert expires in $lnd_days days"
    else problems="$problems; lnd cert expires in $lnd_days days (AUTO_RENEW=0)"; fi
    lnd_days=$(days_left "$LND_DIR/tls.cert" || echo "?")
  fi
  if [ "$loop_days" != "-" ] && [ "$loop_days" != "?" ] && [ "$loop_days" -le "$RENEW_DAYS" ]; then
    if [ "$AUTO_RENEW" = 1 ]; then renew_loop "expires in $loop_days days" || problems="$problems; loop cert expires in $loop_days days"
    else problems="$problems; loop cert expires in $loop_days days (AUTO_RENEW=0)"; fi
    loop_days=$(days_left "$loopnet/tls.cert" || echo "?")
  fi

  r=$(test_readonly); e=$(test_executor); b=$(test_rebalance); l=$(test_loop)
  [ "$r" = ok ] || problems="$problems; readonly: $r"
  case "$e" in ok|missing) ;; *) problems="$problems; executor: $e" ;; esac
  case "$b" in ok|missing) ;; *) problems="$problems; rebalance: $b" ;; esac
  case "$l" in ok|"not installed") ;; *) problems="$problems; loop: $l" ;; esac
  age=$(loop_backup_age)
  if loop_present; then
    if [ "$age" = never ] || [ "$age" -gt "$LOOP_BACKUP_MAX_HOURS" ]; then
      problems="$problems; Loop DB backup is old ($age h). Check: journalctl --user -u lnops-loop-backup.service"
    fi
  fi

  summary="lnd cert ${lnd_days}d, loop cert ${loop_days}d, readonly $r, executor $e, rebalance $b, loop $l, loop DB backup ${age}h ago"
  if [ -n "$problems" ]; then
    say "PROBLEM: ${problems#; }  ($summary)"
    return 1
  fi
  log "OK $summary"
  say "OK: $summary"
}

status() {
  echo "lnd  tls.cert: $(days_left "$LND_DIR/tls.cert" || echo '?') days left  ($LND_DIR/tls.cert)"
  if loop_present; then echo "loop tls.cert: $(days_left "$loopnet/tls.cert" || echo '?') days left  ($loopnet/tls.cert)"; fi
  echo "renew when <= $RENEW_DAYS days, AUTO_RENEW=$AUTO_RENEW, AUTO_REBAKE=$AUTO_REBAKE"
  printf 'auto-unlock: '; auto_unlock_configured && echo yes || echo "NO (lnd renewal will be refused)"
  for p in "$LND_DIR/tls.cert:$S/readonly/tls.cert" "$LND_DIR/tls.cert:$S/executor/tls.cert" \
           "$macdir/readonly.macaroon:$S/readonly/readonly.macaroon" \
           "$loopnet/tls.cert:$S/loop/tls.cert" "$loopnet/loop.macaroon:$S/loop/loop.macaroon"; do
    a=${p%%:*}; b=${p#*:}
    [ -e "$a" ] || continue
    if [ "$(sha_of "$a")" = "$(sha_of "$b")" ]; then echo "same     ${b#"$S"/}"; else echo "DIFFERS  ${b#"$S"/}"; fi
  done
  echo "test readonly: $(test_readonly)"
  echo "test executor: $(test_executor)"
  echo "test rebalance: $(test_rebalance)"
  echo "test loop:     $(test_loop)"
  a=$(loop_backup_age); [ "$a" = never ] && echo "loop DB backup: never" || echo "loop DB backup: $a h ago"
  echo "compose dir: ${COMPOSE_DIR:-NOT SET}"
  echo "dependent units after lnd renewal: $LOOP_UNIT $LND_DEPENDENT_UNITS"
  echo "dependent containers after lnd renewal: ${LND_DEPENDENT_CONTAINERS:-none}"
  for u in $LND_DEPENDENT_UNITS; do
    systemctl --user cat "$u" >/dev/null 2>&1 || echo "  WARNING: $u is not a systemd --user unit"
  done
  for c in $LND_DEPENDENT_CONTAINERS; do
    docker inspect "$c" >/dev/null 2>&1 || echo "  WARNING: container $c not found"
  done
}

# One run at a time (the path unit can fire while a renewal restarts lnd).
exec 9>"$STATE_DIR/lock"
case "${1:-sync}" in
  status) status; exit 0 ;;
  test)   say "test message"; exit 0 ;;
esac
if ! flock -w 1800 9; then log "another run holds the lock"; exit 1; fi
trap 'maint_off' EXIT

case "${1:-sync}" in
  sync)  do_sync ;;
  check) do_check ;;
  renew)
    case "${2:-}" in
      lnd)  renew_lnd "by hand" ;;
      loop) renew_loop "by hand" ;;
      *) echo "usage: $0 renew lnd|loop" >&2; exit 2 ;;
    esac ;;
  *) echo "usage: $0 sync|check|renew lnd|loop|status|test" >&2; exit 2 ;;
esac
