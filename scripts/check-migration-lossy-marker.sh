#!/usr/bin/env bash
# Guard: a *.down.sql that drops data must carry the `-- LOSSY: <what is lost>` marker as its first line
# after any leading `SET LOCAL ...;` lines (lock_timeout) (docs/architecture/MIGRATIONS.md s.4). "Drops data" means a statement (comment lines are
# ignored) with DROP TABLE, DROP COLUMN or DELETE FROM.
#
# The convention is newer than many down files, so the unmarked ones that existed when this check
# was added are listed in scripts/migration-lossy-baseline.txt (one repo-relative path per line,
# `#` comments allowed). A new down file cannot join the list without that showing up in the diff,
# and a listed file that is gone or no longer needs the marker fails too, so the list only shrinks.
#
# Usage: check-migration-lossy-marker.sh [root]   (root defaults to the repository root; down files
# are listed with git, or with find outside git). Fails closed: no down file found is an error.
set -euo pipefail

root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
cd "$root"
baseline="scripts/migration-lossy-baseline.txt"

list_files() {
  if git rev-parse --is-inside-work-tree >/dev/null 2>&1 && [ "$(git rev-parse --show-toplevel)" = "$PWD" ]; then
    git ls-files -co --exclude-standard -- '*.down.sql'
  else
    find . -name '*.down.sql' -type f | sed 's|^\./||'
  fi
}

declare -A grandfathered=()
if [ -f "$baseline" ]; then
  while IFS= read -r line || [ -n "$line" ]; do
    line="${line%%#*}"
    line="${line%"${line##*[![:space:]]}"}"
    if [ -n "$line" ]; then grandfathered["$line"]=1; fi
  done <"$baseline"
fi

fail=0
count=0
declare -A seen=()
while IFS= read -r f; do
  [ -f "$f" ] || continue
  count=$((count + 1))
  seen["$f"]=1
  lossy=0
  statements="$(grep -vE '^[[:space:]]*--' "$f" || true)"
  if grep -Eiq 'drop[[:space:]]+(table|column)|delete[[:space:]]+from' <<<"$statements"; then
    lossy=1
  fi
  marked=0
  # The marker is the first line that is neither blank nor a `SET LOCAL ...;` line, so
  # `SET LOCAL lock_timeout` (s.5) may precede it but no DDL or other comment may.
  first="$(grep -vE '^[[:space:]]*$|^[[:space:]]*[Ss][Ee][Tt][[:space:]]+[Ll][Oo][Cc][Aa][Ll][[:space:]][^;]*;[[:space:]]*$' "$f" | head -n1 || true)"
  if grep -q '^-- LOSSY: *[^[:space:]]' <<<"$first"; then
    marked=1
  fi
  if [ "$lossy" -eq 1 ] && [ "$marked" -eq 0 ] && [ -z "${grandfathered[$f]:-}" ]; then
    echo "FAIL: $f drops data (DROP TABLE, DROP COLUMN or DELETE FROM) but its first line (after any SET LOCAL lines) is not '-- LOSSY: <what is lost>' (docs/architecture/MIGRATIONS.md s.4)" >&2
    fail=1
  fi
  if [ -n "${grandfathered[$f]:-}" ] && { [ "$lossy" -eq 0 ] || [ "$marked" -eq 1 ]; }; then
    echo "FAIL: $f is listed in $baseline but no longer needs to be; remove it from the list" >&2
    fail=1
  fi
done < <(list_files | sort -u)

for f in "${!grandfathered[@]}"; do
  if [ -z "${seen[$f]:-}" ]; then
    echo "FAIL: $baseline lists $f, which is not a down file in the tree; remove it from the list" >&2
    fail=1
  fi
done

if [ "$count" -eq 0 ]; then
  echo "FAIL: no *.down.sql files found" >&2
  exit 1
fi
[ "$fail" -eq 0 ] && echo "OK: $count down files, every data-dropping one is marked or grandfathered"
exit "$fail"
