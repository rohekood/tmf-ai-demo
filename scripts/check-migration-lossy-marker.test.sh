#!/usr/bin/env bash
# Fixture tests for check-migration-lossy-marker.sh (plain shell, no bats).
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/check-migration-lossy-marker.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0

# run_case <name> <expected exit 0|1> <baseline body or -> <down file body>
run_case() {
  local name="$1" want="$2" baseline="$3" body="$4" d="$tmp/$1"
  mkdir -p "$d/svc/migrations" "$d/scripts"
  printf '%b' "$body" >"$d/svc/migrations/000001_x.down.sql"
  if [ "$baseline" != - ]; then printf '%b' "$baseline" >"$d/scripts/migration-lossy-baseline.txt"; fi
  "$script" "$d" >"$d/out" 2>&1
  local got=$?
  if [ "$got" -ne "$want" ]; then
    echo "FAIL: $name: exit $got, want $want"; sed 's/^/  /' "$d/out"
    failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
}

f=svc/migrations/000001_x.down.sql
run_case marked-drop-table 0 - '-- LOSSY: the rows are gone\nDROP TABLE t;\n'
run_case unmarked-drop-table 1 - 'DROP TABLE t;\n'
run_case unmarked-drop-column 1 - 'ALTER TABLE t DROP COLUMN c;\n'
run_case unmarked-delete 1 - 'DELETE FROM t WHERE x = 1;\n'
run_case lowercase-keywords 1 - 'alter table t drop  column c;\n'
run_case marker-after-set-local 0 - 'SET LOCAL lock_timeout = '"'5s'"';\n-- LOSSY: rows\nDROP TABLE t;\n'
run_case marker-after-set-local-blank 0 - 'SET LOCAL lock_timeout = '"'5s'"';\n\nSET LOCAL x = 1;\n-- LOSSY: rows\nALTER TABLE t DROP COLUMN c;\n'
run_case marker-after-ddl 1 - 'ALTER TABLE t DROP COLUMN c;\n-- LOSSY: rows\n'
run_case marker-after-other-comment 1 - '-- rollback\n-- LOSSY: rows\nDROP TABLE t;\n'
run_case missing-marker-with-set-local 1 - 'SET LOCAL lock_timeout = '"'5s'"';\nDROP TABLE t;\n'
run_case marker-without-reason 1 - '-- LOSSY:\nDROP TABLE t;\n'
run_case free-form-lossy-comment 1 - '-- Lossy: rows\nDROP TABLE t;\n'
run_case not-lossy-drop-index 0 - 'DROP INDEX i;\nALTER TABLE t DROP CONSTRAINT c;\nDROP TRIGGER tr ON t;\n'
run_case keywords-only-in-comment 0 - '-- this would DROP TABLE t and DELETE FROM u\nSELECT 1;\n'
run_case grandfathered 0 "# c\n$f  # old\n" 'DROP TABLE t;\n'
run_case stale-baseline-marked 1 "$f\n" '-- LOSSY: rows\nDROP TABLE t;\n'
run_case stale-baseline-not-lossy 1 "$f\n" 'DROP INDEX i;\n'
run_case baseline-names-missing-file 1 "svc/gone.down.sql\n" 'SELECT 1;\n'
run_case baseline-last-line-no-newline 0 "$f" 'DROP TABLE t;\n'

d="$tmp/none"
mkdir -p "$d"
if "$script" "$d" >"$d/out" 2>&1; then
  echo "FAIL: no-down-files: exit 0, want 1"; failures=$((failures + 1))
else
  echo "ok: no-down-files"
fi

# The committed tree itself must pass.
if "$script" >"$tmp/real" 2>&1; then echo "ok: repository"; else
  echo "FAIL: repository"; sed 's/^/  /' "$tmp/real"; failures=$((failures + 1))
fi

[ "$failures" -eq 0 ] && echo "all cases passed"
exit "$failures"
