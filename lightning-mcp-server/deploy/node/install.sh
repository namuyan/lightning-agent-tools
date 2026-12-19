#!/bin/sh
# Installs the lnd watchdog as systemd --user units. Run as the user that
# runs lnd (the one for which `systemctl --user status lnd` works):
#
#   ./install.sh            install files and units, do not enable
#   ./install.sh --enable   also enable the timer
#
# Safe to run again: watchdog.env is never overwritten.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
LNOPS_DIR=${LNOPS_DIR:-/opt/lnops}
LND_DIR=${LND_DIR:-$HOME/.lnd}
bin="$LNOPS_DIR/node"
units="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"

sudo install -d -o "$(id -u)" -g "$(id -g)" -m 0750 "$bin"
install -m 0755 "$here/lnd-watchdog.sh" "$bin/lnd-watchdog.sh"
install -m 0755 "$here/lnopsctl" "$bin/lnopsctl"
sudo ln -sf "$bin/lnopsctl" /usr/local/bin/lnopsctl
echo "installed /usr/local/bin/lnopsctl -> $bin/lnopsctl"
if [ ! -e "$bin/watchdog.env" ]; then
  sed "s#/home/USER/.lnd#$LND_DIR#" "$here/watchdog.env.example" > "$bin/watchdog.env"
  chmod 0600 "$bin/watchdog.env"
  echo "created  $bin/watchdog.env  (DRY_RUN=1: report only)"
else
  echo "kept     $bin/watchdog.env"
fi

mkdir -p "$units"
for u in lnops-lnd-watchdog.service lnops-lnd-watchdog.timer; do
  sed "s#@BIN@#$bin#g" "$here/$u" > "$units/$u"
  echo "installed $units/$u"
done
systemctl --user daemon-reload

if ! loginctl show-user "$(id -un)" -p Linger 2>/dev/null | grep -q yes; then
  echo "WARNING: lingering is off. User timers stop when you log out: sudo loginctl enable-linger $(id -un)"
fi

if [ "${1:-}" = "--enable" ]; then
  "$bin/lnd-watchdog.sh" status
  systemctl --user enable --now lnops-lnd-watchdog.timer
  echo "enabled. logs: journalctl --user -u lnops-lnd-watchdog.service -f"
else
  echo "next: '$bin/lnd-watchdog.sh status', '$bin/lnd-watchdog.sh test', then './install.sh --enable'"
fi
