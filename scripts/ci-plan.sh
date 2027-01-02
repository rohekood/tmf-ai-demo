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
# files the UI tests read from outside services/self-service/ui/; a filter on one is an error); a trailing / is a directory prefix,
# anything else one file. ci-changed-modules.sh has already validated the file.
ui_inputs=""
while read -r mod prefix filter _; do
  mod="${mod%$'\r'}"
  prefix="${prefix%$'\r'}"
  filter="${filter%$'\r'}"
  [ "$mod" = ui ] || continue
  # A ui rule takes no filter (go-only would be ignored and over-trigger): fail closed, also without a base.
  if [ -n "$filter" ]; then
    echo "FAIL: a ui rule takes no filter in scripts/ci-module-inputs.txt: $mod $prefix $filter" >&2
    exit 1
  fi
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
# (scripts/check-external-doc-citations.sh), scripts/check-dockerfile-go-version.sh (any Dockerfile
# moving runs it too), scripts/check-migration-lossy-marker.sh (any *.down.sql moving runs it too) and the
# Auth0 Login Action tests (identity/, plain Node with no job of their own), so it runs when the docs or a file they cite moves: the
# guard's --files lists the cited files, so other services/ sources do not start the job. Without the
# guard or the docs (a fixture repo) any services/ .go/.ts/.tsx change triggers it, as a safe default.
cited="$(scripts/check-external-doc-citations.sh --files 2>/dev/null | sed 's/[][\.*^$+?(){}|]/\\&/g' | paste -sd'|' || true)"
if [ -n "$cited" ]; then cited_rule="($cited)\$"; else cited_rule='services/.*\.(go|ts|tsx)$'; fi
# A deleted or moved source file no longer resolves, so the list cannot name it: any removed source
# file under services/ runs the job too (a citation of it must then fail the guard).
removed=""
[ -n "$base" ] && removed="$(git diff --name-only --no-renames --diff-filter=D "$base"...HEAD)"
scripts="$(touched "^(scripts/|go\.work\$|\.github/workflows/ci\.yml|docs/interfaces/external/|identity/$ui_inputs)|^$cited_rule|(^|/)[^/]*Dockerfile[^/]*\$|\.down\.sql\$")"
if [ "$scripts" = false ] && grep -qE '^services/.*\.(go|ts|tsx)$' <<<"$removed"; then scripts=true; fi
echo "scripts=$scripts"
echo "workflows=$(touched '^\.github/workflows/')"
