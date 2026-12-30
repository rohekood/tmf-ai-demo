#!/usr/bin/env bash
# The result evaluation of the "CI summary" job of .github/workflows/ci.yml.
# Usage: scripts/ci-summary.sh <result>...   (the `needs.*.result` values of every job it needs)
#
# Passes only when every result is `success`, or `skipped` (a job change detection did not need).
# `failure`, `cancelled` and anything unknown fail, and so does an empty list: nothing evaluated must
# never read as green. Tested by ci-summary.test.sh.
set -uo pipefail

if [ "$#" -eq 0 ]; then
  echo "::error::no job results to evaluate"
  exit 1
fi
echo "job results: $*"
bad=0
for r in "$@"; do
  case "$r" in
    success | skipped) ;;
    *)
      echo "::error::a CI job finished as '$r'"
      bad=1
      ;;
  esac
done
exit "$bad"
