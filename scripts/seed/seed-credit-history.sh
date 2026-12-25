#!/usr/bin/env bash
# Writes one customer's credit history into Credit Check's store (the credit_history table of
# tmf_credit_check_db), which stands in for an outside credit agency. This is the platform
# operator's tool: Credit Check only reads the store, and there is no public write path (no
# HTTP or RabbitMQ API writes it; see services/credit-check/docs/ARCHITECTURE.md s.5).
#
# Usage: seed-credit-history.sh <customerId> [--defaults N] [--arrears AMOUNT] [--since DATE]
#   --defaults  missed-payment defaults in the last 24 months (integer >= 0, default 0)
#   --arrears   overdue balance in the currency of the customer's market (number >= 0, default 0)
#   --since     where the tenure counts from (ISO date or timestamp). Without it a new row has an
#               unknown tenure (0) and an existing row keeps the date it has: Credit Check learns
#               it from the customer events, so seeding facts never erases it. With it the date
#               is replaced, the operator's value being authoritative.
# A customer with no row has a clean record (no defaults, no arrears, tenure 0), so a clean
# customer needs no row. Running it again for the same customer replaces the row (upsert).
#
# Environment: CREDIT_PSQL, the command that opens psql on the credit database (default:
# docker compose exec -T postgres psql -U postgres -d tmf_credit_check_db). The values are passed
# as psql variables and quoted by psql (:'name'), never spliced into the SQL text.
set -euo pipefail

usage() { echo "usage: $0 <customerId> [--defaults N] [--arrears AMOUNT] [--since DATE]" >&2; exit 2; }

[ $# -ge 1 ] || usage
customer="$1"; shift
if [ -z "$customer" ] || [ "${customer#-}" != "$customer" ]; then usage; fi
defaults=0 arrears=0 since=""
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
[[ "$defaults" =~ ^[0-9]+$ ]] || { echo "seed-credit-history: --defaults must be a whole number >= 0" >&2; exit 2; }
[[ "$arrears" =~ ^[0-9]+(\.[0-9]{1,2})?$ ]] || { echo "seed-credit-history: --arrears must be a number >= 0 with at most 2 decimals" >&2; exit 2; }

# shellcheck disable=SC2206 # CREDIT_PSQL is a command line, split on purpose
psql_cmd=(${CREDIT_PSQL:-docker compose exec -T postgres psql -U postgres -d tmf_credit_check_db})

# An empty --since is a NULL customer_since (unknown tenure), which keeps an existing date.
"${psql_cmd[@]}" -v ON_ERROR_STOP=1 -v customer="$customer" -v defaults="$defaults" -v arrears="$arrears" -v since="$since" <<'SQL'
INSERT INTO credit_history (customer_id, customer_since, defaults_last_24_months, arrears_amount)
VALUES (:'customer', NULLIF(:'since', '')::timestamptz, :'defaults'::int, :'arrears'::numeric)
ON CONFLICT (customer_id) DO UPDATE SET
  customer_since = COALESCE(EXCLUDED.customer_since, credit_history.customer_since),
  defaults_last_24_months = EXCLUDED.defaults_last_24_months,
  arrears_amount = EXCLUDED.arrears_amount,
  updated_at = CURRENT_TIMESTAMP;
SQL
echo "seed-credit-history: $customer defaults=$defaults arrears=$arrears since=${since:-unknown}"
