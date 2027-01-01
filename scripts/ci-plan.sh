#!/usr/bin/env bash
# The change-detection plan of .github/workflows/ci.yml (its "Plan" step): prints the job outputs as
# `name=value` lines (the workflow appends them to $GITHUB_OUTPUT).
# Usage: EVENT=<github event name> BASE=<base sha> scripts/ci-plan.sh   (run from anywhere)
#
# Only a pull_request is compared with its merge base (BASE); every other event, and a pull request
# without a BASE, plans everything. Outputs: go_modules (JSON matrix, scripts/ci-changed-modules.sh),
# go, ui, helm, scripts, workflows (true/false). The "touched" rules below are the one place that says
# which paths trigger which job: edit them here, not in the workflow. The UI's external inputs are
# the `ui` lines of scripts/ci-module-inputs.txt; the scripts job also runs on go.work, which
# ci-changed-modules.test.sh reads. A change to one of those UI inputs also runs the scripts job: a
# deleted or renamed input leaves a stale rule that only its "rules paths exist" self-test catches.
# Tested by ci-plan.test.sh.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

base=""
[ "${EVENT-}" = pull_request ] && base="${BASE-}"

modules="$(scripts/ci-changed-modules.sh ${base:+"$base"})"
changed=""
# --no-renames: a moved file must list its old path too (see ci-changed-modules.sh).
[ -n "$base" ] && changed="$(git diff --name-only --no-renames "$base"...HEAD)"

# touched <extended regex>: true when running everything, or when a changed file matches.
touched() {
  if [ -z "$base" ] || grep -qE "$1" <<<"$changed"; then echo true; else echo false; fi
}

# ui_inputs: one extended-regex alternative per `ui <path>` line of scripts/ci-module-inputs.txt (the
# files the UI tests read from outside services/self-service/ui/); a trailing / is a directory prefix,
# anything else one file. ci-changed-modules.sh has already validated the file.
ui_inputs=""
while read -r mod prefix _; do
  mod="${mod%$'\r'}"
  prefix="${prefix%$'\r'}"
  [ "$mod" = ui ] || continue
  # shellcheck disable=SC2001 # a bracket-expression escape, not expressible as a parameter expansion
  esc="$(sed 's/[][\.*^$+?(){}|]/\\&/g' <<<"$prefix")"
  case "$prefix" in */) ;; *) esc="$esc\$" ;; esac
  ui_inputs="$ui_inputs|$esc"
done <scripts/ci-module-inputs.txt

echo "go_modules=$modules"
if [ "$modules" = "[]" ]; then echo "go=false"; else echo "go=true"; fi
echo "ui=$(touched "^(services/self-service/ui/|scripts/coverage-gate|\.github/workflows/ci\.yml$ui_inputs)")"
echo "helm=$(touched '^(releases/|scripts/check-helm-charts\.sh|\.github/workflows/ci\.yml)')"
# The scripts job also checks the file:line citations of docs/interfaces/external/ against the code
# (scripts/check-external-doc-citations.sh), so it runs when either side moves. It also runs
# scripts/check-dockerfile-go-version.sh, so any Dockerfile moving runs it too.
echo "scripts=$(touched "^(scripts/|go\.work\$|\.github/workflows/ci\.yml|docs/interfaces/external/|services/.*\.(go|ts|tsx)\$$ui_inputs)|(^|/)[^/]*Dockerfile[^/]*\$")"
echo "workflows=$(touched '^\.github/workflows/')"
