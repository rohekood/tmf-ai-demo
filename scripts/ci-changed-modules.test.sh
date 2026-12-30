#!/usr/bin/env bash
# Fixture tests for ci-changed-modules.sh (plain shell, no bats): a throwaway git repo with a
# go.work of three modules, one commit on main and one change per case on top of it.
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0

repo="$tmp/repo"
mkdir -p "$repo/scripts" "$repo/pkg" "$repo/services/a" "$repo/services/b"
cp "$here/ci-changed-modules.sh" "$repo/scripts/"
printf 'go 1.22\n\nuse (\n\t./pkg\n\t./services/a\n\t./services/b\n)\n' >"$repo/go.work"
git -C "$repo" init -q -b main
git -C "$repo" config user.email t@example.com
git -C "$repo" config user.name t
git -C "$repo" config commit.gpgsign false
git -C "$repo" add -A
git -C "$repo" commit -q -m base

# run_case <name> <expected stdout> <base-ref or ""> <file to change, "" for none>
run_case() {
  local name="$1" want="$2" base="$3" file="$4"
  git -C "$repo" checkout -q -B "case-$name" main
  if [ -n "$file" ]; then
    mkdir -p "$repo/$(dirname "$file")"
    echo "$name" >>"$repo/$file"
    git -C "$repo" add -A
    git -C "$repo" commit -q -m "$name"
  fi
  local got
  got="$("$repo/scripts/ci-changed-modules.sh" ${base:+"$base"} 2>&1)"
  if [ "$got" != "$want" ]; then
    echo "FAIL: $name: got $got, want $want"
    failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
}

all='["pkg","services/a","services/b"]'
run_case no-base "$all" "" ""
run_case one-module '["services/a"]' main services/a/x.go
run_case other-module '["services/b"]' main services/b/deep/y.go
run_case unrelated-file '[]' main docs/readme.md
run_case prefix-lookalike '[]' main services/ab/x.go
run_case pkg-change "$all" main pkg/z.go
run_case go-work-change "$all" main go.work
run_case go-work-sum-change "$all" main go.work.sum
run_case nested-pkg-change "$all" main pkg/sub/deep.go
run_case scripts-nested-change "$all" main scripts/sub/x.sh
run_case scripts-change "$all" main scripts/coverage-gate.sh
run_case workflow-change "$all" main .github/workflows/ci.yml
run_case golangci-change "$all" main .golangci.yml

# go.work syntax variants: single-line use, trailing comments.
printf 'go 1.22\n\nuse ./pkg // shared\nuse ./services/a\n\nuse (\n\t./services/b // last\n)\n' >"$repo/go.work"
got="$("$repo/scripts/ci-changed-modules.sh" 2>&1)"
if [ "$got" != "$all" ]; then
  echo "FAIL: go-work-syntax: got $got, want $all"; failures=$((failures + 1))
else
  echo "ok: go-work-syntax"
fi
git -C "$repo" checkout -q -- go.work

# Fail closed: an empty go.work and an unknown base are errors, not an empty matrix.
printf 'go 1.22\n' >"$repo/go.work"
if "$repo/scripts/ci-changed-modules.sh" >/dev/null 2>&1; then
  echo "FAIL: empty-go-work must fail"; failures=$((failures + 1))
else
  echo "ok: empty-go-work"
fi
git -C "$repo" checkout -q -- go.work
if "$repo/scripts/ci-changed-modules.sh" no-such-ref >/dev/null 2>&1; then
  echo "FAIL: unknown-base must fail"; failures=$((failures + 1))
else
  echo "ok: unknown-base"
fi

[ "$failures" -eq 0 ] && echo "all cases passed"
exit "$failures"
