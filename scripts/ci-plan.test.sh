#!/usr/bin/env bash
# Fixture tests for ci-plan.sh (plain shell, no bats): the touched-path rules of the CI Plan step
# against a throwaway git repo with the real scripts, a go.work of two modules and one change per case.
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0

repo="$tmp/repo"
mkdir -p "$repo/scripts"
cp "$here/ci-plan.sh" "$here/ci-changed-modules.sh" "$repo/scripts/"
printf 'go 1.22\n\nuse (\n\t./pkg\n\t./services/a\n)\n' >"$repo/go.work"
printf '# no rules\n' >"$repo/scripts/ci-module-inputs.txt"
git -C "$repo" init -q -b main
git -C "$repo" config user.email t@example.com
git -C "$repo" config user.name t
git -C "$repo" config commit.gpgsign false
git -C "$repo" add -A
git -C "$repo" commit -q -m base

# plan_case <name> <event> <file changed or ""> <expected output, lines joined by |>
plan_case() {
  local name="$1" event="$2" file="$3" want="$4" got
  git -C "$repo" checkout -q -B "case-$name" main
  if [ -n "$file" ]; then
    mkdir -p "$repo/$(dirname "$file")"
    echo "$name" >>"$repo/$file"
    git -C "$repo" add -A
    git -C "$repo" commit -q -m "$name"
  fi
  got="$(EVENT="$event" BASE="$(git -C "$repo" rev-parse main)" "$repo/scripts/ci-plan.sh" 2>&1 | paste -sd'|')"
  if [ "$got" != "$want" ]; then
    echo "FAIL: $name: got $got"; echo "      want $want"
    failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
}

# out <go_modules> <go> <ui> <helm> <scripts> <workflows>
out() { echo "go_modules=$1|go=$2|ui=$3|helm=$4|scripts=$5|workflows=$6"; }
everything="$(out '["pkg","services/a"]' true true true true true)"

# Anything but a pull request runs everything, whatever BASE says.
plan_case push-runs-everything push "docs/x.md" "$everything"
plan_case dispatch-runs-everything workflow_dispatch "" "$everything"
plan_case pr-without-changes-runs-nothing pull_request "" "$(out '[]' false false false false false)"
unset_base="$(EVENT=pull_request BASE='' "$repo/scripts/ci-plan.sh" 2>&1 | paste -sd'|')"
if [ "$unset_base" != "$everything" ]; then
  echo "FAIL: pr-with-empty-base-runs-everything: got $unset_base"; failures=$((failures + 1))
else
  echo "ok: pr-with-empty-base-runs-everything"
fi

# Pull requests: each path family triggers exactly its jobs.
plan_case docs-only pull_request docs/x.md "$(out '[]' false false false false false)"
plan_case go-module pull_request services/a/x.go "$(out '["services/a"]' true false false false false)"
plan_case ui pull_request services/self-service/ui/src/a.ts "$(out '[]' false true false false false)"
plan_case ui-lookalike pull_request services/self-service/uix/a.ts "$(out '[]' false false false false false)"
plan_case coverage-gate-script pull_request scripts/coverage-gate.sh "$(out '["pkg","services/a"]' true true false true false)"
plan_case coverage-gate-test pull_request scripts/coverage-gate.test.sh "$(out '["pkg","services/a"]' true true false true false)"
plan_case helm-chart pull_request releases/charts/x/values.yaml "$(out '[]' false false true false false)"
plan_case helm-script pull_request scripts/check-helm-charts.sh "$(out '["pkg","services/a"]' true false true true false)"
plan_case other-script pull_request scripts/x.sh "$(out '["pkg","services/a"]' true false false true false)"
plan_case workflow-ci pull_request .github/workflows/ci.yml "$(out '["pkg","services/a"]' true true true true true)"
plan_case workflow-other pull_request .github/workflows/other.yml "$(out '[]' false false false false true)"
plan_case workflow-lookalike pull_request .github/workflowsx/a.yml "$(out '[]' false false false false false)"

# A rename out of a module counts for the module it left (see ci-changed-modules.test.sh).
git -C "$repo" checkout -q -B rename-base main
mkdir -p "$repo/services/a" "$repo/pkg"
echo x >"$repo/services/a/m.go"
git -C "$repo" add -A
git -C "$repo" commit -q -m file
git -C "$repo" checkout -q -b rename
git -C "$repo" mv services/a/m.go pkg/m.go
git -C "$repo" commit -q -m rename
got="$(EVENT=pull_request BASE="$(git -C "$repo" rev-parse rename-base)" "$repo/scripts/ci-plan.sh" 2>&1 | head -1)"
if [ "$got" != 'go_modules=["pkg","services/a"]' ]; then
  echo "FAIL: rename: got $got"; failures=$((failures + 1))
else
  echo "ok: rename"
fi
# ... and the rules see the old path: a file moved out of the self-service UI still runs the UI job.
git -C "$repo" checkout -q -B ui-base main
mkdir -p "$repo/services/self-service/ui/src"
echo x >"$repo/services/self-service/ui/src/m.ts"
git -C "$repo" add -A
git -C "$repo" commit -q -m file
git -C "$repo" checkout -q -b ui-rename
mkdir -p "$repo/docs"
git -C "$repo" mv services/self-service/ui/src/m.ts docs/m.ts
git -C "$repo" commit -q -m rename
got="$(EVENT=pull_request BASE="$(git -C "$repo" rev-parse ui-base)" "$repo/scripts/ci-plan.sh" 2>&1 | grep '^ui=')"
if [ "$got" != 'ui=true' ]; then
  echo "FAIL: ui-rename: got $got"; failures=$((failures + 1))
else
  echo "ok: ui-rename"
fi

# A failing module plan (here: go.work without modules) fails the plan instead of printing a default.
printf 'go 1.22\n' >"$repo/go.work"
if EVENT=push "$repo/scripts/ci-plan.sh" >/dev/null 2>&1; then
  echo "FAIL: broken-go-work must fail"; failures=$((failures + 1))
else
  echo "ok: broken-go-work"
fi

[ "$failures" -eq 0 ] && echo "all cases passed"
exit "$failures"
