#!/usr/bin/env bash
# Guard: the services tests/e2e builds (buildService calls in tests/e2e/*.go) and the "tests/e2e services/<name>/"
# lines of scripts/ci-module-inputs.txt must be the same set, so a service added to (or dropped from) the
# end-to-end suite cannot drift out of the CI trigger list. A service is derived from the build path
# (../../services/<name>/cmd/...), so a mock (mock-gis, mock-billing) maps to the service that owns it.
# Usage: check-e2e-module-inputs.sh [<e2e dir> [<inputs file>]] (the defaults are the repository's own).
# Run by scripts/ci-changed-modules.test.sh, which the "Script self-tests" CI step runs.
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
e2e_dir="${1:-$here/../tests/e2e}"
inputs="${2:-$here/ci-module-inputs.txt}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0

# buildService(name, "../../services/<svc>/cmd/...", srcDir): the second argument names the owning service.
# Comments are dropped (// lines, trailing // even when the comment holds a quote, /* */ blocks) and the source joined into one line first, so a
# gofmt-wrapped call is parsed and a commented-out call is not counted. The func definition has no quoted path.
cat "$e2e_dir"/*.go 2>/dev/null |
  awk '{ # drop a // comment (whole-line or trailing) unless the // sits inside a "..." string
    out = ""; q = 0
    for (i = 1; i <= length($0); i++) {
      c = substr($0, i, 1)
      if (q && c == "\\") { out = out c substr($0, i + 1, 1); i++; continue }
      if (c == "\"") q = !q
      if (!q && c == "/" && substr($0, i + 1, 1) == "/") break
      out = out c
    }
    print out
  }' |
  tr '\n\t' '  ' |
  sed -e 's|/\*[^*]*\*\+\([^/*][^*]*\*\+\)*/||g' >"$tmp/src"
grep -o 'buildService([^)]*)' "$tmp/src" | grep -v 'name, *path' >"$tmp/calls"
sed -n 's|.*buildService( *"[^"]*" *, *"\.\./\.\./\(services/[^/"]*\)/.*|\1/|p' "$tmp/calls" | sort -u >"$tmp/built"
call_count="$(wc -l <"$tmp/calls")"
sed -e 's/\r$//' "$inputs" | awk '$1 == "tests/e2e" { print $2 }' | sort -u >"$tmp/listed"

if [ ! -s "$tmp/built" ]; then
  echo "FAIL: no buildService calls found in $e2e_dir (the parser is stale?)"; failures=$((failures + 1))
fi
if [ "$call_count" -ne "$(grep -c 'buildService( *"[^"]*" *, *"\.\./\.\./services/[^/"]*/' "$tmp/calls")" ]; then
  echo "FAIL: $call_count buildService calls but some have no parsable ../../services/<name>/ path (a new call shape?)"; failures=$((failures + 1))
fi
while read -r dir; do
  echo "FAIL: tests/e2e builds $dir but $(basename "$inputs") has no 'tests/e2e $dir' line"; failures=$((failures + 1))
done < <(comm -23 "$tmp/built" "$tmp/listed")
while read -r dir; do
  echo "FAIL: $(basename "$inputs") lists 'tests/e2e $dir' but tests/e2e does not build it (stale line)"; failures=$((failures + 1))
done < <(comm -13 "$tmp/built" "$tmp/listed")

[ "$failures" -eq 0 ] && echo "ok: tests/e2e inputs match buildService ($(wc -l <"$tmp/built") services)"
exit "$failures"
