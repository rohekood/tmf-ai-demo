#!/usr/bin/env bash
# Fixture tests for the "no statements" rule of coverage-gate.sh (plain shell, no bats).
# Each case copies the gate into a throwaway workspace with one Go module and runs `go` scope.
#
# One case (cgo-only-nontest-file) needs a usable cgo toolchain and is skipped otherwise; skips are
# counted in the final summary, e.g. "all cases passed (1 skipped)". Set REQUIRE_CGO=1 (for
# environments known to have a C compiler) to make that skip a failure instead.
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0
skipped=0

# run_case <name> <expected exit> <expected output substring> <file...> (files as path=content)
run_case() {
  local name="$1" want="$2" match="$3" d="$tmp/$1"
  shift 3
  mkdir -p "$d/scripts" "$d/mod"
  cp "$here/coverage-gate.sh" "$d/scripts/"
  printf 'go 1.22\n\nuse ./mod\n' >"$d/go.work"
  printf 'module example.com/mod\n\ngo 1.22\n' >"$d/mod/go.mod"
  local f
  for f in "$@"; do
    mkdir -p "$d/mod/$(dirname "${f%%=*}")"
    printf '%b' "${f#*=}" >"$d/mod/${f%%=*}"
  done
  (cd "$d" && PATH="${STUB_PATH:+$STUB_PATH:}$PATH" GOWORK="$d/go.work" scripts/coverage-gate.sh go >"$d/out" 2>&1)
  local got=$?
  if [ "$got" -ne "$want" ] || ! grep -qF -- "$match" "$d/out"; then
    echo "FAIL: $name: exit $got, want $want, output must contain: $match"; sed 's/^/  /' "$d/out"
    failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
}

run_case tests-only 0 "no statements" 'a_test.go=package a\n\nimport "testing"\n\nfunc TestA(t *testing.T) {}\n'
run_case covered 0 "[ok]   mod: 100" \
  'a.go=package a\n\nfunc A() int { return 1 }\n' \
  'a_test.go=package a\n\nimport "testing"\n\nfunc TestA(t *testing.T) { _ = A() }\n'
run_case uncovered 1 "[fail] mod:" \
  'a.go=package a\n\nfunc A() int { return 1 }\n\nfunc B() int { return 2 }\n' \
  'a_test.go=package a\n\nimport "testing"\n\nfunc TestA(t *testing.T) { _ = A() }\n'
# A failing test must be named in the output even when more than 20 lines follow it (the old
# `tail -20` hid it): the "failure lines" section carries grep -n output (":--- FAIL: <name>"),
# which the tail alone never would. A panic is reported the same way.
run_case failing-test-named 1 ":--- FAIL: TestBoom" \
  'a.go=package a\n\nfunc A() int { return 1 }\n' \
  'a_test.go=package a\n\nimport (\n\t"strings"\n\t"testing"\n)\n\nfunc TestBoom(t *testing.T) { _ = A(); t.Error(strings.Repeat("noise\\n", 40)) }\n'
run_case panicking-test-named 1 ":panic: kaboom" \
  'a.go=package a\n\nfunc A() int { return 1 }\n' \
  'a_test.go=package a\n\nimport "testing"\n\nfunc TestA(t *testing.T) { _ = A(); panic("kaboom") }\n'
grep -qF "::group::full go test log of mod" "$tmp/failing-test-named/out" || {
  echo "FAIL: failing-test-named: the full log group is missing"; failures=$((failures + 1)); }
# Only a non-test file that declares no statements (types only): the profile is mode-only but
# production code exists, so the gate must not report "no statements".
run_case nontest-no-statements 1 "non-test .go files" 'a.go=package a\n\ntype T int\n' \
  'a_test.go=package a\n\nimport "testing"\n\nfunc TestA(t *testing.T) { _ = T(1) }\n'
# Files go does not compile must not count as production code (these were false [fail]s).
T='a_test.go=package a\n\nimport "testing"\n\nfunc TestA(t *testing.T) {}\n'
run_case ignores-testdata 0 "no statements" "$T" 'testdata/x.go=package x\n\nfunc X() {}\n'
run_case ignores-underscore-dir 0 "no statements" "$T" '_tools/x.go=package x\n\nfunc X() {}\n'
run_case ignores-dot-dir 0 "no statements" "$T" '.hidden/x.go=package x\n\nfunc X() {}\n'
run_case ignores-nested-module 0 "no statements" "$T" 'sub/go.mod=module example.com/sub\n\ngo 1.22\n' \
  'sub/x.go=package sub\n\nfunc X() {}\n'
run_case ignores-build-constraint 0 "no statements" "$T" \
  'x.go=//go:build ignore\n\npackage a\n\nfunc X() {}\n'

# A cgo file (import "C") is production code too: dropping CgoFiles from the go list count would
# report this types-only module as "no statements". Needs cgo to be usable, so it is skipped with a
# message when CGO_ENABLED=0 or there is no C compiler (go list then puts the file in IgnoredGoFiles).
if [ "$(CGO_ENABLED="${CGO_ENABLED-1}" go env CGO_ENABLED)" = 1 ] && command -v "$(go env CC)" >/dev/null 2>&1; then
  CGO_ENABLED=1 run_case cgo-only-nontest-file 1 "non-test .go files" \
    'c.go=package a\n\n// int x;\nimport "C"\n\ntype T int\n' \
    'a_test.go=package a\n\nimport "testing"\n\nfunc TestA(t *testing.T) { _ = T(1) }\n'
