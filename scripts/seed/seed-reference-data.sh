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
# SEED_TIMEOUT seconds to wait for the service to have migrated its database (default 120).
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

# load <name> <psql-command> <variable-name> <sql-file> <probe-table>
load() {
  local name="$1" cmd="$2" var="$3" file="$4" table="$5" deadline psql_cmd
  if [ -z "$cmd" ]; then
    echo "seed-reference-data: $var is not set, skipping $name"
    return 0
  fi
  read -ra psql_cmd <<<"$cmd"
  # The service creates its tables at start (migrate.Up): wait for the table, so a seed run right
  # after the service started does not fail on a missing relation.
  deadline=$((SECONDS + timeout))
  until "${psql_cmd[@]}" -qAt -v ON_ERROR_STOP=1 -c "SELECT 1 FROM $table LIMIT 1" >/dev/null 2>&1; do
    [ "$SECONDS" -lt "$deadline" ] || { echo "seed-reference-data: $name: table $table not reachable (is the service migrated, is $var right?)" >&2; return 1; }
    sleep 2
  done
  "${psql_cmd[@]}" -q -v ON_ERROR_STOP=1 <"$here/$file" >/dev/null
  echo "seed-reference-data: $name loaded ($file)"
}

case "$1" in service-specs | all)
  load service-specs "${SERVICE_CATALOG_PSQL:-}" SERVICE_CATALOG_PSQL service-specs.sql service_specifications
  ;;
esac
case "$1" in policies | all)
  load policies "${CONFIGURATOR_PSQL:-}" CONFIGURATOR_PSQL product-configurator-policies.sql policies
  ;;
esac
