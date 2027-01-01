#!/usr/bin/env bash
# Logical backup and restore of the per-service Postgres databases (docs/BACKUP_RESTORE.md).
#
#   pg-backup.sh backup  <dir>   dump every tmf_*_db database and the cluster globals into <dir>
#   pg-backup.sh verify  <dir>   check the checksums of a backup
#   pg-backup.sh restore <dir>   verify, then restore every dump found in <dir>
#
# Connection: the libpq environment (PGHOST, PGPORT, PGUSER, PGPASSWORD, PGSSLMODE...), user
# "postgres" by default. The client tools are run through the optional command prefix PG_EXEC, so
# the server's own version of them can be used, for example
#   PG_EXEC="docker exec -i -u postgres tmf-postgres" scripts/pg-backup.sh backup backups/2026-12-28
# (the prefix needs -i, restore feeds the dump to pg_restore on stdin, and -u postgres, because
# PGUSER does not cross into the container).
#
# Settings:
#   PG_DB_PATTERN    extended regex of the databases handled (default '^tmf_.*_db$')
#   RESTORE_REPLACE  1 = drop a target database that already holds objects (tables, views, sequences, functions, types, schemas) before restoring it;
#                    unset = refuse, and change nothing, when any target database holds objects
#   RESTORE_GLOBALS  1 = also replay globals.sql (roles) first; errors for roles that exist are
#                    expected and ignored. Needed on a new cluster, not on a restored volume.
#
# Each database is dumped as one consistent snapshot (pg_dump -Fc), but the databases are dumped
# one after the other: the backup is not one point in time across databases (see the runbook).
# The files are written with mode 600 (globals.sql holds role password hashes).

set -euo pipefail

PG_DB_PATTERN="${PG_DB_PATTERN:-^tmf_.*_db\$}"
export PGUSER="${PGUSER:-postgres}"
read -r -a pg_exec <<<"${PG_EXEC:-}"

die() { echo "pg-backup: $*" >&2; exit 1; }
usage() { echo "usage: ${0##*/} backup|verify|restore <dir>" >&2; exit 2; }

# pg runs a postgres client tool, through PG_EXEC when set.
pg() { "${pg_exec[@]}" "$@"; }
# sql runs one statement on the maintenance database and prints the bare result.
sql() { pg psql -X -A -t -q -v ON_ERROR_STOP=1 -d postgres -c "$1"; }
# dbsql runs one statement on database $1.
dbsql() { pg psql -X -A -t -q -v ON_ERROR_STOP=1 -d "$1" -c "$2"; }

list_databases() {
  sql "SELECT datname FROM pg_database WHERE datname ~ '${PG_DB_PATTERN//\'/\'\'}' ORDER BY 1"
}

# migration_version prints "<version>" or "<version> (dirty)" of golang-migrate's table, or "none".
migration_version() {
  local v
  if ! v="$(dbsql "$1" "SELECT version || CASE WHEN dirty THEN ' (dirty)' ELSE '' END FROM schema_migrations" 2>/dev/null)" || [ -z "$v" ]; then
    echo none
  else
    echo "$v"
  fi
}

