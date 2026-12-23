#!/usr/bin/env bash
# Guard: every Dockerfile that builds Go must use a Go toolchain compatible with go.work.
# Each builder stage is `ARG GO_VERSION=<x.y.z>` + `FROM golang:${GO_VERSION}`. go.work's `go`
# line is the MINIMUM toolchain; the image may build with a newer patch. This fails if
# GO_VERSION has a different major.minor than go.work, a lower patch, or a golang image is not
# pinned through GO_VERSION. FROM matching is case-insensitive and allows `--platform=...`
# flags. Fails closed: no Dockerfile found is an error.
#
# Usage: check-dockerfile-go-version.sh [root]   (root defaults to the repository root; it
# must hold go.work and the Dockerfiles, which are listed with git or, outside git, find).
set -euo pipefail

root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
cd "$root"

want="$(awk '$1 == "go" {print $2; exit}' go.work)"
if [ -z "$want" ]; then
  echo "FAIL: no go line in go.work" >&2
  exit 1
fi
if ! [[ "$want" =~ ^([0-9]+)\.([0-9]+)(\.([0-9]+))?$ ]]; then
  echo "FAIL: cannot parse go.work go version '$want'" >&2
  exit 1
fi
want_mm="${BASH_REMATCH[1]}.${BASH_REMATCH[2]}"
want_patch="${BASH_REMATCH[4]:-0}"

from_re='^[[:space:]]*FROM([[:space:]]+--[^[:space:]]+)*[[:space:]]+golang:'
pinned_re='^[[:space:]]*FROM([[:space:]]+--[^[:space:]]+)*[[:space:]]+golang:\$\{GO_VERSION\}([[:space:]]|$)'

list_files() {
  if git rev-parse --is-inside-work-tree >/dev/null 2>&1 && [ "$(git rev-parse --show-toplevel)" = "$PWD" ]; then
    git ls-files -co --exclude-standard -- '*Dockerfile*'
  else
    find . -name '*Dockerfile*' -type f | sed 's|^\./||'
  fi
}

fail=0
count=0
while IFS= read -r f; do
  grep -Eiq "$from_re" "$f" || continue
  count=$((count + 1))
  have="$(sed -n 's/^ARG GO_VERSION=\(.*\)$/\1/p' "$f" | head -n1)"
  unpinned=$(grep -Ei "$from_re" "$f" | grep -Eiv "$pinned_re" || true)
  if ! grep -Eiq "$pinned_re" "$f" || [ -n "$unpinned" ]; then
    echo "FAIL: $f: golang images must be 'FROM golang:\${GO_VERSION}'" >&2
    fail=1
  fi
  if ! [[ "$have" =~ ^([0-9]+)\.([0-9]+)\.([0-9]+)$ ]]; then
    echo "FAIL: $f: ARG GO_VERSION=${have:-<missing>} is not x.y.z (go.work says go $want)" >&2
    fail=1
    continue
  fi
  if [ "${BASH_REMATCH[1]}.${BASH_REMATCH[2]}" != "$want_mm" ]; then
    echo "FAIL: $f: ARG GO_VERSION=$have has a different major.minor than go.work go $want" >&2
    fail=1
  elif [ "${BASH_REMATCH[3]}" -lt "$want_patch" ]; then
    echo "FAIL: $f: ARG GO_VERSION=$have is older than go.work go $want" >&2
    fail=1
  fi
done < <(list_files | sort -u)

if [ "$count" -eq 0 ]; then
  echo "FAIL: no Go Dockerfiles found" >&2
  exit 1
fi
[ "$fail" -eq 0 ] && echo "OK: $count Dockerfiles use Go $want_mm.x >= $want"
exit "$fail"
