#!/usr/bin/env bash
# Coverage gate used by the harness (.claude/harness.json "coverage"): every Go workspace module
# and the self-service must have 100% statement coverage. Exits non-zero and lists every module below
# the bar. Usage: scripts/coverage-gate.sh [go|ui|all] (default all). Run from anywhere.
#
# Go integration tests use testcontainers: they need a container runtime (DOCKER_HOST, the Podman
# socket in the devcontainer). Without one those tests fail, and so does this gate.
#
# Go tests run with -count=1: a cached result must never stand in for a fresh run, or the coverage
# profile (and so the percentage) could come from an earlier, different tree state.
#
# Modules listed in RACE_MODULES (space-separated, paths relative to the repo root) are also run
# with the race detector (-race). It is a per-module opt-in: add a module once it is race-clean,
# so a module with a known race does not break the gate for everyone.
#
# COVERAGE_MODULES (space-separated module paths relative to the repo root, default: every module)
# limits the go scope to those modules; CI runs the gate once per changed module this way.
set -uo pipefail

RACE_MODULES=" ${RACE_MODULES-services/party-management} "
ONLY_MODULES="${COVERAGE_MODULES-}"

THRESHOLD=100
SCOPE="${1:-all}"
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="$(mktemp -d)"
trap 'rm -rf "$OUT"' EXIT
failed=()
known=" "

if [ "$SCOPE" = go ] || [ "$SCOPE" = all ]; then
  cd "$ROOT" || exit 1
  for dir in $(go list -m -f '{{.Dir}}'); do
    name="${dir#"$ROOT"/}"
    known="$known$name "
    if [ -n "$ONLY_MODULES" ]; then
      case " $ONLY_MODULES " in *" $name "*) ;; *) continue ;; esac
    fi
    profile="$OUT/$(echo "$name" | tr '/' '_').out"
    race=""
    case "$RACE_MODULES" in *" $name "*) race="-race" ;; esac
    # shellcheck disable=SC2086 # $race is empty or the single flag -race
    if ! (cd "$dir" && go test -count=1 $race -coverprofile="$profile" ./... >"$profile.log" 2>&1); then
      echo "[fail] $name: tests failed (see output below)"
      # The failing test's name and a race or panic report can be far above the tail of a long log
      # (testcontainers and gorm log after it), so print those lines first, then the whole log in a
      # collapsible group (plain text locally).
      echo "failure lines:"
      grep -nE -- '^[[:space:]]*(--- FAIL|=== FAIL|FAIL|panic:)|DATA RACE|^fatal error:' "$profile.log" | head -50 | sed 's/^/  /'
      echo "::group::full go test log of $name"
      cat "$profile.log"
      echo "::endgroup::"
      failed+=("$name (tests)")
      continue
    fi
    # A module with no non-test statements (tests/e2e) writes a profile with only the mode line;
    # there is nothing to cover, so it passes (go tool cover would report a misleading 0.0%).
    # That is only trusted when the module really compiles no non-test .go files: a mode-only profile
    # next to production code means nothing was instrumented, which must not pass as covered.
    # `go list` (not find) decides what is compiled: it skips testdata/ and _/.-prefixed dirs, nested
    # modules and files excluded by build constraints. If go list itself fails, assume production code.
    if [ "$(grep -vc '^mode:' "$profile")" -eq 0 ]; then
      # Computed only here: the go list run is needed solely to judge a mode-only profile.
      prod_files="$(cd "$dir" && go list -f '{{len .GoFiles}} {{len .CgoFiles}}' ./... 2>"$profile.list.err" | awk '{n += $1 + $2} END {print n + 0}'; exit "${PIPESTATUS[0]}")" || prod_files=1
      if [ "$prod_files" -eq 0 ]; then
        echo "[ok]   $name: no statements"
      else
        echo "[fail] $name: empty coverage profile but the module compiles non-test .go files (nothing instrumented)"
        sed 's/^/       go list: /' "$profile.list.err"
        failed+=("$name (no coverage data)")
      fi
      continue
    fi
    total="$(cd "$dir" && go tool cover -func="$profile" | awk '/^total:/ {sub("%","",$NF); print $NF}')"
    total="${total:-0}"
    if awk -v t="$total" -v min="$THRESHOLD" 'BEGIN { exit !(t + 0 >= min) }'; then
      echo "[ok]   $name: ${total}%"
    else
      echo "[fail] $name: ${total}% < ${THRESHOLD}%"
      (cd "$dir" && go tool cover -func="$profile" | awk '$NF != "100.0%" && !/^total:/' | head -30)
      failed+=("$name (${total}%)")
    fi
  done
fi

# Fail closed: a listed module that go list -m does not know (typo, deleted module) ran nothing.
if [ -n "$ONLY_MODULES" ] && { [ "$SCOPE" = go ] || [ "$SCOPE" = all ]; }; then
  for want in $ONLY_MODULES; do
    case "$known" in
      *" $want "*) ;;
      *)
        echo "[fail] $want: listed in COVERAGE_MODULES but not a module of go list -m"
        failed+=("$want (unknown module)")
        ;;
    esac
  done
fi

if [ "$SCOPE" = ui ] || [ "$SCOPE" = all ]; then
  cd "$ROOT/services/self-service/ui" || exit 1
  # Per-run reportsDirectory: concurrent runs in one worktree must not share coverage/.tmp.
  # Nothing reads coverage/ (CI and scripts only use the exit code); $OUT is removed on exit.
  if yarn vitest --run --coverage --coverage.thresholds.100 --coverage.reportsDirectory="$OUT/ui-coverage" >"$OUT/ui.log" 2>&1; then
    echo "[ok]   services/self-service/ui: 100%"
  else
    echo "[fail] services/self-service/ui: tests failed or coverage < ${THRESHOLD}%"
    grep -E 'Test Files|Tests |ERROR: Coverage|All files' "$OUT/ui.log" | head -20
    failed+=("services/self-service/ui")
  fi
fi

if [ "${#failed[@]}" -gt 0 ]; then
  echo ""
  echo "Coverage gate FAILED (${THRESHOLD}% required): ${failed[*]}"
  exit 1
fi
echo ""
echo "Coverage gate passed (${THRESHOLD}%)."