# object_count prints how many user objects database $1 holds: tables, partitioned tables, views,
# materialized views, sequences and foreign tables (pg_class), functions and procedures (pg_proc),
# enum, composite, domain and range types (pg_type), and schemas other than public (pg_namespace),
# all outside the system schemas. Not counted on their own: array types, the row types of tables
# and multiranges, and the constructor functions PostgreSQL creates for a range or multirange type
# (a range type is one object). Those functions are found by their internal ('i') dependency on a
# type. The refclassid = 'pg_type' term of that exclusion is defensive: the only 'i'
# dependencies a pg_proc row has are on range and multirange types (checked by querying pg_depend
# on PostgreSQL 15.20, 16.6, 17.12 and 18.7, all the same), so no test can reach a function with
# an internal dependency on a non-type object; it only keeps the exclusion narrow. Re-check this
# on a new major version.
# Objects that belong to an extension are not counted, so a database that only has extensions
# installed still counts as empty. Not counted: large objects, publications, event triggers and
# other objects that live outside a schema.
object_count() {
  dbsql "$1" "SELECT (SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
      WHERE c.relkind IN ('r','p','v','m','S','f') AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname !~ '^pg_(toast|temp)'
      AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e'))
    + (SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
      WHERE n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname !~ '^pg_(toast|temp)'
      AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'e')
      AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_proc'::regclass AND d.objid = p.oid AND d.deptype = 'i' AND d.refclassid = 'pg_type'::regclass))
    + (SELECT count(*) FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
      WHERE (t.typtype IN ('e','d','r') OR (t.typtype = 'c' AND EXISTS (SELECT 1 FROM pg_class c WHERE c.oid = t.typrelid AND c.relkind = 'c')))
      AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname !~ '^pg_(toast|temp)'
      AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_type'::regclass AND d.objid = t.oid AND d.deptype = 'e'))
    + (SELECT count(*) FROM pg_namespace n
      WHERE n.nspname NOT IN ('public','pg_catalog','information_schema') AND n.nspname !~ '^pg_(toast|temp)'
      AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_namespace'::regclass AND d.objid = n.oid AND d.deptype = 'e'))"
}

do_backup() {
  local dir="$1" db n=0
  [ -e "$dir" ] && [ -n "$(ls -A "$dir")" ] && die "$dir exists and is not empty"
  mkdir -p "$dir"
  local dbs
  dbs="$(list_databases)"
  [ -n "$dbs" ] || die "no database matches $PG_DB_PATTERN"
  {
    echo "created_at: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
    echo "server_version: $(sql 'SHOW server_version')"
    echo "databases (migration version):"
  } >"$dir/manifest.txt"
  for db in $dbs; do
    pg pg_dump --format=custom --dbname="$db" >"$dir/$db.dump.partial"
    mv "$dir/$db.dump.partial" "$dir/$db.dump"
    echo "  $db: $(migration_version "$db")" >>"$dir/manifest.txt"
    echo "dumped $db"
    n=$((n + 1))
  done
  pg pg_dumpall --globals-only >"$dir/globals.sql"
  (cd "$dir" && sha256sum -- *.dump globals.sql manifest.txt >SHA256SUMS)
  chmod 600 "$dir"/*
  echo "backup complete: $n databases in $dir"
}

do_verify() {
  local dir="$1"
  [ -f "$dir/SHA256SUMS" ] || die "$dir/SHA256SUMS missing: not a backup directory"
  (cd "$dir" && sha256sum --check --quiet SHA256SUMS) || die "checksum mismatch in $dir"
  # A dump that SHA256SUMS does not list would be restored unchecked: refuse it.
  local f name
  for f in "$dir"/*.dump; do
    [ -e "$f" ] || continue
    name="$(basename "$f")"
    awk -v n="$name" '{ sub(/^[^ ]+  \*?/, ""); if ($0 == n) found = 1 } END { exit !found }' "$dir/SHA256SUMS" \
      || die "$name is not listed in $dir/SHA256SUMS: refusing an unchecked dump"
  done
  echo "verified: $dir"
}

do_restore() {
  local dir="$1" f db tables
  do_verify "$dir"
  local dumps=()
  for f in "$dir"/*.dump; do
    [ -e "$f" ] || die "no *.dump in $dir"
    dumps+=("$f")
  done
  # Preflight over every target before anything is changed.
  for f in "${dumps[@]}"; do
    db="$(basename "$f" .dump)"
    [[ "$db" =~ $PG_DB_PATTERN ]] || die "$db does not match $PG_DB_PATTERN"
    [[ "$db" =~ ^[A-Za-z0-9_]+$ ]] || die "$db is not a plain database name"
    if [ -n "$(sql "SELECT 1 FROM pg_database WHERE datname = '$db'")" ]; then
      tables="$(object_count "$db")"
      if [ "$tables" -gt 0 ] && [ "${RESTORE_REPLACE:-}" != 1 ]; then
        die "$db already holds $tables objects (tables, views, sequences, functions, types or schemas): refusing (RESTORE_REPLACE=1 drops it first)"
      fi
    fi
  done
  if [ "${RESTORE_GLOBALS:-}" = 1 ] && [ -f "$dir/globals.sql" ]; then
    # Roles that exist already make psql report an error: expected. Any other failure (psql
    # cannot connect, a statement fails for another reason) stops the restore.
    local gerr grc=0 other
    gerr="$(pg psql -X -q -d postgres <"$dir/globals.sql" 2>&1 >/dev/null)" || grc=$?
    [ "$grc" -eq 0 ] || die "replaying globals.sql failed (psql status $grc): $gerr"
    other="$(printf '%s\n' "$gerr" | grep 'ERROR' | grep -v 'already exists' || true)"
    [ -z "$other" ] || die "replaying globals.sql reported errors other than existing roles: $other"
    echo "globals replayed (roles that already existed were skipped)"
  fi
  for f in "${dumps[@]}"; do
    db="$(basename "$f" .dump)"
    if [ -n "$(sql "SELECT 1 FROM pg_database WHERE datname = '$db'")" ]; then
      tables="$(object_count "$db")"
      if [ "$tables" -gt 0 ]; then
        sql "DROP DATABASE \"$db\" WITH (FORCE)" >/dev/null
        sql "CREATE DATABASE \"$db\"" >/dev/null
      fi
    else
      sql "CREATE DATABASE \"$db\"" >/dev/null
    fi
    pg pg_restore --exit-on-error --single-transaction --dbname="$db" <"$f"
    dbsql "$db" "ANALYZE" >/dev/null
    echo "restored $db (migration version $(migration_version "$db"))"
  done
  echo "restore complete: ${#dumps[@]} databases from $dir"
}

[ $# -eq 2 ] || usage
case "$1" in
  backup) umask 077; do_backup "$2" ;;
  verify) do_verify "$2" ;;
  restore) do_restore "$2" ;;
  *) usage ;;
esac
