#!/bin/sh
# lnops Loop DB backup: copies loopd's database (the data needed to finish or
# refund a swap in flight) to another disk, with generations.
#
#   loop-backup.sh run     back up if the swap list or the DB changed, or if the
#                          last backup is older than a day
#                          (run by lnops-loop-backup.timer every 10 minutes)
#   loop-backup.sh now     back up now, unconditionally
#   loop-backup.sh status  print the DB, destination and last backup
#
# Config: /opt/lnops/node/loop-backup.env (see loop-backup.env.example).
# The DB is not encrypted (unlike the SCB), so it is NOT sent to Telegram.
# Errors go to Telegram; the daily "creds OK" message reports the backup age.
set -eu
umask 077

CONF=${LNOPS_LOOP_BACKUP_CONF:-/opt/lnops/node/loop-backup.env}
# shellcheck disable=SC1090
[ -r "$CONF" ] && . "$CONF"

LOOP_DIR=${LOOP_DIR:-$HOME/.loop}
LND_NETWORK=${LND_NETWORK:-mainnet}
LOOP_DB=${LOOP_DB:-}                         # empty = detect in $LOOP_DIR/$LND_NETWORK
LOOP_RPC=${LOOP_RPC:-localhost:11010}
LOOP_CLI=${LOOP_CLI:-loop}
LOOP_BACKUP_DIRS=${LOOP_BACKUP_DIRS:-/srv/data/backups/loopd}   # colon-separated
LOOP_BACKUP_KEEP=${LOOP_BACKUP_KEEP:-30}
LOOP_BACKUP_REQUIRE_MOUNT=${LOOP_BACKUP_REQUIRE_MOUNT:-1}
FULL_EVERY_HOURS=${FULL_EVERY_HOURS:-24}
STATE_DIR=${STATE_DIR:-${XDG_STATE_HOME:-$HOME/.local/state}/lnops-loop-backup}
NOTIFY_YAML=${NOTIFY_YAML:-/opt/lnops/notify/notify.yaml}
LOOP_BACKUP_TELEGRAM=${LOOP_BACKUP_TELEGRAM:-1}   # error messages only
TG_API=${TG_API:-https://api.telegram.org}
REMIND_MINUTES=${REMIND_MINUTES:-360}
HOST=$(hostname)

loopnet="$LOOP_DIR/$LND_NETWORK"
mkdir -p "$STATE_DIR"
now=$(date +%s)

log() { printf '%s %s\n' "$(date '+%F %T')" "$*"; }
yaml_get() { # key
  sed -n "s/^[[:space:]]*$1:[[:space:]]*\"\{0,1\}\([^\"#]*[^\"# ]\)\"\{0,1\}.*/\1/p" "$NOTIFY_YAML" 2>/dev/null | head -n1
}
say() {
  log "notify: $1"
  [ "$LOOP_BACKUP_TELEGRAM" = 1 ] || return 0
  token=$(yaml_get bot_token); chat=$(yaml_get chat_id)
  [ -n "$token" ] && [ -n "$chat" ] || { log "telegram: no bot_token/chat_id"; return 0; }
  printf 'url = "%s/bot%s/sendMessage"\n' "$TG_API" "$token" |
    curl -fsS -m 30 -o /dev/null -K - --form-string "chat_id=$chat" \
      --form-string "text=[loop-backup $HOST] $1" || log "telegram: send failed"
}
fail() { # repeated errors are sent at most every REMIND_MINUTES
  log "ERROR: $*"
  last=$(cat "$STATE_DIR/last_error_sent" 2>/dev/null || echo 0)
  if [ $((now - last)) -ge $((REMIND_MINUTES * 60)) ]; then
    say "Loop DB backup ERROR: $*"; echo "$now" > "$STATE_DIR/last_error_sent"
  fi
  exit 1
}

# detect_db: loopd uses SQLite by default (loop_sqlite.db); older installs
# have a bbolt file (loop.db). Postgres cannot be backed up here.
detect_db() {
  if [ -n "$LOOP_DB" ]; then echo "$LOOP_DB"; return; fi
  for f in "$loopnet/loop_sqlite.db" "$loopnet/loop.db"; do
    [ -s "$f" ] && { echo "$f"; return; }
  done
  echo ""
}
db_kind() { # file -> sqlite | bolt | unknown
  head -c 16 "$1" 2>/dev/null | grep -q '^SQLite format 3' && { echo sqlite; return; }
  # bbolt magic 0xED0CDAED at offset 16 of the meta page (little endian)
  m=$(od -An -tx1 -j16 -N4 "$1" 2>/dev/null | tr -d ' \n')
  [ "$m" = "edda0ced" ] && { echo bolt; return; }
  echo unknown
}

fingerprint() { # changes whenever a swap is added or changes state
  if out=$(timeout 30 "$LOOP_CLI" --rpcserver="$LOOP_RPC" --network="$LND_NETWORK" \
             --loopdir="$LOOP_DIR" listswaps 2>/dev/null); then
    printf 'swaps %s\n' "$(printf '%s' "$out" | sha256sum | cut -d' ' -f1)"
  else
    # loopd down: fall back to the DB files themselves
    printf 'files %s\n' "$(stat -c '%s %Y' "$DB" "$DB-wal" 2>/dev/null | tr '\n' ' ')"
  fi
}

# snapshot DB OUT: consistent copy of a live DB.
snapshot() {
  case $(db_kind "$1") in
    sqlite)
      python3 -I - "$1" "$2" <<'EOF'
import sqlite3, sys
src = sqlite3.connect("file:%s?mode=ro" % sys.argv[1], uri=True, timeout=60)
dst = sqlite3.connect(sys.argv[2])
src.backup(dst)
ok = dst.execute("pragma integrity_check").fetchone()[0]
dst.close(); src.close()
sys.exit(0 if ok == "ok" else 3)
EOF
      ;;
    bolt)
      # bbolt has no online backup from outside loopd. Copy twice and keep
      # the copy only if both reads are identical (no write in between).
      cp "$1" "$2.a" && sleep 2 && cp "$1" "$2" &&
        [ "$(sha256sum < "$2.a")" = "$(sha256sum < "$2")" ]; rc=$?
      rm -f "$2.a"; return $rc ;;
    *) return 4 ;;
  esac
}

