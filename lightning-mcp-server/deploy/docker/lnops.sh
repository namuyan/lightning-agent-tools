#!/bin/sh
# lnops <serve|collect|execute|notify> [flags] [command...]
#
# Thin wrapper around lightning-mcp-server. lnd credentials come from the
# environment (LND_GRPC_HOST, LND_TLS_CERT, LND_MACAROON), which the binary
# reads itself. For execute and notify this adds the Loop flags when the
# Loop files are mounted, --rebalance-macaroon when that file is, --dry-run when LNOPS_FORCE_DRY_RUN=1 and
# --fee-policy-dry-run unless LNOPS_FEEPOLICY_FORCE_DRY_RUN=0, so that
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
    elif [ -n "${LOOP_TLS_CERT:-}${LOOP_MACAROON:-}" ]; then
      # Loop is configured but its files cannot be read: say why instead of
      # silently dropping the flags (the binary would only report that the
      # flags are required).
      for f in "${LOOP_TLS_CERT:-}" "${LOOP_MACAROON:-}"; do
        if [ -z "$f" ]; then
          echo "lnops: warning: LOOP_TLS_CERT and LOOP_MACAROON must both be set" >&2
        elif [ ! -e "$f" ]; then
          echo "lnops: warning: Loop file $f does not exist (is /loop mounted? run creds-sync or setup-host.sh)" >&2
        elif [ ! -r "$f" ]; then
          echo "lnops: warning: Loop file $f is not readable by uid $(id -u) ($(ls -ln "$f" 2>/dev/null | awk '{print "owner " $3 ":" $4 ", mode " $1}'))" >&2
        fi
      done
      echo "lnops: warning: Loop flags not added; Loop commands (quotes, loop proposals) will fail" >&2
    fi
    # Circular rebalances need a macaroon that may pay. Missing: say so once
    # per command; everything else works and rebalances are refused.
    if [ -n "${LNOPS_REBALANCE_MACAROON:-}" ]; then
      if [ -r "$LNOPS_REBALANCE_MACAROON" ]; then
        extra="$extra --rebalance-macaroon=$LNOPS_REBALANCE_MACAROON"
      else
        echo "lnops: warning: $LNOPS_REBALANCE_MACAROON is missing or not readable; circular rebalances are off (run setup-host.sh)" >&2
      fi
    fi
    if [ "${LNOPS_FORCE_DRY_RUN:-0}" = "1" ]; then
      extra="$extra --dry-run"
    fi
    # charge-lnd (the approved fee table) has its own switch; unset means
    # dry-run. It changes fees only when this is 0 and guardrails.yaml has
    # fee_policy_dry_run: false.
    if [ "${LNOPS_FEEPOLICY_FORCE_DRY_RUN:-1}" != "0" ]; then
      extra="$extra --fee-policy-dry-run"
    fi
    # Paths contain no spaces; word splitting of $extra is intended.
    # shellcheck disable=SC2086
    exec lightning-mcp-server "$mode" $extra "$@"
    ;;
  *)
    exec lightning-mcp-server "$mode" "$@"
    ;;
esac
