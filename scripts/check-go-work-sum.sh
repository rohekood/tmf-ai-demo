#!/usr/bin/env bash
# Guard: the committed go.work.sum must be what the workspace build/vet/test resolve to. Go appends
# go.mod/go.sum hashes to it whenever a module gains a dependency, so a stale file makes every
# workspace run dirty. Vet every module in workspace mode (it loads test dependencies too) and fail
# if go.work.sum changed. The committed file is restored either way.
# Fails closed: a failing `go list -m`, an empty module list or a failing vet is an error.
# Refresh: run `go vet ./...` in every module (go list -m -f '{{.Dir}}') and commit go.work.sum;
# see CLAUDE.md "Checks and environment".
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

worksum_backup="$(mktemp)"
if [ -f go.work.sum ]; then
  cp go.work.sum "$worksum_backup"
else
  : >"$worksum_backup"
fi
restore_worksum() {
  if [ -s "$worksum_backup" ]; then
    cp "$worksum_backup" go.work.sum
  else
    rm -f go.work.sum
  fi
  rm -f "$worksum_backup"
}
trap restore_worksum EXIT

list="$(go list -m -f '{{.Dir}}')"
mapfile -t dirs <<<"$list"
if [ -z "$list" ] || [ "${#dirs[@]}" -eq 0 ]; then
  echo "FAIL: no modules found via 'go list -m'" >&2
  exit 1
fi

for dir in "${dirs[@]}"; do
  echo "== ${dir#"$root"/}"
  (cd "$dir" && go build ./... && go vet ./...)
done

if ! cmp -s "$worksum_backup" go.work.sum; then
  echo "FAIL: go.work.sum is stale; the workspace build changed it:" >&2
  diff -u "$worksum_backup" go.work.sum >&2 || true
  echo "Refresh it: run 'go vet ./...' in every module (go list -m -f '{{.Dir}}') and commit go.work.sum." >&2
  exit 1
fi
echo "go.work.sum is up to date"
