#!/usr/bin/env bash
# Loads one street-level coverage entry into the Geographic Address gazetteer (the
# gazetteer_ranges table of tmf_geo_address_db): the zone and access technology offered along a
# street of a city, on the whole street or on a range of house numbers. This is the platform
# operator's tool: the service only reads the gazetteer, and there is no public write path (no
# HTTP or RabbitMQ API writes it; see services/geo-address/docs/ARCHITECTURE.md s.1).
#
# Usage: seed-gazetteer.sh <city> <street> --zone ZONE --technology TECH [--from N --to N]
#                          [--parity all|odd|even]
#        seed-gazetteer.sh <city> <street> --delete [--from N --to N] [--parity all|odd|even]
#   --zone, --technology  what a qualification of an address in the entry answers
#   --from, --to          the house numbers the entry covers, inclusive, both or neither; without
#                         them the entry covers the whole street
#   --parity              only the odd or only the even numbers of the range (default all; odd
#                         and even need --from and --to)
#   --delete              remove the entry with that city, street, range and parity
# An entry is identified by city and street (compared without regard to case or extra blanks),
# parity and range: loading it again replaces its zone and technology. Where entries overlap the
# narrowest one wins. An address with no entry is answered by the service's fallback
# (GEO_GAZETTEER_STRICT). To load many entries, run the script once per entry.
#
# Environment: GAZETTEER_PSQL, the command that opens psql on the geo-address database (default:
# docker compose exec -T postgres psql -U postgres -d tmf_geo_address_db). The values are passed
# as psql variables and quoted by psql (:'name'), never spliced into the SQL text.
# GAZETTEER_OPERATOR, the person making the change (default: the login of the user running the
# script): it is set as app.current_user for the one transaction of the write, so
# audit.logged_actions attributes the coverage change to that person, not to the database login.
set -euo pipefail

usage() {
  echo "usage: $0 <city> <street> --zone ZONE --technology TECH [--from N --to N] [--parity all|odd|even]" >&2
  echo "       $0 <city> <street> --delete [--from N --to N] [--parity all|odd|even]" >&2
  exit 2
}
bad() { echo "seed-gazetteer: $*" >&2; exit 2; }

[ $# -ge 2 ] || usage
city="$1" street="$2"; shift 2
if [ -z "${city// }" ] || [ "${city#-}" != "$city" ] || [ -z "${street// }" ] || [ "${street#-}" != "$street" ]; then usage; fi
zone="" tech="" from="" to="" parity="all" delete=""
while [ $# -gt 0 ]; do
  case "$1" in
    --delete) delete=1; shift; continue ;;
    --zone|--technology|--from|--to|--parity) [ $# -ge 2 ] || usage ;;
    *) usage ;;
  esac
  case "$1" in
    --zone) zone="$2" ;;
    --technology) tech="$2" ;;
    --from) from="$2" ;;
    --to) to="$2" ;;
    --parity) parity="$2" ;;
  esac
  shift 2
done
[[ -z "$from" || "$from" =~ ^[0-9]{1,9}$ ]] || bad "--from must be a whole number >= 0 (at most 9 digits)"
[[ -z "$to" || "$to" =~ ^[0-9]{1,9}$ ]] || bad "--to must be a whole number >= 0 (at most 9 digits)"
[ -n "$from" ] || [ -z "$to" ] || bad "--to needs --from"
[ -z "$from" ] || [ -n "$to" ] || bad "--from needs --to"
[ -z "$from" ] || [ "$((10#$from))" -le "$((10#$to))" ] || bad "--from must not be greater than --to"
case "$parity" in all) ;; odd|even) [ -n "$from" ] || bad "--parity $parity needs --from and --to" ;; *) bad "--parity must be all, odd or even" ;; esac
if [ -z "$delete" ]; then
  if [ -z "$zone" ] || [ -z "$tech" ]; then bad "--zone and --technology are required"; fi
elif [ -n "$zone$tech" ]; then
  bad "--delete takes no --zone or --technology"
fi

# shellcheck disable=SC2206 # GAZETTEER_PSQL is a command line, split on purpose
psql_cmd=(${GAZETTEER_PSQL:-docker compose exec -T postgres psql -U postgres -d tmf_geo_address_db})
operator="${GAZETTEER_OPERATOR:-$(id -un)}"
[ -n "${operator// }" ] || bad "GAZETTEER_OPERATOR must not be blank"
vars=(-v "city=$city" -v "street=$street" -v "from=$from" -v "to=$to" -v "parity=$parity" -v "operator=$operator")

# An empty bound is NULL (the whole street). RETURNING hands back what the row holds afterwards;
# -qAt: quiet, unaligned, tuples only, so the one output line is zone|technology (or the id of
# the deleted row). The write runs in one transaction whose first statement sets the audit user
# (what the services do, POSTGRES_STANDARDS.md s.5); \gset consumes that statement's output.
if [ -n "$delete" ]; then
  row="$("${psql_cmd[@]}" -qAt -v ON_ERROR_STOP=1 "${vars[@]}" <<'SQL'
BEGIN;
SELECT set_config('app.current_user', :'operator', true) \gset
DELETE FROM gazetteer_ranges
WHERE city_key = gazetteer_key(:'city') AND street_key = gazetteer_key(:'street') AND parity = :'parity'
  AND COALESCE(number_from, -1) = COALESCE(NULLIF(:'from', '')::int, -1)
  AND COALESCE(number_to, -1) = COALESCE(NULLIF(:'to', '')::int, -1)
RETURNING id;
COMMIT;
SQL
)"
  [ -n "$row" ] || { echo "seed-gazetteer: no such entry: $city, $street" >&2; exit 1; }
  echo "seed-gazetteer: removed $city, $street${from:+ $from-$to} ($parity)"
  exit 0
fi

row="$("${psql_cmd[@]}" -qAt -v ON_ERROR_STOP=1 "${vars[@]}" -v zone="$zone" -v tech="$tech" <<'SQL'
BEGIN;
SELECT set_config('app.current_user', :'operator', true) \gset
INSERT INTO gazetteer_ranges (city, street, number_from, number_to, parity, zone_id, technology)
VALUES (:'city', :'street', NULLIF(:'from', '')::int, NULLIF(:'to', '')::int, :'parity', :'zone', :'tech')
ON CONFLICT (city_key, street_key, parity, COALESCE(number_from, -1), COALESCE(number_to, -1)) DO UPDATE SET
  city = EXCLUDED.city, street = EXCLUDED.street, zone_id = EXCLUDED.zone_id,
  technology = EXCLUDED.technology, updated_at = CURRENT_TIMESTAMP
RETURNING zone_id, technology;
COMMIT;
SQL
)"
[ -n "$row" ] || { echo "seed-gazetteer: the database returned no row for $city, $street" >&2; exit 1; }
IFS='|' read -r stored_zone stored_tech <<<"$row"
echo "seed-gazetteer: $city, $street${from:+ $from-$to} ($parity) zone=$stored_zone technology=$stored_tech"
