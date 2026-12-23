#!/usr/bin/env bash
# Self-test of coverage-gate.test.sh's skip counter and REQUIRE_CGO handling (plain shell, no bats).
# `CC=/nonexistent` makes the cgo toolchain unusable (go env CC honours it), so the cgo case skips.
# Run it wherever coverage-gate.test.sh is run.
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/coverage-gate.test.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0
skipped=0

# check <name> <expected exit> <expected last line, or "" for none> <required substring or ""> <env...>
check() {
  local name="$1" want="$2" last="$3" match="$4" out="$tmp/$1.out"
  shift 4
  env "$@" "$script" >"$out" 2>&1
  local got=$?
  if [ "$got" -ne "$want" ] || { [ -n "$last" ] && [ "$(tail -n1 "$out")" != "$last" ]; } ||
    { [ -n "$match" ] && ! grep -qF -- "$match" "$out"; }; then
    echo "FAIL: $name: exit $got, want $want, last line want: ${last:-any}, must contain: ${match:-n/a}"
    sed 's/^/  /' "$out"
    failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
}

check no-compiler-skips 0 "all cases passed (1 skipped)" "skip: cgo-only-nontest-file" CC=/nonexistent REQUIRE_CGO=
check no-compiler-require-cgo-fails 1 "" "FAIL: cgo-only-nontest-file: cgo unavailable" CC=/nonexistent REQUIRE_CGO=1
check cgo-disabled-skips 0 "all cases passed (1 skipped)" "" CGO_ENABLED=0 REQUIRE_CGO=
check cgo-disabled-require-cgo-fails 1 "" "REQUIRE_CGO=1" CGO_ENABLED=0 REQUIRE_CGO=1
if command -v "$(go env CC)" >/dev/null 2>&1; then
  # isolate the parent env: a parent CGO_ENABLED=0 or CC must not skew this case
  check cgo-available-no-skip 0 "all cases passed" "ok: cgo-only-nontest-file" -u CC CGO_ENABLED=1 REQUIRE_CGO=1
else
  echo "skip: cgo-available-no-skip (no C compiler)"
  skipped=$((skipped + 1))
fi

# The gate test must fail when the gate drops -count=1: run a copy of both scripts whose gate has
# the flag stripped and require the tests-run-fresh failure. Isolated env as in the cgo case.
mkdir -p "$tmp/mutant"
cp "$script" "$tmp/mutant/"
sed 's/ -count=1//' "$here/coverage-gate.sh" >"$tmp/mutant/coverage-gate.sh"
chmod +x "$tmp/mutant/coverage-gate.sh" "$tmp/mutant/coverage-gate.test.sh"
if grep -q -- '-count=1' "$tmp/mutant/coverage-gate.sh"; then
  echo "FAIL: drops-count-1: the mutation did not remove -count=1 from the gate"
  failures=$((failures + 1))
else
  out="$tmp/drops-count-1.out"
  env -u CC CGO_ENABLED=1 REQUIRE_CGO= "$tmp/mutant/coverage-gate.test.sh" >"$out" 2>&1
  got=$?
  if [ "$got" -ne 1 ] || ! grep -qF "FAIL: tests-run-fresh" "$out"; then
    echo "FAIL: drops-count-1: exit $got, want 1 with a tests-run-fresh failure"
    sed 's/^/  /' "$out"
    failures=$((failures + 1))
  else
    echo "ok: drops-count-1"
  fi
fi

if [ "$failures" -eq 0 ]; then
  if [ "$skipped" -gt 0 ]; then echo "all self-tests passed ($skipped skipped)"; else echo "all self-tests passed"; fi
fi
exit "$failures"
