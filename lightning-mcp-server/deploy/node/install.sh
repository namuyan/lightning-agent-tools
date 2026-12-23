#!/bin/sh
# Installs the lnd watchdog as systemd --user units. Run as the user that
# runs lnd (the one for which `systemctl --user status lnd` works):
#
#   ./install.sh                install files and units, do not enable
#   ./install.sh --enable       also enable the lnd watchdog timer and the automatic
#                               MAINTENANCE marker at shutdown
#   ./install.sh --enable-creds also enable the credential sync / renewal and
#                               the Loop DB backup
#
# Safe to run again: the *.env files are never overwritten.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
LNOPS_DIR=${LNOPS_DIR:-/opt/lnops}
LND_DIR=${LND_DIR:-$HOME/.lnd}
LOOP_DIR=${LOOP_DIR:-$HOME/.loop}
LND_NETWORK=${LND_NETWORK:-mainnet}
COMPOSE_DIR=$(cd "$here/../docker" && pwd)
bin="$LNOPS_DIR/node"
units="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"

sudo install -d -o "$(id -u)" -g "$(id -g)" -m 0750 "$bin"
install -m 0755 "$here/lnd-watchdog.sh" "$bin/lnd-watchdog.sh"
install -m 0755 "$here/lnopsctl" "$bin/lnopsctl"
install -m 0755 "$here/creds-sync.sh" "$bin/creds-sync.sh"
install -m 0755 "$here/loop-backup.sh" "$bin/loop-backup.sh"
install -m 0644 "$here/../docker/executor.perms" "$bin/executor.perms"
install -m 0644 "$here/../docker/rebalance.perms" "$bin/rebalance.perms"
sudo ln -sf "$bin/lnopsctl" /usr/local/bin/lnopsctl
echo "installed /usr/local/bin/lnopsctl -> $bin/lnopsctl"
env_once() { # name
  if [ ! -e "$bin/$1" ]; then
    sed "s#/home/USER/.lnd#$LND_DIR#; s#/home/USER/.loop#$LOOP_DIR#; s#@COMPOSE_DIR@#$COMPOSE_DIR#" \
      "$here/$1.example" > "$bin/$1"
    chmod 0600 "$bin/$1"
    echo "created  $bin/$1"
  else
    echo "kept     $bin/$1"
  fi
}
env_once watchdog.env      # DRY_RUN=1 at first: report only
env_once creds.env
env_once loop-backup.env

mkdir -p "$units"
for u in lnops-lnd-watchdog.service lnops-lnd-watchdog.timer lnops-maintenance.service \
         lnops-creds.path lnops-creds.service lnops-creds-check.service lnops-creds-check.timer \
         lnops-loop-backup.service lnops-loop-backup.timer; do
  sed "s#@BIN@#$bin#g; s#@LND_DIR@#$LND_DIR#g; s#@LOOP_DIR@#$LOOP_DIR#g; s#@NET@#$LND_NETWORK#g" \
    "$here/$u" > "$units/$u"
  echo "installed $units/$u"
done
systemctl --user daemon-reload

if ! loginctl show-user "$(id -un)" -p Linger 2>/dev/null | grep -q yes; then
  echo "WARNING: lingering is off. User timers stop when you log out: sudo loginctl enable-linger $(id -un)"
fi

case "${1:-}" in
  --enable)
    "$bin/lnd-watchdog.sh" status
    systemctl --user enable --now lnops-lnd-watchdog.timer lnops-maintenance.service
    echo "enabled. logs: journalctl --user -u lnops-lnd-watchdog.service -f" ;;
  --enable-creds)
    "$bin/creds-sync.sh" status
    "$bin/loop-backup.sh" now
    systemctl --user enable --now lnops-creds.path lnops-creds-check.timer lnops-loop-backup.timer
    echo "enabled. logs: lnopsctl logs creds-check / lnopsctl logs loop-backup" ;;
  *)
    echo "next (watchdog): '$bin/lnd-watchdog.sh status', '$bin/lnd-watchdog.sh test', then './install.sh --enable'"
    echo "next (creds):    '$bin/creds-sync.sh status', '$bin/loop-backup.sh status', then './install.sh --enable-creds'" ;;
esac