backup_now() { # reason
  [ -n "$DB" ] || fail "no loopd DB found in $loopnet (set LOOP_DB in $CONF; Postgres is not supported)"
  kind=$(db_kind "$DB")
  [ "$kind" != unknown ] || fail "unknown DB format: $DB"
  tmp="$STATE_DIR/snapshot.tmp"; rm -f "$tmp"
  snapshot "$DB" "$tmp" || { rm -f "$tmp"; fail "snapshot of $DB failed (integrity check or concurrent write)"; }
  sha=$(sha256sum "$tmp" | cut -d' ' -f1); short=$(printf '%s' "$sha" | cut -c1-8)
  ext=db; [ "$kind" = bolt ] && ext=bolt
  errors=""; copies=0
  old_ifs=$IFS; IFS=:
  for d in $LOOP_BACKUP_DIRS; do
    IFS=$old_ifs
    if [ "$LOOP_BACKUP_REQUIRE_MOUNT" = 1 ]; then
      probe=$d
      while [ ! -e "$probe" ] && [ "$probe" != / ]; do probe=$(dirname "$probe"); done
      if [ "$(stat -c %d "$probe")" = "$(stat -c %d "$LOOP_DIR")" ]; then
        errors="$errors; $d is on the same disk as $LOOP_DIR (not mounted? findmnt -T $d)"; IFS=:; continue
      fi
    fi
    mkdir -p "$d" || { errors="$errors; cannot create $d"; IFS=:; continue; }
    name="loop-$(date +%Y%m%d-%H%M%S)-$short.$ext"
    if cp "$tmp" "$d/$name.tmp" && mv "$d/$name.tmp" "$d/$name" &&
       cp "$tmp" "$d/loop.$ext.latest.tmp" && mv "$d/loop.$ext.latest.tmp" "$d/loop.$ext.latest" &&
       [ "$(sha256sum "$d/$name" | cut -d' ' -f1)" = "$sha" ]; then
      copies=$((copies + 1))
      # shellcheck disable=SC2012
      ls -1t "$d"/loop-*."$ext" 2>/dev/null | tail -n +$((LOOP_BACKUP_KEEP + 1)) | while read -r f; do rm -f "$f"; done
    else
      errors="$errors; copy to $d failed"
    fi
    IFS=:
  done
  IFS=$old_ifs
  rm -f "$tmp"
  [ -z "$errors" ] || fail "${errors#; }"
  echo "$now" > "$STATE_DIR/last_ok"
  rm -f "$STATE_DIR/last_error_sent"
  log "backed up $DB ($kind, $1) to $copies place(s) sha=$short"
}

DB=$(detect_db)
case "${1:-run}" in
  run)
    fp=$(fingerprint)
    last=$(cat "$STATE_DIR/last_ok" 2>/dev/null || echo 0)
    if [ "$fp" != "$(cat "$STATE_DIR/fingerprint" 2>/dev/null || true)" ]; then
      backup_now "changed"; printf '%s\n' "$fp" > "$STATE_DIR/fingerprint"
    elif [ $((now - last)) -ge $((FULL_EVERY_HOURS * 3600)) ]; then
      backup_now "daily"
    fi ;;
  now) backup_now "by hand"; fingerprint > "$STATE_DIR/fingerprint" ;;
  status)
    echo "db:    ${DB:-NOT FOUND} ($( [ -n "$DB" ] && db_kind "$DB" || echo -))"
    echo "dest:  $LOOP_BACKUP_DIRS"
    t=$(cat "$STATE_DIR/last_ok" 2>/dev/null || true)
    if [ -n "$t" ]; then echo "last:  $(date -d "@$t" '+%F %T') ($(( (now - t) / 60 )) min ago)"; else echo "last:  never"; fi
    old_ifs=$IFS; IFS=:
    for d in $LOOP_BACKUP_DIRS; do
      IFS=$old_ifs
      # shellcheck disable=SC2012
      echo "$d: $(ls -1 "$d"/loop-* 2>/dev/null | wc -l) generations"
      IFS=:
    done
    IFS=$old_ifs ;;
  *) echo "usage: $0 run|now|status" >&2; exit 2 ;;
esac
