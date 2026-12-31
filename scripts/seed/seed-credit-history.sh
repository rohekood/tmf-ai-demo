#!/usr/bin/env bash
# Writes one customer's credit history into Credit Check's store (the credit_history table of
# tmf_credit_check_db), Credit Check's own history (the stand-in credit bureau reads the same
# table). This is the platform operator's tool: Credit Check only reads the store, and there is no public write path (no
# HTTP or RabbitMQ API writes it; see services/credit-check/docs/ARCHITECTURE.md s.5).
#
# Usage: seed-credit-history.sh <customerId> [--defaults N] [--arrears AMOUNT] [--since DATE]
#   --defaults  missed-payment defaults in the last 24 months (integer >= 0)
#   --arrears   overdue balance in the currency of the customer's market (number >= 0)
#   --since     where the tenure counts from (ISO date or timestamp). Without it a new row has an
#               unknown tenure (0) and an existing row keeps the date it has: Credit Check learns
#               it from the customer events, so seeding facts never erases it. With it the date
#               is replaced, the operator's value being authoritative.
# Every option is optional and works the same way: a new row gets 0 for defaults and arrears,
# and an existing row keeps the value of any option you leave out, so a partial re-run
# (--arrears alone) never resets the other facts. A given option replaces the stored value.
# A customer with no row has a clean record (no defaults, no arrears, tenure 0), so a clean
# customer needs no row.
#
# The customer id is stored in its canonical form (lower case, hyphenated uuid; the database function
# canonical_customer_id of migration 000007, which a trigger also applies to every write), so a later
# erase by the canonical id finds the row (PERSONAL_DATA.md 4.13).
#
# Environment: CREDIT_PSQL, the command that opens psql on the credit database (default:
# docker compose exec -T postgres psql -U postgres -d tmf_credit_check_db). The values are passed
# as psql variables and quoted by psql (:'name'), never spliced into the SQL text.
set -euo pipefail

usage() { echo "usage: $0 <customerId> [--defaults N] [--arrears AMOUNT] [--since DATE]" >&2; exit 2; }

[ $# -ge 1 ] || usage
customer="$1"; shift
if [ -z "$customer" ] || [ "${customer#-}" != "$customer" ]; then usage; fi
defaults="" arrears="" since=""
while [ $# -gt 0 ]; do
  [ $# -ge 2 ] || usage
  case "$1" in
    --defaults) defaults="$2" ;;
    --arrears) arrears="$2" ;;
    --since) since="$2" ;;
    *) usage ;;
  esac
  shift 2
done
[[ -z "$defaults" || "$defaults" =~ ^[0-9]+$ ]] || { echo "seed-credit-history: --defaults must be a whole number >= 0" >&2; exit 2; }
[[ -z "$arrears" || "$arrears" =~ ^[0-9]+(\.[0-9]{1,2})?$ ]] || { echo "seed-credit-history: --arrears must be a number >= 0 with at most 2 decimals" >&2; exit 2; }

# shellcheck disable=SC2206 # CREDIT_PSQL is a command line, split on purpose
psql_cmd=(${CREDIT_PSQL:-docker compose exec -T postgres psql -U postgres -d tmf_credit_check_db})

# An empty option is NULL: a new row gets 0 (or an unknown tenure), an existing row keeps its value.
# RETURNING hands back what the row holds afterwards, which is what the summary prints (-qAt:
# quiet, unaligned, tuples only, so the one output line is defaults|arrears|since).
row="$("${psql_cmd[@]}" -qAt -v ON_ERROR_STOP=1 -v customer="$customer" -v defaults="$defaults" -v arrears="$arrears" -v since="$since" <<'SQL'
INSERT INTO credit_history (customer_id, customer_since, defaults_last_24_months, arrears_amount)
VALUES (canonical_customer_id(:'customer'), NULLIF(:'since', '')::timestamptz,
        COALESCE(NULLIF(:'defaults', '')::int, 0), COALESCE(NULLIF(:'arrears', '')::numeric, 0))
ON CONFLICT (customer_id) DO UPDATE SET
  customer_since = COALESCE(EXCLUDED.customer_since, credit_history.customer_since),
  defaults_last_24_months = COALESCE(NULLIF(:'defaults', '')::int, credit_history.defaults_last_24_months),
  arrears_amount = COALESCE(NULLIF(:'arrears', '')::numeric, credit_history.arrears_amount),
  updated_at = CURRENT_TIMESTAMP
RETURNING defaults_last_24_months, arrears_amount, customer_since;
SQL
)"
[ -n "$row" ] || { echo "seed-credit-history: the database returned no row for $customer" >&2; exit 1; }
IFS='|' read -r stored_defaults stored_arrears stored_since <<<"$row"
echo "seed-credit-history: $customer defaults=$stored_defaults arrears=$stored_arrears since=${stored_since:-unknown}"
