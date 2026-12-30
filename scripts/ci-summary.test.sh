#!/usr/bin/env bash
# Tests for ci-summary.sh and for how .github/workflows/ci.yml wires it (plain shell, no bats).
# The result evaluation is a script, so a mutation of it (ignoring a failed or cancelled job) fails here;
# the wiring checks catch a job left out of the summary's `needs`, a summary that does not always run,
# a Plan step that stopped using ci-plan.sh and a self-test that CI never runs.
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
wf="$here/../.github/workflows/ci.yml"
failures=0

# result_case <name> <expected exit> <results...>
result_case() {
  local name="$1" want="$2" got
  shift 2
  "$here/ci-summary.sh" "$@" >/dev/null 2>&1
  got=$?
  if [ "$got" -ne "$want" ]; then
    echo "FAIL: $name: exit $got, want $want"; failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
}
result_case all-success 0 success success success
result_case skipped-is-fine 0 success skipped skipped success
result_case all-skipped 0 skipped skipped
result_case one-failure 1 success failure success
result_case failure-last 1 success success failure
result_case cancelled 1 success cancelled success
result_case unknown-result 1 success weird
result_case empty-result 1 success ""
result_case no-results 1
result_case failure-among-skipped 1 skipped skipped failure

# The failing result is named in the error.
msg="$("$here/ci-summary.sh" success cancelled 2>&1)"
if ! grep -qF "finished as 'cancelled'" <<<"$msg"; then
  echo "FAIL: error-names-result"; failures=$((failures + 1))
else
  echo "ok: error-names-result"
fi

# Workflow wiring.
# job_ids: the keys under `jobs:` (two-space indented, top level of that block).
job_ids="$(awk '/^jobs:/ {j = 1; next} j && /^[^ #]/ {j = 0} j && /^  [a-z][a-z0-9_-]*:[ \t]*$/ {sub(/^  /, ""); sub(/:.*/, ""); print}' "$wf")"
# summary_needs: the entries of the summary job's `needs: [a, b]` line.
summary_needs="$(awk '/^  summary:/ {s = 1; next} s && /^  [a-z]/ {s = 0} s && /^    needs:/ {gsub(/.*\[|\].*|,/, " "); print; exit}' "$wf")"
if [ -z "$job_ids" ] || [ -z "$summary_needs" ]; then
  echo "FAIL: wiring: could not read the jobs or the summary's needs from ci.yml"; failures=$((failures + 1))
else
  for j in $job_ids; do
    [ "$j" = summary ] && continue
    case " $summary_needs " in
      *" $j "*) ;;
      *) echo "FAIL: wiring: job '$j' is not in the summary's needs"; failures=$((failures + 1)) ;;
    esac
  done
  for n in $summary_needs; do
    grep -qx "$n" <<<"$job_ids" || { echo "FAIL: wiring: summary needs unknown job '$n'"; failures=$((failures + 1)); }
  done
  echo "ok: wiring: summary needs every job"
fi
awk '/^  summary:/ {s = 1; next} s && /^  [a-z]/ {s = 0} s' "$wf" >"${TMPDIR:-/tmp}/ci-summary-job.$$"
summary_job="${TMPDIR:-/tmp}/ci-summary-job.$$"
trap 'rm -f "$summary_job"' EXIT
grep -qE '^    if: always\(\)$' "$summary_job" || { echo "FAIL: wiring: the summary job must run with if: always()"; failures=$((failures + 1)); }
# shellcheck disable=SC2016 # a literal workflow line, not an expansion
grep -qF 'scripts/ci-summary.sh $RESULTS' "$summary_job" || { echo "FAIL: wiring: the summary job must call scripts/ci-summary.sh with the results"; failures=$((failures + 1)); }
grep -qF 'join(needs.*.result' "$summary_job" || { echo "FAIL: wiring: the summary job must pass every needs result"; failures=$((failures + 1)); }
grep -qF 'scripts/ci-plan.sh' "$wf" || { echo "FAIL: wiring: the Plan step must call scripts/ci-plan.sh"; failures=$((failures + 1)); }
# Every self-test script is run by the Scripts job.
for t in "$here"/*.test.sh "$here"/*.test.selftest.sh; do
  [ -e "$t" ] || continue
  grep -qF "scripts/$(basename "$t")" "$wf" || { echo "FAIL: wiring: ci.yml does not run $(basename "$t")"; failures=$((failures + 1)); }
done
echo "ok: wiring checks done"

[ "$failures" -eq 0 ] && echo "all cases passed"
exit "$failures"
