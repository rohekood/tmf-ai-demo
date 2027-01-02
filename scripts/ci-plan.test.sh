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
printf '# rules\nui services/self-service/docs/contracts/\nui testdata/a.b/cases.json\n' >"$repo/scripts/ci-module-inputs.txt"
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
# The citations of docs/interfaces/external are checked by the scripts job, so either side moving runs it.
plan_case external-doc pull_request docs/interfaces/external/nms.md "$(out '[]' false false false true false)"
plan_case external-doc-sibling pull_request docs/interfaces/externalx/nms.md "$(out '[]' false false false false false)"
# The Auth0 Login Action tests (identity/) run in the scripts job.
plan_case identity pull_request identity/auth0/actions/customer-id-claim.js "$(out '[]' false false false true false)"
plan_case identity-lookalike pull_request identityx/a.js "$(out '[]' false false false false false)"
plan_case go-module pull_request services/a/x.go "$(out '["services/a"]' true false false true false)"
plan_case ui pull_request services/self-service/ui/src/a.ts "$(out '[]' false true false true false)"
plan_case ui-lookalike pull_request services/self-service/uix/a.ts "$(out '[]' false false false true false)"
plan_case coverage-gate-script pull_request scripts/coverage-gate.sh "$(out '["pkg","services/a"]' true true false true false)"
plan_case coverage-gate-test pull_request scripts/coverage-gate.test.sh "$(out '["pkg","services/a"]' true true false true false)"
plan_case ui-external-dir pull_request services/self-service/docs/contracts/saga-status-completed.json "$(out '[]' false true false true false)"
plan_case ui-external-file pull_request testdata/a.b/cases.json "$(out '[]' false true false true false)"
plan_case ui-external-file-lookalike pull_request testdata/a.b/cases.json.bak "$(out '[]' false false false false false)"
plan_case ui-external-dot-is-literal pull_request testdata/axb/cases.json "$(out '[]' false false false false false)"
plan_case ui-external-dir-sibling-prefix pull_request services/self-service/docs/contracts-old/a.json "$(out '[]' false false false false false)"
plan_case ui-external-other-docs pull_request services/self-service/docs/other.md "$(out '[]' false false false false false)"
# Every Dockerfile is checked against go.work by check-dockerfile-go-version.sh.
plan_case dockerfile pull_request services/b/Dockerfile "$(out '[]' false false false true false)"
plan_case dockerfile-variant pull_request services/b/api.Dockerfile.dev "$(out '[]' false false false true false)"
# Every down migration is checked for the LOSSY marker by check-migration-lossy-marker.sh.
plan_case down-migration pull_request services/b/migrations/000001_x.down.sql "$(out '[]' false false false true false)"
plan_case up-migration pull_request services/b/migrations/000001_x.up.sql "$(out '[]' false false false false false)"
plan_case down-sql-lookalike pull_request services/b/migrations/000001_x.down.sql.bak "$(out '[]' false false false false false)"
plan_case dockerfile-lookalike pull_request services/b/Docker/file "$(out '[]' false false false false false)"
plan_case go-work pull_request go.work "$(out '["pkg","services/a"]' true false false true false)"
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

# A deleted or renamed UI input leaves a stale rule: the scripts job (its "rules paths exist" self-test)
# must run as well as the ui job.
git -C "$repo" checkout -q -B input-base main
mkdir -p "$repo/testdata/a.b"
echo x >"$repo/testdata/a.b/cases.json"
git -C "$repo" add -A
git -C "$repo" commit -q -m input
git -C "$repo" checkout -q -b input-delete
git -C "$repo" rm -q testdata/a.b/cases.json
git -C "$repo" commit -q -m delete
got="$(EVENT=pull_request BASE="$(git -C "$repo" rev-parse input-base)" "$repo/scripts/ci-plan.sh" 2>&1 | grep -E '^(ui|scripts)=' | paste -sd'|')"
if [ "$got" != 'ui=true|scripts=true' ]; then
  echo "FAIL: ui-input-deleted: got $got"; failures=$((failures + 1))
else
  echo "ok: ui-input-deleted"
fi

