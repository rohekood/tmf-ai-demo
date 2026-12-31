#!/usr/bin/env bash
# Offline test for seed-credit-history.sh: CREDIT_PSQL points at a shim that records its
# arguments and stdin, so the script's validation, psql variables and SQL are checked without a
# database.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/seed-credit-history.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

cat >"$work/psql" <<'SHIM'
#!/usr/bin/env bash
printf '%s\n' "$@" >"$STUB_DIR/args"
cat >"$STUB_DIR/sql"
[ -z "${STUB_OUT+x}" ] || printf '%s\n' "$STUB_OUT"
[ -z "${STUB_FAIL:-}" ] || exit 3
SHIM
chmod +x "$work/psql"
export STUB_DIR="$work" CREDIT_PSQL="$work/psql" STUB_OUT="0|0.00|"

# No options: a clean new row (0, 0, unknown tenure) that keeps every stored fact on a re-run.
out="$(STUB_OUT='0|0.00|' "$script" cust-1)"
grep -qx 'customer=cust-1' "$work/args" || fail "customer variable: $(cat "$work/args")"
grep -qx 'defaults=' "$work/args" || fail "defaults variable"
grep -qx 'arrears=' "$work/args" || fail "arrears variable"
grep -q 'COALESCE(NULLIF(:'"'"'defaults'"'"', '"''"')::int, credit_history.defaults_last_24_months)' "$work/sql" || fail "an omitted --defaults would overwrite the stored value"
grep -q 'COALESCE(NULLIF(:'"'"'arrears'"'"', '"''"')::numeric, credit_history.arrears_amount)' "$work/sql" || fail "an omitted --arrears would overwrite the stored value"
grep -q 'EXCLUDED.defaults_last_24_months\|EXCLUDED.arrears_amount' "$work/sql" && fail "defaults/arrears overwritten unconditionally"
grep -qx 'since=' "$work/args" || fail "since variable"
grep -q "canonical_customer_id(:'customer')" "$work/sql" || fail "the customer id is not stored in its canonical form"
grep -q 'ON CONFLICT (customer_id) DO UPDATE' "$work/sql" || fail "not an upsert"
grep -q 'COALESCE(EXCLUDED.customer_since, credit_history.customer_since)' "$work/sql" || fail "an empty --since would erase the stored date"
# The summary prints what the database stored (RETURNING), so a new row shows its 0s, not "kept".
grep -qx -e '-qAt' "$work/args" || fail "psql must run quiet, unaligned, tuples-only to return the row"
grep -q 'RETURNING defaults_last_24_months, arrears_amount, customer_since' "$work/sql" || fail "no RETURNING of the stored values"
case "$out" in *"cust-1 defaults=0 arrears=0.00 since=unknown"*) ;; *) fail "new-row summary: $out" ;; esac
case "$out" in *kept*) fail "summary still says kept: $out" ;; esac

# All options.
out="$(STUB_OUT='2|75.50|2022-03-01 00:00:00+00' "$script" cust-2 --defaults 2 --arrears 75.50 --since 2022-03-01)"
case "$out" in *"cust-2 defaults=2 arrears=75.50 since=2022-03-01 00:00:00+00"*) ;; *) fail "all-options summary: $out" ;; esac
if ! { grep -qx 'defaults=2' "$work/args" && grep -qx 'arrears=75.50' "$work/args" && grep -qx 'since=2022-03-01' "$work/args"; }; then
  fail "options: $(cat "$work/args")"
fi

# A partial update passes only its own option; the others stay empty (kept by the COALESCE).
# The summary shows the stored (kept) defaults, not the omitted option.
out="$(STUB_OUT='3|150.00|2021-01-01 00:00:00+00' "$script" cust-4 --arrears 150)"
case "$out" in *"cust-4 defaults=3 arrears=150.00 since=2021-01-01 00:00:00+00"*) ;; *) fail "partial summary: $out" ;; esac
if ! { grep -qx 'arrears=150' "$work/args" && grep -qx 'defaults=' "$work/args" && grep -qx 'since=' "$work/args"; }; then
  fail "partial: $(cat "$work/args")"
fi

# A hostile id travels as a psql variable, never in the SQL text.
"$script" "x'); DROP TABLE credit_history; --" >/dev/null
grep -q 'DROP TABLE' "$work/sql" && fail "the customer id reached the SQL text"
grep -q "DROP TABLE" "$work/args" || fail "the customer id was not passed as a variable"

# Validation: nothing reaches psql.
rm -f "$work/args"
for bad in "cust --defaults -1" "cust --defaults x" "cust --arrears -5" "cust --arrears 1.234" "cust --bogus 1" "cust --defaults" "" "--defaults 1"; do
  # shellcheck disable=SC2086 # the word splitting is the point
  if "$script" $bad >/dev/null 2>&1; then fail "accepted: $bad"; fi
done
[ ! -e "$work/args" ] || fail "psql ran for invalid input"

# A psql that returns no row is an error, not a made-up summary.
if STUB_OUT='' "$script" cust-5 >"$work/out" 2>&1; then fail "empty RETURNING accepted"; fi

# A psql failure fails the script, with no success line.
if STUB_FAIL=1 "$script" cust-3 >"$work/out" 2>&1; then fail "psql failure ignored"; fi
grep -q 'seed-credit-history:' "$work/out" && fail "printed success after a failure"
echo "seed-credit-history.test.sh: ok"
