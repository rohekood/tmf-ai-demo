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
  *"FROM pg_tables"*) cat "$STUB/tables.$dbname" 2>/dev/null || echo 0 ;;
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
SH
cat >"$stub/bin/wrap" <<'SH'
#!/usr/bin/env bash
echo "wrap $1" >>"$STUB/calls"
"$@"
SH
chmod +x "$stub"/bin/*
export PATH="$stub/bin:$PATH"

reset() { : >"$stub/calls"; printf 'tmf_a_db\ntmf_b_db\n' >"$stub/dbs"; : >"$stub/existing"; rm -f "$stub"/tables.* "$stub/nomigrations" "$stub/globals_err" "$stub/globals_rc"; }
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
if grep -q 'tmf_b_db already holds 12 tables' "$tmp/out"; then check "the refusal names the database" 0; else check "the refusal names the database" 1; fi
: >"$stub/calls"
RESTORE_REPLACE=1 "$script" restore "$tmp/r2" >/dev/null 2>&1
if [ "$(calls 'DROP DATABASE "tmf_b_db" WITH (FORCE)')" -eq 1 ] && [ "$(calls 'DROP DATABASE "tmf_a_db"')" -eq 0 ] && [ "$(calls 'pg_restore')" -eq 2 ]; then check "RESTORE_REPLACE=1 drops only the populated database" 0; else check "RESTORE_REPLACE=1 drops only the populated database" 1; fi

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

if [ "$failures" -ne 0 ]; then echo "$failures failed"; exit 1; fi
echo "all pg-backup tests passed"
