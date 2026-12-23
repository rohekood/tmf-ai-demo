#!/usr/bin/env bash
# Fixture tests for check-dockerfile-go-version.sh (plain shell, no bats).
# shellcheck disable=SC2016 # Dockerfile fixtures: ${GO_VERSION} and $BUILDPLATFORM must stay literal, not expand in this shell
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/check-dockerfile-go-version.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0

# run_case <name> <expected exit 0|1> <go.work version> <Dockerfile body>
run_case() {
  local name="$1" want="$2" gowork="$3" body="$4" d="$tmp/$1"
  mkdir -p "$d/svc"
  printf 'go %s\n' "$gowork" >"$d/go.work"
  printf '%b' "$body" >"$d/svc/Dockerfile"
  "$script" "$d" >"$d/out" 2>&1
  local got=$?
  if [ "$got" -ne "$want" ]; then
    echo "FAIL: $name: exit $got, want $want"; sed 's/^/  /' "$d/out"
    failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
}

run_case equal-patch 0 1.26.2 'ARG GO_VERSION=1.26.2\nFROM golang:${GO_VERSION} AS b\n'
run_case newer-patch 0 1.26.2 'ARG GO_VERSION=1.26.7\nFROM golang:${GO_VERSION} AS b\n'
run_case older-patch 1 1.26.3 'ARG GO_VERSION=1.26.2\nFROM golang:${GO_VERSION} AS b\n'
run_case newer-minor 1 1.26.2 'ARG GO_VERSION=1.27.0\nFROM golang:${GO_VERSION} AS b\n'
run_case missing-arg 1 1.26.2 'FROM golang:${GO_VERSION} AS b\n'
run_case unpinned-tag 1 1.26.2 'ARG GO_VERSION=1.26.2\nFROM golang:1.26.2 AS b\n'
run_case lowercase-from 0 1.26.2 'ARG GO_VERSION=1.26.7\nfrom golang:${GO_VERSION} as b\n'
run_case lowercase-unpinned 1 1.26.2 'ARG GO_VERSION=1.26.2\nfrom golang:1.27.0 as b\n'
run_case platform-flag 0 1.26.2 'ARG GO_VERSION=1.26.7\nFROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS b\n'
run_case platform-unpinned 1 1.26.2 'ARG GO_VERSION=1.26.2\nFROM --platform=$BUILDPLATFORM golang:1.27.0 AS b\n'
run_case two-flags-bad-version 1 1.26.2 'ARG GO_VERSION=1.25.9\nFROM --platform=$BUILDPLATFORM --foo=x golang:${GO_VERSION}\n'
run_case no-golang-stage 1 1.26.2 'FROM alpine:3\n'

[ "$failures" -eq 0 ] && echo "all cases passed"
exit "$failures"
