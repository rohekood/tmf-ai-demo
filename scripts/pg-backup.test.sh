#!/usr/bin/env bash
# Tests for pg-backup.sh (plain shell, no bats). The Postgres client tools are replaced by stubs
# on PATH that log every call; the real round trip is the runbook's drill (docs/BACKUP_RESTORE.md).
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/pg-backup.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0
stub="$tmp/stub"
mkdir -p "$stub/bin"
export STUB="$stub"

cat >"$stub/bin/psql" <<'SH'
#!/usr/bin/env bash
echo "psql $*" >>"$STUB/calls"
sqlcmd=""
while [ $# -gt 0 ]; do case "$1" in -c) sqlcmd="$2"; shift ;; -d) dbname="$2"; shift ;; esac; shift; done
case "$sqlcmd" in
  "") [ -f "$STUB/globals_err" ] && cat "$STUB/globals_err" >&2; [ -f "$STUB/globals_rc" ] && exit "$(cat "$STUB/globals_rc")"; exit 0 ;;
  *"FROM pg_database WHERE datname ~"*) cat "$STUB/dbs" ;;
  "SHOW server_version") echo 15.4 ;;
  *"FROM pg_database WHERE datname = '"*)
    name="${sqlcmd#*datname = \'}"; name="${name%\'}"
    grep -qx "$name" "$STUB/existing" 2>/dev/null && echo 1 ;;
  *"FROM pg_class"*) cat "$STUB/tables.$dbname" 2>/dev/null || echo 0 ;;
  *"FROM schema_migrations"*) [ -f "$STUB/nomigrations" ] && exit 1; echo 7 ;;
