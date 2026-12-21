#!/usr/bin/env bash
# Guard: every Dockerfile that builds Go must use the same Go version as go.work.
# Each builder stage is `ARG GO_VERSION=<x.y.z>` + `FROM golang:${GO_VERSION}`; this fails
# if GO_VERSION differs from the `go` line of go.work, or a golang image is not pinned
# through GO_VERSION. Fails closed: no Dockerfile found is an error.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

want="$(awk '$1 == "go" {print $2; exit}' go.work)"
if [ -z "$want" ]; then
  echo "FAIL: no go line in go.work" >&2
  exit 1
fi

fail=0
count=0
while IFS= read -r f; do
  grep -q '^FROM golang:' "$f" || continue
  count=$((count + 1))
  have="$(sed -n 's/^ARG GO_VERSION=\(.*\)$/\1/p' "$f" | head -n1)"
  if ! grep -q '^FROM golang:${GO_VERSION}\( \|$\)' "$f" || grep '^FROM golang:' "$f" | grep -qv '^FROM golang:${GO_VERSION}\( \|$\)'; then
    echo "FAIL: $f: golang images must be 'FROM golang:\${GO_VERSION}'" >&2
    fail=1
  fi
  if [ "$have" != "$want" ]; then
    echo "FAIL: $f: ARG GO_VERSION=${have:-<missing>} but go.work says go $want" >&2
    fail=1
  fi
done < <(git ls-files -co --exclude-standard -- '*Dockerfile*' | sort -u)

if [ "$count" -eq 0 ]; then
  echo "FAIL: no Go Dockerfiles found" >&2
  exit 1
fi
[ "$fail" -eq 0 ] && echo "OK: $count Dockerfiles use Go $want"
exit "$fail"
