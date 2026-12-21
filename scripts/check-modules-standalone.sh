#!/usr/bin/env bash
# Guard: every module in go.work must be tidy and build on its own (GOWORK=off),
# the way the Docker builds do. Workspace builds can hide a stale go.mod/go.sum.
# Fails closed: a failing `go list -m` or an empty module list is an error.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

# Leave go.work.sum untouched, whatever happens below.
worksum_backup=""
if [ -f go.work.sum ]; then
  worksum_backup="$(mktemp)"
  cp go.work.sum "$worksum_backup"
fi
restore_worksum() {
  if [ -n "$worksum_backup" ]; then
    cp "$worksum_backup" go.work.sum
    rm -f "$worksum_backup"
  fi
}
trap restore_worksum EXIT

# Capture first so a go list failure aborts (mapfile < <(...) would hide it).
list="$(go list -m -f '{{.Dir}}')"
mapfile -t dirs <<<"$list"
if [ -z "$list" ] || [ "${#dirs[@]}" -eq 0 ]; then
  echo "FAIL: no modules found via 'go list -m'" >&2
  exit 1
fi

fail=0
for dir in "${dirs[@]}"; do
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
