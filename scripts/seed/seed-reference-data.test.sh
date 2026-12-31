#!/usr/bin/env bash
# Offline test for seed-reference-data.sh: the psql command is a shim that records its arguments
# and stdin, so the script's argument handling, wait loop and SQL routing are checked without a
# database. (The SQL itself is run on a real Postgres by the Go tests of service-catalog and
# product-configurator.)
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/seed-reference-data.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

mkdir -p "$work/bin"
cat >"$work/bin/psql" <<'SHIM'
#!/usr/bin/env bash
# A probe (-c) fails the first STUB_PROBE_FAILS times, then succeeds. Anything else records stdin.
echo "$*" >>"$STUB_DIR/calls"
case " $* " in
  *" -c "*)
    n=$(($(cat "$STUB_DIR/probes" 2>/dev/null || echo 0) + 1)); echo "$n" >"$STUB_DIR/probes"
    [ "$n" -gt "${STUB_PROBE_FAILS:-0}" ] || exit 2 ;;
  *) cat >>"$STUB_DIR/sql"; [ -z "${STUB_LOAD_FAIL:-}" ] || exit 3 ;;
esac
SHIM
cat >"$work/bin/sleep" <<'SHIM'
#!/usr/bin/env bash
exit 0
SHIM
chmod +x "$work/bin/psql" "$work/bin/sleep"
export STUB_DIR="$work" PATH="$work/bin:$PATH"
reset() { rm -f "$work/calls" "$work/sql" "$work/probes"; }

# Usage errors.
"$script" >/dev/null 2>&1 && fail "no argument accepted"
"$script" nonsense >/dev/null 2>&1 && fail "unknown target accepted"

# Opt-out.
reset
out="$(SEED_REFERENCE_DATA=false SERVICE_CATALOG_PSQL='psql x' "$script" all)"
case "$out" in *skipping*) ;; *) fail "opt-out message: $out" ;; esac
[ ! -e "$work/calls" ] || fail "opt-out ran psql"

# service-specs: probe the table, then load the specifications; policies are not touched.
reset
out="$(SERVICE_CATALOG_PSQL='psql tag-a?sslmode=disable' CONFIGURATOR_PSQL='psql tag-b' "$script" service-specs)"
case "$out" in *"service-specs loaded"*) ;; *) fail "service-specs summary: $out" ;; esac
grep -q 'FROM service_specifications' "$work/calls" || fail "table not probed"
grep -q 'tag-a?sslmode=disable' "$work/calls" || fail "the command was globbed or altered: $(cat "$work/calls")"
grep -q 'tag-b' "$work/calls" && fail "service-specs touched the configurator database"
grep -q "('CFS_HSI', 'High Speed Internet CFS'" "$work/sql" || fail "specification SQL not piped"
grep -q 'ON_ERROR_STOP=1' "$work/calls" || fail "ON_ERROR_STOP missing"

# policies.
reset
CONFIGURATOR_PSQL='psql tag-b' "$script" policies >/dev/null
grep -q 'FROM policies' "$work/calls" || fail "policies table not probed"
grep -q "'router-requires-access'" "$work/sql" || fail "policy SQL not piped"

# all: both targets; a target without its command variable is skipped, not an error.
reset
out="$(SERVICE_CATALOG_PSQL='psql tag-a' "$script" all)"
case "$out" in *"CONFIGURATOR_PSQL is not set, skipping policies"*) ;; *) fail "skip message: $out" ;; esac
grep -q 'CFS_HSI' "$work/sql" || fail "all did not load the specifications"
reset
SERVICE_CATALOG_PSQL='psql tag-a' CONFIGURATOR_PSQL='psql tag-b' "$script" all >/dev/null
grep -q 'CFS_HSI' "$work/sql" || fail "all did not load the specifications"
grep -q 'router-requires-access' "$work/sql" || fail "all did not load the policies"

# The wait: two failed probes (service not migrated yet), then success.
reset
STUB_PROBE_FAILS=2 CONFIGURATOR_PSQL='psql tag-b' "$script" policies >/dev/null
[ "$(cat "$work/probes")" = 3 ] || fail "probe retries: $(cat "$work/probes")"

# A table that never appears fails after the timeout, naming the variable.
reset
if err="$(STUB_PROBE_FAILS=99 SEED_TIMEOUT=0 CONFIGURATOR_PSQL='psql tag-b' "$script" policies 2>&1)"; then fail "unreachable table accepted"; fi
case "$err" in *"table policies not reachable"*CONFIGURATOR_PSQL*) ;; *) fail "timeout message: $err" ;; esac
[ ! -e "$work/sql" ] || fail "SQL ran against an unreachable table"

# A failing load fails the script.
reset
STUB_LOAD_FAIL=1 CONFIGURATOR_PSQL='psql tag-b' "$script" policies >/dev/null 2>&1 && fail "failed load accepted"

echo "seed-reference-data.test.sh: ok"