# A rules file with CRLF line endings (a Windows checkout) must trigger exactly like an LF one: the
# trailing CR of the module and path fields is stripped, else the dir rule would never match.
crlf="$tmp/crlf"
mkdir -p "$crlf/scripts"
cp "$here/ci-plan.sh" "$here/ci-changed-modules.sh" "$crlf/scripts/"
printf 'go 1.22\n\nuse (\n\t./pkg\n\t./services/a\n)\n' >"$crlf/go.work"
printf '# rules\r\nui services/self-service/docs/contracts/\r\nui testdata/a.b/cases.json\r\n' >"$crlf/scripts/ci-module-inputs.txt"
git -C "$crlf" init -q -b main
git -C "$crlf" config user.email t@example.com
git -C "$crlf" config user.name t
git -C "$crlf" config commit.gpgsign false
git -C "$crlf" add -A
git -C "$crlf" commit -q -m base
# crlf_ui_case <name> <file changed> <expected ui value>
crlf_ui_case() {
  local got
  git -C "$crlf" checkout -q -B "case-$1" main
  mkdir -p "$crlf/$(dirname "$2")"
  echo "$1" >>"$crlf/$2"
  git -C "$crlf" add -A
  git -C "$crlf" commit -q -m "$1"
  got="$(EVENT=pull_request BASE="$(git -C "$crlf" rev-parse main)" "$crlf/scripts/ci-plan.sh" 2>&1 | grep '^ui=')"
  if [ "$got" != "ui=$3" ]; then echo "FAIL: crlf-$1: got $got"; failures=$((failures + 1)); else echo "ok: crlf-$1"; fi
}
crlf_ui_case dir services/self-service/docs/contracts/saga.json true
crlf_ui_case dir-lookalike services/self-service/docs/contracts-old/saga.json false
crlf_ui_case file testdata/a.b/cases.json true
crlf_ui_case file-lookalike testdata/a.b/cases.json.bak false

# A trailing blank before the CR (`ui <path> \r`) is not a filter: the plan must not reject it.
blank="$tmp/blank"
mkdir -p "$blank/scripts"
cp "$here/ci-plan.sh" "$here/ci-changed-modules.sh" "$blank/scripts/"
printf 'go 1.22\n\nuse (\n\t./pkg\n)\n' >"$blank/go.work"
printf 'ui docs/ui-in/ \r\n' >"$blank/scripts/ci-module-inputs.txt"
git -C "$blank" init -q -b main
git -C "$blank" config user.email t@example.com
git -C "$blank" config user.name t
git -C "$blank" config commit.gpgsign false
git -C "$blank" add -A
git -C "$blank" commit -q -m base
mkdir -p "$blank/docs/ui-in"
echo x >"$blank/docs/ui-in/a.json"
git -C "$blank" add -A
git -C "$blank" commit -q -m change
got="$(EVENT=pull_request BASE="$(git -C "$blank" rev-parse main~1)" "$blank/scripts/ci-plan.sh" 2>&1 | grep '^ui=')"
if [ "$got" != 'ui=true' ]; then echo "FAIL: ui-rule-trailing-blank-crlf: got $got"; failures=$((failures + 1)); else echo "ok: ui-rule-trailing-blank-crlf"; fi

# A ui rule takes no filter: a `go-only` there would be ignored and over-trigger, so the plan fails
# closed (also for a push, where ci-changed-modules.sh does not read the rules).
for bad in 'ui services/self-service/docs/contracts/ go-only' 'ui services/self-service/docs/contracts/ go-only\r'; do
  for ev in pull_request push; do
    badr="$tmp/badui"
    mkdir -p "$badr/scripts"
    cp "$here/ci-plan.sh" "$here/ci-changed-modules.sh" "$badr/scripts/"
    printf 'go 1.22\n\nuse (\n\t./pkg\n)\n' >"$badr/go.work"
    printf '%s\n' "$bad" >"$badr/scripts/ci-module-inputs.txt"
    git -C "$badr" init -q -b main
    git -C "$badr" config user.email t@example.com
    git -C "$badr" config user.name t
    git -C "$badr" config commit.gpgsign false
    git -C "$badr" add -A
    git -C "$badr" commit -q -m base
    if EVENT="$ev" BASE="$(git -C "$badr" rev-parse main)" "$badr/scripts/ci-plan.sh" >/dev/null 2>&1; then
      echo "FAIL: ui-rule-with-filter ($ev) must fail"; failures=$((failures + 1))
    else
      echo "ok: ui-rule-with-filter ($ev)"
    fi
    rm -rf "$badr"
  done
