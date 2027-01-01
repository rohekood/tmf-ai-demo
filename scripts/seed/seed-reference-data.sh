#!/usr/bin/env bash
# Loads reference data that is not catalog content reachable through an API into a service's
# database, idempotently. Migrations are schema only: this is how an operator (and the compose
# stack) loads it.
#
# Usage: seed-reference-data.sh service-specs | policies | all
#   service-specs  the service catalog specifications CFS_HSI, RFS_GPON and RFS_CPE, with the
#                  CFS_HSI -> RFS_GPON relationship (service-specs.sql). Needs SERVICE_CATALOG_PSQL.
#   policies       the three Product Configurator policies (product-configurator-policies.sql).
#                  Needs CONFIGURATOR_PSQL.
#   all            both (a target whose PSQL variable is unset is skipped with a message).
#
# Environment: SERVICE_CATALOG_PSQL and CONFIGURATOR_PSQL, the command that opens psql on the
# service catalog database (tmf_service_catalog_db) and on the configurator database
# (tmf_configurator_db), for example
#   SERVICE_CATALOG_PSQL='docker compose exec -T postgres psql -U postgres -d tmf_service_catalog_db'
#   SERVICE_CATALOG_PSQL='psql postgres://user:pass@host:5432/tmf_service_catalog_db?sslmode=require'
# The command is split on spaces (no quoting inside it). The SQL goes in on stdin with
# ON_ERROR_STOP, so a failure exits non-zero.
# SEED_TIMEOUT seconds to wait for the service to have migrated its database to its newest schema
# version, not dirty (default 120). The seed needs the whole schema, audit triggers included, so a
# run between two migrations is refused until the service has finished.
# SEED_REFERENCE_DATA=false skips everything and exits 0.
#
# Idempotent and safe on a database that already has the rows: nothing is overwritten (ON CONFLICT
# DO NOTHING). Never run it on a schedule: a row an operator deleted would come back.
set -euo pipefail

usage() { echo "usage: $0 service-specs|policies|all" >&2; exit 2; }
[ $# -eq 1 ] || usage
case "$1" in service-specs | policies | all) ;; *) usage ;; esac

if [ "${SEED_REFERENCE_DATA:-true}" = "false" ]; then
  echo "seed-reference-data: SEED_REFERENCE_DATA=false, skipping"
  exit 0
fi

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
timeout="${SEED_TIMEOUT:-120}"

# The newest migration number of each service (the highest NNNN_*.up.sql under
# services/service-catalog/internal/adapter/repository/migrations and
# services/product-configurator/internal/infrastructure/postgres/migrations). Raise it with every
# new migration: seed-reference-data.test.sh fails when it is not equal to the newest file.
SERVICE_CATALOG_SCHEMA_VERSION=7
CONFIGURATOR_SCHEMA_VERSION=3

# load <name> <psql-command> <variable-name> <sql-file> <schema-version>
load() {
  local name="$1" cmd="$2" var="$3" file="$4" version="$5" deadline psql_cmd state=""
  if [ -z "$cmd" ]; then
    echo "seed-reference-data: $var is not set, skipping $name"
    return 0
  fi
  read -ra psql_cmd <<<"$cmd"
  # The service migrates its database at start (migrate.Up): wait until the newest migration is
  # applied and not dirty, so the seed does not run on a half-migrated schema (no audit triggers
  # yet, a column still to come).
  # By design an absent schema_migrations table (service not yet started) fails the probe under
  # ON_ERROR_STOP and reports as 'unreachable: ERROR: relation "schema_migrations" does not exist'; an
  # empty table reports 'no version row'. Verified against postgres:16 (absent, empty, ready, version 5,
  # version 7 (dirty)); the offline test only pins the SQL text.
  deadline=$((SECONDS + timeout))
  until [ "$state" = "ready" ]; do
    state="$("${psql_cmd[@]}" -qAt -v ON_ERROR_STOP=1 \
      -c "SELECT COALESCE((SELECT CASE WHEN version >= $version AND NOT dirty THEN 'ready' ELSE 'version ' || version || CASE WHEN dirty THEN ' (dirty)' ELSE '' END END FROM schema_migrations LIMIT 1), 'no version row')" 2>&1)" || state="unreachable: $state"
    [ "$state" = "ready" ] && break
    [ "$SECONDS" -lt "$deadline" ] || { echo "seed-reference-data: $name: database not migrated to version $version after ${timeout}s (schema_migrations: $state; is the service started, is $var right?)" >&2; return 1; }
    sleep 2
  done
  "${psql_cmd[@]}" -q -v ON_ERROR_STOP=1 <"$here/$file" >/dev/null
  echo "seed-reference-data: $name loaded ($file)"
}

case "$1" in service-specs | all)
  load service-specs "${SERVICE_CATALOG_PSQL:-}" SERVICE_CATALOG_PSQL service-specs.sql "$SERVICE_CATALOG_SCHEMA_VERSION"
  ;;
esac
case "$1" in policies | all)
  load policies "${CONFIGURATOR_PSQL:-}" CONFIGURATOR_PSQL product-configurator-policies.sql "$CONFIGURATOR_SCHEMA_VERSION"
  ;;
esac
