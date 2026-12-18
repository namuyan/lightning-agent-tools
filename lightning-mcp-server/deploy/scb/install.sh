#!/bin/sh
# Installs the SCB backup on the host. Run as the user that owns ~/.lnd:
#
#   ./install.sh            install files and units, do not enable
#   ./install.sh --enable   also enable the path watcher and daily timer
#
# Safe to run again: scb.env is never overwritten.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
LNOPS_DIR=${LNOPS_DIR:-/opt/lnops}
LND_DIR=${LND_DIR:-$HOME/.lnd}
LND_NETWORK=${LND_NETWORK:-mainnet}
SCB_FILE="$LND_DIR/data/chain/bitcoin/$LND_NETWORK/channel.backup"
user=$(id -un)
bin="$LNOPS_DIR/scb"

sudo install -d -o "$(id -u)" -g "$(id -g)" -m 0750 "$LNOPS_DIR" "$bin"
install -m 0755 "$here/scb-backup.sh" "$bin/scb-backup.sh"
if [ ! -e "$bin/scb.env" ]; then
  sed "s#/home/USER/.lnd#$LND_DIR#; s#^LND_NETWORK=.*#LND_NETWORK=$LND_NETWORK#" \
    "$here/scb.env.example" > "$bin/scb.env"
  chmod 0600 "$bin/scb.env"
  echo "created  $bin/scb.env  <- edit SCB_DEST_DIRS"
else
  echo "kept     $bin/scb.env"
fi

for u in lnops-scb.service lnops-scb.path lnops-scb-check.service lnops-scb-check.timer; do
  sed "s#@USER@#$user#g; s#@BIN@#$bin#g; s#@SCB_FILE@#$SCB_FILE#g" "$here/$u" |
    sudo tee "/etc/systemd/system/$u" >/dev/null
  echo "installed /etc/systemd/system/$u"
done
sudo systemctl daemon-reload

if [ "${1:-}" = "--enable" ]; then
  "$bin/scb-backup.sh" check
  sudo systemctl enable --now lnops-scb.path lnops-scb-check.timer
  echo "enabled. status: systemctl status lnops-scb.path lnops-scb-check.timer"
else
  echo "next: edit $bin/scb.env, run '$bin/scb-backup.sh check', then './install.sh --enable'"
fi
