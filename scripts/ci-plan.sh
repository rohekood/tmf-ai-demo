#!/usr/bin/env bash
# The change-detection plan of .github/workflows/ci.yml (its "Plan" step): prints the job outputs as
# `name=value` lines (the workflow appends them to $GITHUB_OUTPUT).
# Usage: EVENT=<github event name> BASE=<base sha> scripts/ci-plan.sh   (run from anywhere)
#
# Only a pull_request is compared with its merge base (BASE); every other event, and a pull request
# without a BASE, plans everything. Outputs: go_modules (JSON matrix, scripts/ci-changed-modules.sh),
# go, ui, helm, scripts, workflows (true/false). The "touched" rules below are the one place that says
# which paths trigger which job: edit them here, not in the workflow. Tested by ci-plan.test.sh.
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

echo "go_modules=$modules"
if [ "$modules" = "[]" ]; then echo "go=false"; else echo "go=true"; fi
echo "ui=$(touched '^(services/self-service/ui/|scripts/coverage-gate|\.github/workflows/ci\.yml)')"
echo "helm=$(touched '^(releases/|scripts/check-helm-charts\.sh|\.github/workflows/ci\.yml)')"
echo "scripts=$(touched '^(scripts/|\.github/workflows/ci\.yml)')"
echo "workflows=$(touched '^\.github/workflows/')"
