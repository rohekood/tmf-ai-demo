#!/usr/bin/env bash
# Offline test for seed-gazetteer.sh: GAZETTEER_PSQL points at a shim that records its arguments
# and stdin, so the script's validation, psql variables and SQL are checked without a database.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/seed-gazetteer.sh"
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
export STUB_DIR="$work" GAZETTEER_PSQL="$work/psql"

# A whole street: no bounds, an upsert on the entry's identity, the stored values reported.
out="$(STUB_OUT='ZONE_B|FTTH' "$script" Berlin "Main St" --zone ZONE_B --technology FTTH)"
for want in 'city=Berlin' 'street=Main St' 'from=' 'to=' 'parity=all' 'zone=ZONE_B' 'tech=FTTH' -qAt; do
  grep -qxe "$want" "$work/args" || fail "psql argument $want: $(cat "$work/args")"
done
grep -q 'ON CONFLICT (city_key, street_key, parity, COALESCE(number_from, -1), COALESCE(number_to, -1)) DO UPDATE' "$work/sql" || fail "not an upsert on the entry"
grep -q "NULLIF(:'from', '')::int" "$work/sql" || fail "empty bound is not NULL"
case "$out" in *"Berlin, Main St (all) zone=ZONE_B technology=FTTH"*) ;; *) fail "summary: $out" ;; esac

# A range with a side.
out="$(STUB_OUT='ZONE_C|VDSL' "$script" Berlin "Main St" --zone ZONE_C --technology VDSL --from 10 --to 20 --parity even)"
for want in 'from=10' 'to=20' 'parity=even'; do grep -qx "$want" "$work/args" || fail "range argument $want"; done
case "$out" in *"Berlin, Main St 10-20 (even) zone=ZONE_C technology=VDSL"*) ;; *) fail "range summary: $out" ;; esac

# The audit user: the operator is set as app.current_user in the transaction of the write.
GAZETTEER_OPERATOR=alice STUB_OUT='Z|T' "$script" Berlin "Main St" --zone Z --technology T >/dev/null
grep -qx 'operator=alice' "$work/args" || fail "GAZETTEER_OPERATOR not passed: $(cat "$work/args")"
grep -q "set_config('app.current_user', :'operator', true)" "$work/sql" || fail "the audit user is not set"
[ "$(sed -n 1p "$work/sql")" = "BEGIN;" ] || fail "the write is not in a transaction"
grep -qx 'COMMIT;' "$work/sql" || fail "the transaction is not committed"
GAZETTEER_OPERATOR=bob STUB_OUT='7' "$script" Berlin "Main St" --delete >/dev/null
grep -qx 'operator=bob' "$work/args" || fail "the operator is not passed on delete"
grep -q "set_config('app.current_user'" "$work/sql" || fail "delete does not set the audit user"
# Without GAZETTEER_OPERATOR it is the login running the script; a blank one is refused.
STUB_OUT='Z|T' "$script" Berlin "Main St" --zone Z --technology T >/dev/null
grep -qx "operator=$(id -un)" "$work/args" || fail "operator does not default to the login"
# STUB_OUT makes the stub succeed, so only the guard can stop this call: exit 2 with its message.
rc=0
GAZETTEER_OPERATOR=' ' STUB_OUT='Z|T' "$script" Berlin "Main St" --zone Z --technology T >"$work/out" 2>&1 || rc=$?
[ "$rc" -eq 2 ] || fail "a blank operator: expected exit 2, got $rc"
grep -q 'GAZETTEER_OPERATOR must not be blank' "$work/out" || fail "blank operator message missing"

# Hostile text travels as a psql variable, never in the SQL text.
STUB_OUT='Z|T' "$script" "x'); DROP TABLE gazetteer_ranges; --" "y" --zone Z --technology T >/dev/null
grep -q 'DROP TABLE' "$work/sql" && fail "the city reached the SQL text"
grep -q 'DROP TABLE' "$work/args" || fail "the city was not passed as a variable"

# Delete.
out="$(STUB_OUT='7' "$script" Berlin "Main St" --delete --from 10 --to 20 --parity even)"
grep -q 'DELETE FROM gazetteer_ranges' "$work/sql" || fail "no DELETE"
case "$out" in *"removed Berlin, Main St 10-20 (even)"*) ;; *) fail "delete summary: $out" ;; esac
if STUB_OUT='' "$script" Berlin "Main St" --delete >"$work/out" 2>&1; then fail "deleting a missing entry succeeded"; fi
grep -q 'no such entry' "$work/out" || fail "missing entry not reported"

# Validation: nothing reaches psql.
rm -f "$work/args"
while IFS= read -r bad; do
  # shellcheck disable=SC2086 # the word splitting is the point
  if "$script" $bad >/dev/null 2>&1; then fail "accepted: $bad"; fi
done <<'CASES'

Berlin
Berlin Main --zone Z
Berlin Main --technology T
Berlin Main --zone Z --technology T --from 1
Berlin Main --zone Z --technology T --to 1
Berlin Main --zone Z --technology T --from 5 --to 1
Berlin Main --zone Z --technology T --from x --to 1
Berlin Main --zone Z --technology T --from -1 --to 1
Berlin Main --zone Z --technology T --from 1 --to 1234567890
Berlin Main --zone Z --technology T --parity odd
Berlin Main --zone Z --technology T --parity both --from 1 --to 2
Berlin Main --zone Z --technology T --bogus 1
Berlin Main --zone
Berlin Main --delete --zone Z
-Berlin Main --zone Z --technology T
Berlin -Main --zone Z --technology T
CASES
# A blank city or street is refused too (quoted, so not in the table above).
if "$script" " " Main --zone Z --technology T >/dev/null 2>&1; then fail "blank city accepted"; fi
if "$script" Berlin " " --zone Z --technology T >/dev/null 2>&1; then fail "blank street accepted"; fi
[ ! -e "$work/args" ] || fail "psql ran for invalid input"

# A psql that returns no row is an error, not a made-up summary.
if STUB_OUT='' "$script" Berlin Main --zone Z --technology T >"$work/out" 2>&1; then fail "empty RETURNING accepted"; fi
# A psql failure fails the script, with no success line.
if STUB_FAIL=1 "$script" Berlin Main --zone Z --technology T >"$work/out" 2>&1; then fail "psql failure ignored"; fi
grep -q 'seed-gazetteer: Berlin' "$work/out" && fail "printed success after a failure"
echo "seed-gazetteer.test.sh: ok"
