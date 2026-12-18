#!/bin/sh
# lnops SCB backup: copies lnd's channel.backup to other disks and Telegram.
#
#   scb-backup.sh sync    copy if changed (run by lnops-scb.path on every change)
#   scb-backup.sh check   sync + verify + daily "OK" message (run by lnops-scb-check.timer)
#
# Config: /opt/lnops/scb/scb.env (see scb.env.example). Needs only the
# readonly macaroon; the SCB itself is encrypted by lnd with a seed-derived key.
set -eu
umask 077

CONF=${LNOPS_SCB_CONF:-/opt/lnops/scb/scb.env}
# shellcheck disable=SC1090
[ -r "$CONF" ] && . "$CONF"

LND_DIR=${LND_DIR:-$HOME/.lnd}
LND_NETWORK=${LND_NETWORK:-mainnet}
LNCLI=${LNCLI:-lncli}
SCB_FILE=${SCB_FILE:-$LND_DIR/data/chain/bitcoin/$LND_NETWORK/channel.backup}
MACAROON=${MACAROON:-$LND_DIR/data/chain/bitcoin/$LND_NETWORK/readonly.macaroon}
SCB_DEST_DIRS=${SCB_DEST_DIRS:-}      # colon-separated directories
SCB_KEEP=${SCB_KEEP:-30}
SCB_REQUIRE_MOUNT=${SCB_REQUIRE_MOUNT:-1}   # refuse to write to an unmounted mount point
SCB_TELEGRAM=${SCB_TELEGRAM:-1}
NOTIFY_YAML=${NOTIFY_YAML:-/opt/lnops/notify/notify.yaml}
TG_API=${TG_API:-https://api.telegram.org}
HOST=$(hostname)

log() { printf '%s %s\n' "$(date '+%F %T')" "$*"; }

yaml_get() { # key
  sed -n "s/^[[:space:]]*$1:[[:space:]]*\"\{0,1\}\([^\"#]*[^\"# ]\)\"\{0,1\}.*/\1/p" "$NOTIFY_YAML" 2>/dev/null | head -n1
}

tg() { # method, then curl form args. The token is passed on stdin, not in argv.
  [ "$SCB_TELEGRAM" = 1 ] || return 0
  token=$(yaml_get bot_token); chat=$(yaml_get chat_id)
  if [ -z "$token" ] || [ -z "$chat" ]; then log "telegram: no bot_token/chat_id in $NOTIFY_YAML"; return 1; fi
  method=$1; shift
  printf 'url = "%s/bot%s/%s"\n' "$TG_API" "$token" "$method" |
    curl -fsS -m 60 -o /dev/null -K - --form-string "chat_id=$chat" "$@"
}

say() { tg sendMessage --form-string "text=$1" || log "telegram: message failed"; }

fail() {
  log "ERROR: $*"
  say "SCB backup ERROR on $HOST: $*"
  exit 1
}

lnc() {
  "$LNCLI" --lnddir="$LND_DIR" --network="$LND_NETWORK" \
    --macaroonpath="$MACAROON" --tlscertpath="$LND_DIR/tls.cert" "$@"
}

sha_of() { sha256sum "$1" | cut -d' ' -f1; }

changed=0
copies=0
errors=""

sync_once() {
  [ -s "$SCB_FILE" ] || fail "channel.backup not found or empty: $SCB_FILE"
  [ -n "$SCB_DEST_DIRS" ] || fail "SCB_DEST_DIRS is empty (edit $CONF)"
  lnc verifychanbackup --multi_file "$SCB_FILE" >/dev/null 2>&1 ||
    fail "verifychanbackup rejected $SCB_FILE (not usable as a backup)"
  sha=$(sha_of "$SCB_FILE")
  short=$(printf '%s' "$sha" | cut -c1-8)

  old_ifs=$IFS; IFS=:
  for d in $SCB_DEST_DIRS; do
    IFS=$old_ifs
    if [ "$SCB_REQUIRE_MOUNT" = 1 ]; then
      # The destination (or its nearest existing parent) must be on a different
      # device than the lnd data. An unmounted mount point is an empty directory
      # on the root disk, so it fails this test too.
      probe=$d
      while [ ! -e "$probe" ] && [ "$probe" != / ]; do probe=$(dirname "$probe"); done
      if [ "$(stat -c %d "$probe")" = "$(stat -c %d "$LND_DIR")" ]; then
        errors="$errors; $d is on the same disk as $LND_DIR (not mounted? check: findmnt -T $d)"
        IFS=:; continue
      fi
    fi
    mkdir -p "$d" || { errors="$errors; cannot create $d"; IFS=:; continue; }
    latest="$d/channel.backup.latest"
    if [ -f "$latest" ] && [ "$(sha_of "$latest")" = "$sha" ]; then
      copies=$((copies + 1)); IFS=:; continue
    fi
    name="channel-$(date +%Y%m%d-%H%M%S)-$short.backup"
    if cp "$SCB_FILE" "$d/$name.tmp" && mv "$d/$name.tmp" "$d/$name" &&
       cp "$SCB_FILE" "$latest.tmp" && mv "$latest.tmp" "$latest" &&
       [ "$(sha_of "$d/$name")" = "$sha" ]; then
      log "copied to $d/$name"
      changed=1; copies=$((copies + 1))
      # keep the newest SCB_KEEP generations
      # shellcheck disable=SC2012
      ls -1t "$d"/channel-*.backup 2>/dev/null | tail -n +$((SCB_KEEP + 1)) | while read -r f; do rm -f "$f"; done
    else
      errors="$errors; copy to $d failed"
    fi
    IFS=:
  done
  IFS=$old_ifs

  if [ "$changed" = 1 ] && [ "$SCB_TELEGRAM" = 1 ]; then
    tg sendDocument --form-string "caption=SCB updated on $HOST ($short)" \
      -F "document=@$SCB_FILE;filename=channel-$short.backup" ||
      errors="$errors; telegram upload failed"
  fi
  [ -z "$errors" ] || fail "${errors#; }"
}

chan_counts() { # prints "<in backup> <open channels>"
  lnc exportchanbackup --all 2>/dev/null | python3 -c '
import json,sys
d=json.load(sys.stdin)
print(len(d["multi_chan_backup"]["chan_points"]))' || return 1
  lnc listchannels | python3 -c '
import json,sys
print(len(json.load(sys.stdin)["channels"]))'
}

case "${1:-sync}" in
  sync)  sync_once ;;
  check)
    sync_once
    counts=$(chan_counts) || fail "could not read channel counts from lnd"
    in_backup=$(printf '%s\n' "$counts" | sed -n 1p)
    open=$(printf '%s\n' "$counts" | sed -n 2p)
    [ "$in_backup" = "$open" ] ||
      fail "backup covers $in_backup channels but lnd has $open open (copy stale?)"
    log "OK channels=$open copies=$copies sha=$short"
    say "SCB OK on $HOST: $open channels, $copies copies, $short"
    ;;
  *) echo "usage: $0 sync|check" >&2; exit 2 ;;
esac