else
  if [ "${REQUIRE_CGO:-}" = 1 ]; then
    echo "FAIL: cgo-only-nontest-file: cgo unavailable (CGO_ENABLED=0 or no C compiler) but REQUIRE_CGO=1"
    failures=$((failures + 1))
  else
    echo "skip: cgo-only-nontest-file: cgo unavailable (CGO_ENABLED=0 or no C compiler)"
    skipped=$((skipped + 1))
  fi
fi

# go list failing must be treated as "production code present": a mode-only profile must not pass,
# and go list's stderr must be shown. The stub fails only `go list -f` and execs the real go otherwise.
real_go="$(command -v go)"
mkdir -p "$tmp/stub"
cat >"$tmp/stub/go" <<EOF
#!/usr/bin/env bash
if [ "\$1" = list ] && [ "\$2" = -f ]; then echo "stub go: list exploded" >&2; exit 1; fi
exec $real_go "\$@"
EOF
chmod +x "$tmp/stub/go"
STUB_PATH="$tmp/stub" run_case go-list-fails 1 "non-test .go files" "$T"
grep -qF "go list: stub go: list exploded" "$tmp/go-list-fails/out" || {
  echo "FAIL: go-list-fails: go list stderr not shown"; failures=$((failures + 1)); }

# go list is only needed to judge a mode-only profile: a module with statements must not run it.
# The stub logs every `go list -f` call; the covered module must leave no log.
cat >"$tmp/stub/go" <<EOF
#!/usr/bin/env bash
if [ "\$1" = list ] && [ "\$2" = -f ]; then echo called >>"$tmp/list-calls"; fi
exec $real_go "\$@"
EOF
STUB_PATH="$tmp/stub" run_case covered-skips-go-list 0 "[ok]   mod: 100" \
  'a.go=package a\n\nfunc A() int { return 1 }\n' \
  'a_test.go=package a\n\nimport "testing"\n\nfunc TestA(t *testing.T) { _ = A() }\n'
[ ! -e "$tmp/list-calls" ] || {
  echo "FAIL: covered-skips-go-list: go list -f ran for a module with statements"; failures=$((failures + 1)); }

# The gate must force fresh test runs: a cached package result can report stale coverage. The stub
# logs the arguments of every `go test` call; each must carry -count=1 (and the covered module
# must have been tested at all, so an empty log cannot pass).
cat >"$tmp/stub/go" <<EOF
#!/usr/bin/env bash
if [ "\$1" = test ]; then echo "\$*" >>"$tmp/test-calls"; fi
exec $real_go "\$@"
EOF
STUB_PATH="$tmp/stub" run_case tests-run-fresh 0 "[ok]   mod: 100" \
  'a.go=package a\n\nfunc A() int { return 1 }\n' \
  'a_test.go=package a\n\nimport "testing"\n\nfunc TestA(t *testing.T) { _ = A() }\n'
if [ ! -s "$tmp/test-calls" ] || grep -qvE '^test (.* )?-count=1( |$)' "$tmp/test-calls"; then
  echo "FAIL: tests-run-fresh: every go test call must pass -count=1; calls were:"
  sed 's/^/  /' "$tmp/test-calls" 2>/dev/null
  failures=$((failures + 1))
fi

# COVERAGE_MODULES limits the go scope: a second, uncovered module is skipped when not listed and
# fails the gate when listed.
run_filter_case() {
  local name="$1" want="$2" only="$3" d="$tmp/$1"
  mkdir -p "$d/scripts" "$d/ok" "$d/bad"
  cp "$here/coverage-gate.sh" "$d/scripts/"
  printf 'go 1.22\n\nuse (\n\t./ok\n\t./bad\n)\n' >"$d/go.work"
  printf 'module example.com/ok\n\ngo 1.22\n' >"$d/ok/go.mod"
  printf 'module example.com/bad\n\ngo 1.22\n' >"$d/bad/go.mod"
  printf 'package a\n\nfunc A() int { return 1 }\n' >"$d/ok/a.go"
  printf 'package a\n\nimport "testing"\n\nfunc TestA(t *testing.T) { _ = A() }\n' >"$d/ok/a_test.go"
  printf 'package b\n\nfunc B() int { return 1 }\n' >"$d/bad/b.go"
  printf 'package b\n\nimport "testing"\n\nfunc TestB(t *testing.T) {}\n' >"$d/bad/b_test.go"
  (cd "$d" && COVERAGE_MODULES="$only" GOWORK="$d/go.work" scripts/coverage-gate.sh go >"$d/out" 2>&1)
  local got=$?
  if [ "$got" -ne "$want" ]; then
    echo "FAIL: $name: exit $got, want $want"; sed 's/^/  /' "$d/out"; failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
}
run_filter_case filter-skips-unlisted 0 "ok"
run_filter_case filter-runs-listed 1 "ok bad"
# A listed name that is no module (typo, deleted module) must fail closed, also next to a real one.
run_filter_case filter-unknown-module 1 "nope"
run_filter_case filter-unknown-next-to-known 1 "ok nope"
grep -qF "nope: listed in COVERAGE_MODULES but not a module" "$tmp/filter-unknown-module/out" || {
  echo "FAIL: filter-unknown-module: the unknown module is not named"; failures=$((failures + 1)); }
if grep -q "bad" "$tmp/filter-skips-unlisted/out"; then
  echo "FAIL: filter-skips-unlisted: the unlisted module must not run"; failures=$((failures + 1))
fi

if [ "$failures" -eq 0 ]; then
  if [ "$skipped" -gt 0 ]; then echo "all cases passed ($skipped skipped)"; else echo "all cases passed"; fi
fi
exit "$failures"
