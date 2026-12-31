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
# A probe (-c) fails the first STUB_PROBE_FAILS times, then answers STUB_PROBE_STATE (default
# "ready"; the real query answers "version N" while the schema is behind). Anything else records stdin.
echo "$*" >>"$STUB_DIR/calls"
case " $* " in
  *" -c "*)
    n=$(($(cat "$STUB_DIR/probes" 2>/dev/null || echo 0) + 1)); echo "$n" >"$STUB_DIR/probes"
    [ "$n" -gt "${STUB_PROBE_FAILS:-0}" ] || exit 2
    echo "${STUB_PROBE_STATE:-ready}" ;;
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
grep -q 'FROM schema_migrations' "$work/calls" || fail "schema version not probed"
grep -q 'version >= 7 AND NOT dirty' "$work/calls" || fail "service catalog probe is not for version 7: $(cat "$work/calls")"
grep -q 'tag-a?sslmode=disable' "$work/calls" || fail "the command was globbed or altered: $(cat "$work/calls")"
grep -q 'tag-b' "$work/calls" && fail "service-specs touched the configurator database"
grep -q "('CFS_HSI', 'High Speed Internet CFS'" "$work/sql" || fail "specification SQL not piped"
grep -q 'ON_ERROR_STOP=1' "$work/calls" || fail "ON_ERROR_STOP missing"

# policies.
reset
CONFIGURATOR_PSQL='psql tag-b' "$script" policies >/dev/null
grep -q 'version >= 3 AND NOT dirty' "$work/calls" || fail "configurator probe is not for version 3: $(cat "$work/calls")"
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

# A schema that never gets there fails after the timeout, naming the version, the state and the variable.
reset
if err="$(STUB_PROBE_FAILS=99 SEED_TIMEOUT=0 CONFIGURATOR_PSQL='psql tag-b' "$script" policies 2>&1)"; then fail "unreachable database accepted"; fi
case "$err" in *"not migrated to version 3"*unreachable*CONFIGURATOR_PSQL*) ;; *) fail "timeout message: $err" ;; esac
[ ! -e "$work/sql" ] || fail "SQL ran against an unreachable database"
reset
if err="$(STUB_PROBE_STATE='version 2' SEED_TIMEOUT=0 SERVICE_CATALOG_PSQL='psql tag-a' "$script" service-specs 2>&1)"; then fail "half-migrated schema accepted"; fi
case "$err" in *"not migrated to version 7"*"version 2"*SERVICE_CATALOG_PSQL*) ;; *) fail "behind message: $err" ;; esac
[ ! -e "$work/sql" ] || fail "SQL ran on a half-migrated schema"
reset
if err="$(STUB_PROBE_STATE='version 7 (dirty)' SEED_TIMEOUT=0 SERVICE_CATALOG_PSQL='psql tag-a' "$script" service-specs 2>&1)"; then fail "dirty schema accepted"; fi
case "$err" in *"(dirty)"*) ;; *) fail "dirty message: $err" ;; esac

# A schema_migrations table without a row answers 'no version row' (the probe's COALESCE), never an empty state.
grep -q "COALESCE((SELECT CASE WHEN version >= 7 AND NOT dirty.*FROM schema_migrations LIMIT 1), 'no version row')" "$work/calls" || fail "probe has no no-version-row fallback: $(cat "$work/calls")"
reset
if err="$(STUB_PROBE_STATE='no version row' SEED_TIMEOUT=0 SERVICE_CATALOG_PSQL='psql tag-a' "$script" service-specs 2>&1)"; then fail "empty schema_migrations accepted"; fi
case "$err" in *"schema_migrations: no version row;"*) ;; *) fail "no-row message: $err" ;; esac

# The version constants cannot drift from the migrations: each equals the newest migration file.
newest() {
  local f n best=0
  for f in "$1"/*.up.sql; do
    n="$(basename "$f")"; n=$((10#${n%%_*}))
    [ "$n" -le "$best" ] || best="$n"
  done
  [ "$best" -gt 0 ] && echo "$best"
}
repo="$(cd "$here/../.." && pwd)"
constant() { sed -n "s/^$1=\([0-9][0-9]*\)\$/\1/p" "$script"; }
want="$(newest "$repo/services/service-catalog/internal/adapter/repository/migrations")"
[ -n "$want" ] || fail "no service catalog migrations found"
[ "$(constant SERVICE_CATALOG_SCHEMA_VERSION)" = "$want" ] || fail "SERVICE_CATALOG_SCHEMA_VERSION=$(constant SERVICE_CATALOG_SCHEMA_VERSION) but the newest migration is $want: raise it in seed-reference-data.sh"
want="$(newest "$repo/services/product-configurator/internal/infrastructure/postgres/migrations")"
[ -n "$want" ] || fail "no configurator migrations found"
[ "$(constant CONFIGURATOR_SCHEMA_VERSION)" = "$want" ] || fail "CONFIGURATOR_SCHEMA_VERSION=$(constant CONFIGURATOR_SCHEMA_VERSION) but the newest migration is $want: raise it in seed-reference-data.sh"

# A failing load fails the script.
reset
STUB_LOAD_FAIL=1 CONFIGURATOR_PSQL='psql tag-b' "$script" policies >/dev/null 2>&1 && fail "failed load accepted"

echo "seed-reference-data.test.sh: ok"
