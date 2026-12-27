#!/usr/bin/env bash
# Runs a download up to four times, with a growing pause in between.
# For downloads only: a repeated check or test would hide a real failure.
set -uo pipefail
[ $# -gt 0 ] || { echo "usage: retry.sh <command> [args...]" >&2; exit 2; }

for pause in 10 30 60 ""; do
  "$@" && exit 0
  status=$?
  [ -n "$pause" ] || break
  echo "::warning::'$*' failed with status $status, next attempt in ${pause}s" >&2
  sleep "${RETRY_PAUSE:-$pause}"
done
exit "$status"
