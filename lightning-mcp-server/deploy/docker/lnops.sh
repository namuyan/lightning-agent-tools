#!/bin/sh
# lnops <serve|collect|execute|notify> [flags] [command...]
#
# Thin wrapper around lightning-mcp-server. lnd credentials come from the
# environment (LND_GRPC_HOST, LND_TLS_CERT, LND_MACAROON), which the binary
# reads itself. For execute and notify this adds the Loop flags when the
# Loop files are mounted, and --dry-run when LNOPS_FORCE_DRY_RUN=1, so that
# `docker compose exec execute lnops execute approve <id>` needs no flags.
set -eu

if [ $# -eq 0 ]; then
  echo "usage: lnops <serve|collect|execute|notify> [flags] [command...]" >&2
  exit 2
fi

mode=$1
shift

case "$mode" in
  execute|notify)
    extra=""
    if [ -n "${LOOP_REST_URL:-}" ]; then
      extra="$extra --loop-url=$LOOP_REST_URL"
    fi
    if [ -r "${LOOP_TLS_CERT:-/nonexistent}" ] && [ -r "${LOOP_MACAROON:-/nonexistent}" ]; then
      extra="$extra --loop-tlscert=$LOOP_TLS_CERT --loop-macaroon=$LOOP_MACAROON"
    fi
    if [ "${LNOPS_FORCE_DRY_RUN:-0}" = "1" ]; then
      extra="$extra --dry-run"
    fi
    # Paths contain no spaces; word splitting of $extra is intended.
    # shellcheck disable=SC2086
    exec lightning-mcp-server "$mode" $extra "$@"
    ;;
  *)
    exec lightning-mcp-server "$mode" "$@"
    ;;
esac