esac
exit 0
SH
cat >"$stub/bin/pg_dump" <<'SH'
#!/usr/bin/env bash
echo "pg_dump $*" >>"$STUB/calls"
echo "dump of $*"
SH
cat >"$stub/bin/pg_dumpall" <<'SH'
#!/usr/bin/env bash
echo "pg_dumpall $*" >>"$STUB/calls"
echo "-- globals"
SH
cat >"$stub/bin/pg_restore" <<'SH'
#!/usr/bin/env bash
echo "pg_restore $* <$(head -c 7 | tr -d '\n')" >>"$STUB/calls"
for a in "$@"; do case "$a" in --dbname=*) d="${a#--dbname=}"; grep -qx "$d" "$STUB/restore_fail" 2>/dev/null && exit 1 ;; esac; done
exit 0
SH
cat >"$stub/bin/wrap" <<'SH'
#!/usr/bin/env bash
echo "wrap $1" >>"$STUB/calls"
"$@"
SH
chmod +x "$stub"/bin/*
export PATH="$stub/bin:$PATH"

reset() { : >"$stub/calls"; printf 'tmf_a_db\ntmf_b_db\n' >"$stub/dbs"; : >"$stub/existing"; rm -f "$stub"/tables.* "$stub/nomigrations" "$stub/globals_err" "$stub/globals_rc" "$stub/restore_fail"; }
check() { # check <name> <condition exit code 0 = pass>
  if [ "$2" -eq 0 ]; then echo "ok: $1"; else echo "FAIL: $1"; failures=$((failures + 1)); fi
}
calls() { grep -c -- "$1" "$stub/calls"; }

# backup: dumps, globals, manifest, checksums, mode 600
reset
"$script" backup "$tmp/b1" >"$tmp/out" 2>&1; rc=$?
check "backup exits 0" "$rc"
if [ -f "$tmp/b1/tmf_a_db.dump" ] && [ -f "$tmp/b1/tmf_b_db.dump" ] && [ -f "$tmp/b1/globals.sql" ] && [ -f "$tmp/b1/SHA256SUMS" ]; then check "backup writes dumps, globals and checksums" 0; else check "backup writes dumps, globals and checksums" 1; fi
if grep -q 'tmf_a_db: 7' "$tmp/b1/manifest.txt" && grep -q 'server_version: 15.4' "$tmp/b1/manifest.txt"; then check "manifest lists the migration version and server version" 0; else check "manifest lists the migration version and server version" 1; fi
if [ "$(stat -c %a "$tmp/b1/tmf_a_db.dump")" = 600 ]; then check "backup files are mode 600" 0; else check "backup files are mode 600" 1; fi
if [ "$(calls 'pg_dump --format=custom')" -eq 2 ]; then check "one pg_dump per database" 0; else check "one pg_dump per database" 1; fi
"$script" verify "$tmp/b1" >/dev/null 2>&1
check "verify accepts an intact backup" $?

# backup refuses a non-empty directory and a missing match; manifest says none without schema_migrations
reset
"$script" backup "$tmp/b1" >/dev/null 2>&1
check "backup refuses a non-empty directory" $((! $? ))
: >"$stub/dbs"
"$script" backup "$tmp/b2" >/dev/null 2>&1
check "backup fails when no database matches" $((! $? ))
reset; touch "$stub/nomigrations"
"$script" backup "$tmp/b3" >/dev/null 2>&1
if grep -q 'tmf_a_db: none' "$tmp/b3/manifest.txt"; then check "manifest says none for a database without schema_migrations" 0; else check "manifest says none for a database without schema_migrations" 1; fi

# verify detects tampering and a missing manifest
echo tamper >>"$tmp/b1/tmf_a_db.dump"
"$script" verify "$tmp/b1" >/dev/null 2>&1
check "verify fails on a modified dump" $((! $? ))
"$script" verify "$tmp/nothing" >/dev/null 2>&1
check "verify fails on a directory that is no backup" $((! $? ))

# restore into an empty cluster: create then restore, then ANALYZE
reset
"$script" backup "$tmp/r1" >/dev/null 2>&1
: >"$stub/calls"
"$script" restore "$tmp/r1" >"$tmp/out" 2>&1; rc=$?
check "restore into an empty cluster exits 0" "$rc"
if [ "$(calls 'CREATE DATABASE')" -eq 2 ] && [ "$(calls 'pg_restore --exit-on-error --single-transaction --dbname=tmf_a_db')" -eq 1 ] && [ "$(calls 'ANALYZE')" -eq 2 ]; then check "restore creates, restores in one transaction and analyzes each database" 0; else check "restore creates, restores in one transaction and analyzes each database" 1; fi
if [ "$(calls 'DROP DATABASE')" -eq 0 ] && [ "$(calls 'globals.sql')" -eq 0 ]; then check "restore drops nothing and skips globals by default" 0; else check "restore drops nothing and skips globals by default" 1; fi
if grep -q 'restored tmf_a_db (migration version 7)' "$tmp/out"; then check "restore reports the migration version" 0; else check "restore reports the migration version" 1; fi

# restore reuses an existing empty database
reset; echo tmf_a_db >"$stub/existing"
"$script" backup "$tmp/r2" >/dev/null 2>&1; : >"$stub/calls"
"$script" restore "$tmp/r2" >/dev/null 2>&1
if [ "$(calls 'CREATE DATABASE')" -eq 1 ] && [ "$(calls 'DROP DATABASE')" -eq 0 ]; then check "restore reuses an empty existing database" 0; else check "restore reuses an empty existing database" 1; fi

# restore refuses a populated database and changes nothing; RESTORE_REPLACE drops it
echo 12 >"$stub/tables.tmf_b_db"; printf 'tmf_a_db\ntmf_b_db\n' >"$stub/existing"; : >"$stub/calls"
"$script" restore "$tmp/r2" >"$tmp/out" 2>&1
rc=$?
check "restore refuses a populated database" $((! rc))
if [ "$(calls 'CREATE DATABASE')" -eq 0 ] && [ "$(calls 'DROP DATABASE')" -eq 0 ] && [ "$(calls pg_restore)" -eq 0 ]; then check "a refused restore changes nothing" 0; else check "a refused restore changes nothing" 1; fi
if grep -q 'tmf_b_db already holds 12 objects' "$tmp/out"; then check "the refusal names the database" 0; else check "the refusal names the database" 1; fi
: >"$stub/calls"
RESTORE_REPLACE=1 "$script" restore "$tmp/r2" >/dev/null 2>&1
if [ "$(calls 'DROP DATABASE "tmf_b_db" WITH (FORCE)')" -eq 1 ] && [ "$(calls 'DROP DATABASE "tmf_a_db"')" -eq 0 ] && [ "$(calls 'pg_restore')" -eq 2 ]; then check "RESTORE_REPLACE=1 drops only the populated database" 0; else check "RESTORE_REPLACE=1 drops only the populated database" 1; fi

# the populated check counts relations (views, sequences...) and functions, not only tables:
# the stub answers the one pg_class/pg_proc query, so assert on the query text the script sends
reset; echo tmf_a_db >"$stub/existing"
"$script" backup "$tmp/r3" >/dev/null 2>&1; : >"$stub/calls"
"$script" restore "$tmp/r3" >/dev/null 2>&1
for kind in "'v'" "'m'" "'S'" "FROM pg_proc" "FROM pg_type" "FROM pg_namespace"; do
  if grep -q 'pg_class' < <(tr '\n' ' ' <"$stub/calls" | grep -F -- "$kind"); then check "populated check query covers $kind" 0; else check "populated check query covers $kind" 1; fi
done
# a database holding only a view, sequence or function is refused without RESTORE_REPLACE=1
reset; echo tmf_a_db >"$stub/existing"; echo 3 >"$stub/tables.tmf_a_db"
: >"$stub/calls"
"$script" restore "$tmp/r3" >"$tmp/out" 2>&1
check "a database holding only views, sequences or functions is refused" $((! $? ))
if grep -q 'tmf_a_db already holds 3 objects' "$tmp/out" && [ "$(calls pg_restore)" -eq 0 ] && [ "$(calls 'DROP DATABASE')" -eq 0 ]; then check "that refusal changes nothing" 0; else check "that refusal changes nothing" 1; fi
RESTORE_REPLACE=1 "$script" restore "$tmp/r3" >/dev/null 2>&1
check "RESTORE_REPLACE=1 restores over it" $?

# a restore that stops midway: earlier databases stay restored, the failing one is left empty,
# later ones are skipped; a rerun refuses the populated earlier ones unless RESTORE_REPLACE=1
reset; printf 'tmf_a_db
tmf_b_db
tmf_c_db
' >"$stub/dbs"
"$script" backup "$tmp/m1" >/dev/null 2>&1
echo tmf_b_db >"$stub/restore_fail"; : >"$stub/calls"
"$script" restore "$tmp/m1" >"$tmp/out" 2>&1
check "a restore whose pg_restore fails exits non-zero" $((! $? ))
if [ "$(calls 'pg_restore.*--dbname=tmf_a_db')" -eq 1 ] && [ "$(calls 'pg_restore.*--dbname=tmf_c_db')" -eq 0 ] && [ "$(calls 'CREATE DATABASE "tmf_c_db"')" -eq 0 ]; then check "databases after the failing one are skipped" 0; else check "databases after the failing one are skipped" 1; fi
if grep -q 'restored tmf_a_db' "$tmp/out" && ! grep -q 'restored tmf_b_db' "$tmp/out"; then check "only the databases before the failure are reported restored" 0; else check "only the databases before the failure are reported restored" 1; fi
# state after the failure: a and b exist, a is populated, b is empty (single transaction rolled back)
printf 'tmf_a_db
tmf_b_db
' >"$stub/existing"; echo 9 >"$stub/tables.tmf_a_db"; rm -f "$stub/restore_fail"; : >"$stub/calls"
"$script" restore "$tmp/m1" >"$tmp/out" 2>&1
check "a rerun refuses the populated earlier database" $((! $? ))
if grep -q 'tmf_a_db already holds 9 objects' "$tmp/out" && [ "$(calls pg_restore)" -eq 0 ]; then check "the refused rerun changes nothing" 0; else check "the refused rerun changes nothing" 1; fi
RESTORE_REPLACE=1 "$script" restore "$tmp/m1" >"$tmp/out" 2>&1
check "a rerun with RESTORE_REPLACE=1 completes" $?
if [ "$(calls 'DROP DATABASE "tmf_a_db"')" -eq 1 ] && [ "$(calls 'pg_restore')" -eq 3 ]; then check "the rerun redoes the earlier database and restores the rest" 0; else check "the rerun redoes the earlier database and restores the rest" 1; fi

# globals on request, PG_EXEC prefix, bad dump names, usage
reset; : >"$stub/calls"
RESTORE_GLOBALS=1 "$script" restore "$tmp/r2" >/dev/null 2>&1
if [ "$(calls 'psql -X -q -d postgres')" -eq 1 ]; then check "RESTORE_GLOBALS=1 replays globals.sql" 0; else check "RESTORE_GLOBALS=1 replays globals.sql" 1; fi
# globals: existing roles are tolerated, a failed psql or another error is not
reset; echo 'psql:globals.sql:3: ERROR:  role "app" already exists' >"$stub/globals_err"
RESTORE_GLOBALS=1 "$script" restore "$tmp/r2" >"$tmp/out" 2>&1
check "RESTORE_GLOBALS=1 tolerates roles that already exist" $?
reset; echo 'psql: error: connection to server failed' >"$stub/globals_err"; echo 2 >"$stub/globals_rc"; : >"$stub/calls"
RESTORE_GLOBALS=1 "$script" restore "$tmp/r2" >"$tmp/out" 2>&1
check "RESTORE_GLOBALS=1 fails when psql fails" $((! $? ))
if ! grep -q 'globals replayed' "$tmp/out" && grep -q 'psql status 2' "$tmp/out" && [ "$(calls pg_restore)" -eq 0 ]; then check "a failed globals replay is not reported as replayed and restores nothing" 0; else check "a failed globals replay is not reported as replayed and restores nothing" 1; fi
reset; echo 'psql:globals.sql:9: ERROR:  syntax error at or near "x"' >"$stub/globals_err"
RESTORE_GLOBALS=1 "$script" restore "$tmp/r2" >"$tmp/out" 2>&1
check "RESTORE_GLOBALS=1 fails on an error other than an existing role" $((! $? ))
reset; : >"$stub/calls"
PG_EXEC="wrap" "$script" backup "$tmp/b4" >/dev/null 2>&1
if [ "$(calls '^wrap ')" -gt 4 ]; then check "PG_EXEC prefixes every client call" 0; else check "PG_EXEC prefixes every client call" 1; fi
reset; mkdir "$tmp/bad"; echo x >"$tmp/bad/evil.dump"; (cd "$tmp/bad" && sha256sum evil.dump >SHA256SUMS)
"$script" restore "$tmp/bad" >/dev/null 2>&1
check "restore refuses a dump whose name does not match the pattern" $((! $? ))
mkdir "$tmp/bad2"; echo x >"$tmp/bad2/tmf_x\"y_db.dump"; (cd "$tmp/bad2" && sha256sum -- *.dump >SHA256SUMS)
"$script" restore "$tmp/bad2" >/dev/null 2>&1
check "restore refuses a dump name with quotes" $((! $? ))
# a dump that SHA256SUMS does not list is refused by verify and restore
reset
"$script" backup "$tmp/u1" >/dev/null 2>&1
echo extra >"$tmp/u1/tmf_zzz_db.dump"
"$script" verify "$tmp/u1" >"$tmp/out" 2>&1
check "verify refuses a dump that is not in SHA256SUMS" $((! $? ))
grep -q 'tmf_zzz_db.dump is not listed' "$tmp/out"; check "the refusal names the unlisted dump" $?
: >"$stub/calls"
"$script" restore "$tmp/u1" >/dev/null 2>&1
check "restore refuses a dump that is not in SHA256SUMS" $((! $? ))
if [ "$(calls pg_restore)" -eq 0 ] && [ "$(calls 'CREATE DATABASE')" -eq 0 ]; then check "an unlisted dump changes nothing" 0; else check "an unlisted dump changes nothing" 1; fi
mkdir "$tmp/empty"; (cd "$tmp/empty" && : >SHA256SUMS)
"$script" restore "$tmp/empty" >/dev/null 2>&1
check "restore refuses a backup with no dumps" $((! $? ))
"$script" >/dev/null 2>&1; [ $? -eq 2 ]; check "usage without arguments exits 2" $?
"$script" bogus x >/dev/null 2>&1; [ $? -eq 2 ]; check "usage with an unknown command exits 2" $?

# --- object_count against a real Postgres (docker). CI (CI=true) must run this: no docker fails there.
pg_image="postgres:16.6"
if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
  if [ "${CI:-}" = true ]; then check "real Postgres case needs docker in CI" 1; else echo "SKIP: real Postgres object_count case (docker is not available)"; fi
else
  cid="$(docker run -d --rm -e POSTGRES_PASSWORD=pw "$pg_image" 2>"$tmp/docker.err")" || { cat "$tmp/docker.err"; cid=""; }
  if [ -z "$cid" ]; then check "real Postgres container started" 1; else
    trap 'docker rm -f "$cid" >/dev/null 2>&1; rm -rf "$tmp"' EXIT
    ready=1
    for _ in $(seq 1 60); do
      # the entrypoint restarts the server after initdb: ready = two consecutive answers over TCP
      if docker exec "$cid" pg_isready -h 127.0.0.1 -U postgres >/dev/null 2>&1 && docker exec -u postgres "$cid" psql -X -q -h 127.0.0.1 -c 'SELECT 1' >/dev/null 2>&1; then ready=0; break; fi
      sleep 1
    done
    check "real Postgres is ready" $ready
    if [ "$ready" -eq 0 ]; then
      export PATH="${PATH#"$stub/bin:"}" # the real client tools, through the container
      rpsql() { docker exec -i -u postgres "$cid" psql -X -q -v ON_ERROR_STOP=1 -h 127.0.0.1 "$@"; }
      count_of() { # count_of <name> <setup sql>: object_count of a fresh database
        rpsql -d postgres -c "CREATE DATABASE $1" >/dev/null || { echo x; return; }
        if [ -n "$2" ]; then rpsql -d "$1" -c "$2" >/dev/null || { echo x; return; }; fi
        PGHOST=127.0.0.1 PG_EXEC="docker exec -i -u postgres $cid" bash -c 'source <(sed -n "/^object_count()/,/^}/p;/^dbsql()/p;/^pg()/p" "$0"); read -r -a pg_exec <<<"$PG_EXEC"; object_count "$1"' "$script" "$1"
      }
      expect() { # expect <name> <setup sql> <zero|positive>
        local n; n="$(count_of "$1" "$2")"
        if [ "$3" = zero ]; then [ "$n" = 0 ]; else [[ "$n" =~ ^[0-9]+$ ]] && [ "$n" -gt 0 ]; fi
        check "real object_count of a $1 database is $3 (got $n)" $?
      }
      expect_count() { # expect_count <name> <setup sql> <exact count>: the reported N must be accurate
        local n; n="$(count_of "$1" "$2")"
        [ "$n" = "$3" ]
        check "real object_count of a $1 database is exactly $3 (got $n)" $?
      }
      # a custom extension that owns its own schema and one object of every kind object_count counts
      ext_dir="$(docker exec "$cid" sh -c 'echo "$(pg_config --sharedir)/extension"')"
      docker exec -i "$cid" sh -c "cat > $ext_dir/tmfext.control" <<'CTL'
comment = 'object_count test extension'
default_version = '1.0'
relocatable = false
CTL
      docker exec -i "$cid" sh -c "cat > $ext_dir/tmfext--1.0.sql" <<'SQL'
CREATE SCHEMA tmfext_schema;
CREATE TABLE tmfext_schema.t (id int);
CREATE VIEW tmfext_schema.v AS SELECT 1;
CREATE SEQUENCE tmfext_schema.s;
CREATE FUNCTION tmfext_schema.f() RETURNS int LANGUAGE sql AS 'SELECT 1';
CREATE TYPE tmfext_schema.e AS ENUM ('a');
CREATE TYPE tmfext_schema.c AS (a int);
CREATE DOMAIN tmfext_schema.d AS int;
CREATE TYPE tmfext_schema.r AS RANGE (subtype = int);
SQL
      expect empty_db "" zero
      expect view_only "CREATE VIEW v AS SELECT 1" positive
      expect matview_only "CREATE MATERIALIZED VIEW m AS SELECT 1" positive
      expect sequence_only "CREATE SEQUENCE s" positive
      expect function_only "CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'" positive
      expect enum_only "CREATE TYPE e AS ENUM ('a')" positive
      expect composite_only "CREATE TYPE c AS (a int)" positive
      expect domain_only "CREATE DOMAIN d AS int" positive
      expect range_only "CREATE TYPE r AS RANGE (subtype = int)" positive
      # a range type is 1 object: its constructor functions (and the multirange's) are not counted on top
      expect_count range_exact "CREATE TYPE r AS RANGE (subtype = int)" 1
      expect_count range_and_function "CREATE TYPE r AS RANGE (subtype = int); CREATE FUNCTION f() RETURNS int LANGUAGE sql AS 'SELECT 1'" 2
      # user functions that take and/or return the range type carry a normal (n) dependency on it and must still be counted
      expect_count range_fn_takes_and_returns "CREATE TYPE r AS RANGE (subtype = int); CREATE FUNCTION g(x r) RETURNS r LANGUAGE sql AS 'SELECT x'" 2
      expect_count range_fn_takes_only "CREATE TYPE r AS RANGE (subtype = int); CREATE FUNCTION g(x r) RETURNS int LANGUAGE sql AS 'SELECT 1'" 2
      expect schema_only "CREATE SCHEMA extra" positive
      expect table_only "CREATE TABLE t (id int)" positive
      expect extension_only "CREATE EXTENSION pgcrypto; CREATE EXTENSION hstore; CREATE EXTENSION cube; CREATE EXTENSION earthdistance" zero
      expect extension_own_schema "CREATE EXTENSION tmfext" zero
    fi
    docker rm -f "$cid" >/dev/null 2>&1
  fi
fi

if [ "$failures" -ne 0 ]; then echo "$failures failed"; exit 1; fi
echo "all pg-backup tests passed"