done

# The repository's real rules file declares the two external inputs of the UI tests (no fixture lines).
real="$tmp/real"
mkdir -p "$real/scripts"
cp "$here/ci-plan.sh" "$here/ci-changed-modules.sh" "$here/ci-module-inputs.txt" "$real/scripts/"
cp "$here/../go.work" "$real/go.work"
git -C "$real" init -q -b main
git -C "$real" config user.email t@example.com
git -C "$real" config user.name t
git -C "$real" config commit.gpgsign false
git -C "$real" add -A
git -C "$real" commit -q -m base
# real_ui_case <name> <file changed> <expected ui value>
real_ui_case() {
  local got
  git -C "$real" checkout -q -B "case-$1" main
  mkdir -p "$real/$(dirname "$2")"
  echo "$1" >>"$real/$2"
  git -C "$real" add -A
  git -C "$real" commit -q -m "$1"
  got="$(EVENT=pull_request BASE="$(git -C "$real" rev-parse main)" "$real/scripts/ci-plan.sh" 2>&1 | grep '^ui=')"
  if [ "$got" != "ui=$3" ]; then echo "FAIL: real-$1: got $got"; failures=$((failures + 1)); else echo "ok: real-$1"; fi
}
real_ui_case saga-fixture services/self-service/docs/contracts/saga-status-completed.json true
real_ui_case attachment-url-cases testdata/attachment-url/cases.json true
real_ui_case unrelated-docs docs/unrelated.md false
real_ui_case other-testdata testdata/customer-status/statuses.json false

# With the citation guard and a doc in the repository, the scripts job runs for the files the docs cite
# (and for a removed source file), not for every services/ source.
cited="$tmp/cited"
mkdir -p "$cited/scripts" "$cited/docs/interfaces/external" "$cited/services/a"
cp "$here/ci-plan.sh" "$here/ci-changed-modules.sh" "$here/check-external-doc-citations.sh" "$cited/scripts/"
printf 'go 1.22\n\nuse (\n\t./pkg\n\t./services/a\n)\n' >"$cited/go.work"
printf '# rules\n' >"$cited/scripts/ci-module-inputs.txt"
printf 'package a\n\nfunc F() {\n\treturn\n}\n' >"$cited/services/a/a.go"
printf 'package a\n\nfunc G() {\n\treturn\n}\n' >"$cited/services/a/other.go"
printf 'package a\n\nfunc H() {\n\treturn\n}\n' >"$cited/services/a/gone.go"
# shellcheck disable=SC2016 # literal backticks in the fixture
printf 'See `services/a/a.go:3` and `services/a/gone.go:3`.\n' >"$cited/docs/interfaces/external/x.md"
git -C "$cited" init -q -b main
git -C "$cited" config user.email t@example.com
git -C "$cited" config user.name t
git -C "$cited" config commit.gpgsign false
git -C "$cited" add -A
git -C "$cited" commit -q -m base
# cited_case <name> <add|rm> <file> <expected scripts value>
cited_case() {
  local got
  git -C "$cited" checkout -q -B "case-$1" main
  if [ "$2" = rm ]; then git -C "$cited" rm -q "$3"; else echo "$1" >>"$cited/$3"; git -C "$cited" add -A; fi
  git -C "$cited" commit -q -m "$1"
  got="$(EVENT=pull_request BASE="$(git -C "$cited" rev-parse main)" "$cited/scripts/ci-plan.sh" 2>&1 | grep '^scripts=')"
  if [ "$got" != "scripts=$4" ]; then echo "FAIL: cited-$1: got $got"; failures=$((failures + 1)); else echo "ok: cited-$1"; fi
}
cited_case source add services/a/a.go true
cited_case uncited-source add services/a/other.go false
cited_case removed-cited-source rm services/a/gone.go true
cited_case removed-uncited-source rm services/a/other.go true
cited_case doc add docs/interfaces/external/x.md true

# A failing module plan (here: go.work without modules) fails the plan instead of printing a default.
printf 'go 1.22\n' >"$repo/go.work"
if EVENT=push "$repo/scripts/ci-plan.sh" >/dev/null 2>&1; then
  echo "FAIL: broken-go-work must fail"; failures=$((failures + 1))
else
  echo "ok: broken-go-work"
fi

[ "$failures" -eq 0 ] && echo "all cases passed"
exit "$failures"
