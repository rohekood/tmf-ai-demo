#!/usr/bin/env bash
# Guard: every module in go.work must be tidy and build on its own (GOWORK=off),
# the way the Docker builds do. Workspace builds can hide a stale go.mod/go.sum.
set -uo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root" || exit 1

fail=0
for dir in $(go list -m -f '{{.Dir}}'); do
  rel="${dir#"$root"/}"
  echo "== $rel"
  if ! (cd "$dir" && GOWORK=off go mod tidy -diff); then
    echo "FAIL: $rel go.mod/go.sum not tidy (run: cd $rel && GOWORK=off go mod tidy)" >&2
    fail=1
  fi
  if ! (cd "$dir" && GOWORK=off go build ./...); then
    echo "FAIL: $rel does not build standalone (GOWORK=off)" >&2
    fail=1
  fi
done

if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "all modules tidy and build standalone"
