#!/bin/sh
# every <seconds> <command...>
# Runs the command now and then every <seconds>, like a systemd timer.
# A failing run is logged and the loop continues. Stops promptly on SIGTERM.
set -u

if [ $# -lt 2 ]; then
  echo "usage: every <seconds> <command...>" >&2
  exit 2
fi

interval=$1
shift

trap 'exit 0' TERM INT

while :; do
  echo "every: $(date '+%Y-%m-%d %H:%M:%S') run: $*" >&2
  "$@" || echo "every: command exited with status $?" >&2
  sleep "$interval" &
  wait $!
done
