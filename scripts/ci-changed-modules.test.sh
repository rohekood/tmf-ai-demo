#!/usr/bin/env bash
# Fixture tests for ci-changed-modules.sh (plain shell, no bats): a throwaway git repo with a
# go.work of three modules, one commit on main and one change per case on top of it.
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0

# new_repo <dir> <go.work file> <inputs file>: a git repo with the script, those two files and one commit on main.
new_repo() {
  local repo="$1"
  mkdir -p "$repo/scripts"
  cp "$here/ci-changed-modules.sh" "$repo/scripts/"
  cp "$2" "$repo/go.work"
  cp "$3" "$repo/scripts/ci-module-inputs.txt"
  git -C "$repo" init -q -b main
  git -C "$repo" config user.email t@example.com
  git -C "$repo" config user.name t
  git -C "$repo" config commit.gpgsign false
  git -C "$repo" add -A
  git -C "$repo" commit -q -m base
}

printf 'go 1.22\n\nuse (\n\t./pkg\n\t./services/a\n\t./services/b\n)\n' >"$tmp/go.work"
printf '# comment\n\nservices/b services/a/shared/\nservices/b services/a/one.txt\nui docs/ui-only/\nui docs/ui.json\nservices/b docs/goonly/ go-only\n* docs/interfaces/\n' >"$tmp/inputs.txt"
new_repo "$tmp/repo" "$tmp/go.work" "$tmp/inputs.txt"
repo="$tmp/repo"

# run_case <name> <expected stdout> <base-ref or ""> <file to change, "" for none>
run_case() {
  local name="$1" want="$2" base="$3" file="$4"
  git -C "$repo" checkout -q -B "case-$name" main
  if [ -n "$file" ]; then
    mkdir -p "$repo/$(dirname "$file")"
    echo "$name" >>"$repo/$file"
    git -C "$repo" add -A
    git -C "$repo" commit -q -m "$name"
  fi
  local got
  got="$("$repo/scripts/ci-changed-modules.sh" ${base:+"$base"} 2>&1)"
  if [ "$got" != "$want" ]; then
    echo "FAIL: $name: got $got, want $want"
    failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
}

all='["pkg","services/a","services/b"]'
run_case no-base "$all" "" ""
run_case one-module '["services/a"]' main services/a/x.go
run_case other-module '["services/b"]' main services/b/deep/y.go
run_case unrelated-file '[]' main docs/readme.md
run_case prefix-lookalike '[]' main services/ab/x.go
run_case pkg-change "$all" main pkg/z.go
run_case go-work-change "$all" main go.work
run_case go-work-sum-change "$all" main go.work.sum
run_case nested-pkg-change "$all" main pkg/sub/deep.go
run_case scripts-nested-change "$all" main scripts/sub/x.sh
run_case scripts-change "$all" main scripts/coverage-gate.sh
run_case workflow-change "$all" main .github/workflows/ci.yml
run_case golangci-change "$all" main .golangci.yml

# Cross-module inputs (scripts/ci-module-inputs.txt of the fixture).
run_case input-dir '["services/a","services/b"]' main services/a/shared/x.go
run_case input-dir-only-consumer-added '["services/b"]' main services/b/q.go
run_case input-file '["services/a","services/b"]' main services/a/one.txt
run_case input-file-lookalike '["services/a"]' main services/a/one.txt2
run_case input-dir-lookalike '["services/a"]' main services/a/sharedx/y.go
run_case input-dir-substring-lookalike '[]' main vendor/services/a/shared/x.go
# go-only rules: Go sources and module files select, anything else under the path does not.
run_case go-only-go-file '["services/b"]' main docs/goonly/deep/x.go
run_case go-only-go-mod '["services/b"]' main docs/goonly/go.mod
run_case go-only-go-sum '["services/b"]' main docs/goonly/sub/go.sum
run_case go-only-readme '[]' main docs/goonly/README.md
run_case go-only-sql '[]' main docs/goonly/migrations/1.sql
run_case go-only-go-lookalike '[]' main docs/goonly/x.gox
# The ui pseudo-module is a valid rule target but never selects a go.work module or enters the matrix.
run_case ui-input-dir-not-in-matrix '[]' main docs/ui-only/cases.json
run_case ui-input-file-not-in-matrix '[]' main docs/ui.json
run_case input-star "$all" main docs/interfaces/x.json
run_case input-star-lookalike '[]' main docs/interfaces.md

# A bad or missing rules file fails closed, also when a shared input selects everything anyway.
# (a fourth field is never ignored; a ui rule takes no filter, ci-plan.sh would not honour it)
for bad in 'services/nope services/a/' 'services/b' 'services/b services/a/ gofiles' \
  'services/b services/a/ go-only extra' 'services/b services/a/ extra' 'ui docs/ui-only/ go-only'; do
  printf '%s\n' "$bad" >"$tmp/bad.txt"
  new_repo "$tmp/bad" "$tmp/go.work" "$tmp/bad.txt"
  mkdir -p "$tmp/bad/pkg"
  echo x >>"$tmp/bad/pkg/x.go"
  git -C "$tmp/bad" add -A
  git -C "$tmp/bad" commit -q -m change
  if "$tmp/bad/scripts/ci-changed-modules.sh" main~1 >/dev/null 2>&1; then
    echo "FAIL: bad-rule '$bad' must fail"; failures=$((failures + 1))
  else
    echo "ok: bad-rule '$bad'"
  fi
  rm -rf "$tmp/bad"
done
# A CRLF rules file still matches (the \r is not part of the prefix).
sed 's/$/\r/' "$tmp/inputs.txt" >"$tmp/crlf.txt"
new_repo "$tmp/crlf" "$tmp/go.work" "$tmp/crlf.txt"
mkdir -p "$tmp/crlf/services/a/shared"
echo x >>"$tmp/crlf/services/a/shared/x.go"
echo x >>"$tmp/crlf/docs-file"
git -C "$tmp/crlf" add -A
git -C "$tmp/crlf" commit -q -m change
got="$("$tmp/crlf/scripts/ci-changed-modules.sh" main~1 2>&1)"
if [ "$got" != '["services/a","services/b"]' ]; then
  echo "FAIL: crlf-rules: got $got"; failures=$((failures + 1))
else
  echo "ok: crlf-rules"
fi
rm -rf "$tmp/crlf"
# A CRLF go-only line keeps a \r on the filter (and, after trailing blanks, on a lone last field): both are stripped.
# crlf_go_only_case <name> <rules line, printf format> <file changed> <expected stdout>
crlf_go_only_case() {
  local name="$1" got
  # shellcheck disable=SC2059 # the rules line is a printf format with \r escapes
  printf "$2" >"$tmp/crlf-go.txt"
  new_repo "$tmp/crlf" "$tmp/go.work" "$tmp/crlf-go.txt"
  mkdir -p "$tmp/crlf/$(dirname "$3")"
  echo x >>"$tmp/crlf/$3"
  git -C "$tmp/crlf" add -A
  git -C "$tmp/crlf" commit -q -m change
  got="$("$tmp/crlf/scripts/ci-changed-modules.sh" main~1 2>&1)"
  if [ "$got" != "$4" ]; then
    echo "FAIL: $name: got $got, want $4"; failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
  rm -rf "$tmp/crlf"
}
crlf_go_only_case crlf-go-only-go-file 'services/b docs/goonly/ go-only\r\n' docs/goonly/x.go '["services/b"]'
crlf_go_only_case crlf-go-only-readme 'services/b docs/goonly/ go-only\r\n' docs/goonly/README.md '[]'
crlf_go_only_case crlf-go-only-trailing-blank 'services/b docs/goonly/ go-only \r\n' docs/goonly/x.go '["services/b"]'
crlf_go_only_case crlf-no-filter-trailing-blank 'services/b docs/goonly/ \r\n' docs/goonly/README.md '["services/b"]'

# A directory rule without the trailing slash fails (it would be an exact-file rule that never matches).
printf 'services/b services/a/shared\n' >"$tmp/noslash.txt"
new_repo "$tmp/bad" "$tmp/go.work" "$tmp/noslash.txt"
mkdir -p "$tmp/bad/services/a/shared"
echo x >"$tmp/bad/services/a/shared/x.go"
git -C "$tmp/bad" add -A
git -C "$tmp/bad" commit -q -m dir
if "$tmp/bad/scripts/ci-changed-modules.sh" main~1 >/dev/null 2>&1; then
  echo "FAIL: dir-rule-without-slash must fail"; failures=$((failures + 1))
else
  echo "ok: dir-rule-without-slash"
fi
rm -rf "$tmp/bad"
new_repo "$tmp/bad" "$tmp/go.work" "$tmp/inputs.txt"
git -C "$tmp/bad" rm -q -f scripts/ci-module-inputs.txt
git -C "$tmp/bad" commit -q -m rm
if "$tmp/bad/scripts/ci-changed-modules.sh" main~1 >/dev/null 2>&1; then
  echo "FAIL: missing-inputs-file must fail"; failures=$((failures + 1))
else
  echo "ok: missing-inputs-file"
fi
rm -rf "$tmp/bad"

# A file moved from module A to module B lists A too (git diff would report only the new path
# without --no-renames, so A would not run). The content is identical, i.e. a pure rename.
new_repo "$tmp/ren" "$tmp/go.work" "$tmp/inputs.txt"
mkdir -p "$tmp/ren/services/a"
printf 'package a\n\nfunc Moved() {}\n' >"$tmp/ren/services/a/moved.go"
git -C "$tmp/ren" add -A
git -C "$tmp/ren" commit -q -m "add moved.go"
git -C "$tmp/ren" branch -f base-with-file
git -C "$tmp/ren" checkout -q -b rename
mkdir -p "$tmp/ren/services/b"
git -C "$tmp/ren" mv services/a/moved.go services/b/moved.go
git -C "$tmp/ren" commit -q -m rename
got="$("$tmp/ren/scripts/ci-changed-modules.sh" base-with-file 2>&1)"
if [ "$got" != '["services/a","services/b"]' ]; then
  echo "FAIL: rename-selects-both-modules: got $got"; failures=$((failures + 1))
else
  echo "ok: rename-selects-both-modules"
fi
rm -rf "$tmp/ren"

# go_work_case <name> <expected stdout> <go.work content, printf format>: the fixture repo with that go.work.
go_work_case() {
  local name="$1" want="$2"
  # shellcheck disable=SC2059 # the go.work content is a printf format with \n escapes
  printf "$3" >"$repo/go.work"
  local got
  got="$("$repo/scripts/ci-changed-modules.sh" 2>&1)"
  if [ "$got" != "$want" ]; then
    echo "FAIL: $name: got $got, want $want"; failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
  git -C "$repo" checkout -q -- go.work
}
# go.work syntax variants: single-line use, trailing comments.
go_work_case go-work-syntax "$all" 'go 1.22\n\nuse ./pkg // shared\nuse ./services/a\n\nuse (\n\t./services/b // last\n)\n'
# CRLF line endings must not leave a \r in a module name (invalid JSON matrix).
go_work_case go-work-crlf "$all" 'go 1.22\r\n\r\nuse (\r\n\t./pkg\r\n\t./services/a\r\n)\r\nuse ./services/b\r\n'
# Quoted paths (also with a space), double quotes and backticks.
# shellcheck disable=SC2016 # backticks are literal go.work quoting
go_work_case go-work-quoted '["pkg","a b","services/b"]' 'go 1.22\n\nuse (\n\t"./pkg"\n\t"./a b"\n\t`./services/b`\n)\n'
go_work_case go-work-quoted-single '["pkg"]' 'go 1.22\n\nuse "./pkg"\n'
# `use (./a` with the first path on the opening line, and the all-on-one-line form.
go_work_case go-work-paren-first-line "$all" 'go 1.22\n\nuse (./pkg\n\t./services/a\n\t./services/b\n)\n'
go_work_case go-work-one-line-block "$all" 'go 1.22\n\nuse (./pkg)\nuse (./services/a)\nuse ( ./services/b )\n'
# Comment-only and blank lines inside a block are not modules.
go_work_case go-work-block-comments "$all" 'go 1.22\n\nuse (\n\t// shared\n\t./pkg\n\n\t// services\n\t./services/a\n\t./services/b\n)\n'
# A trailing slash is dropped; the module name must equal the directory prefix used for matching.
go_work_case go-work-trailing-slash "$all" 'go 1.22\n\nuse ./pkg/\nuse ./services/a/\nuse ./services/b/\n'
# `use .` (the repository root) cannot be matched by path prefix: fail closed, not a stray ".".
printf 'go 1.22\n\nuse .\nuse ./pkg\n' >"$repo/go.work"
if "$repo/scripts/ci-changed-modules.sh" >/dev/null 2>&1; then
  echo "FAIL: go-work-use-dot must fail"; failures=$((failures + 1))
else
  echo "ok: go-work-use-dot"
fi
git -C "$repo" checkout -q -- go.work

# Fail closed: an empty go.work and an unknown base are errors, not an empty matrix.
printf 'go 1.22\n' >"$repo/go.work"
if "$repo/scripts/ci-changed-modules.sh" >/dev/null 2>&1; then
  echo "FAIL: empty-go-work must fail"; failures=$((failures + 1))
else
  echo "ok: empty-go-work"
fi
git -C "$repo" checkout -q -- go.work
if "$repo/scripts/ci-changed-modules.sh" no-such-ref >/dev/null 2>&1; then
  echo "FAIL: unknown-base must fail"; failures=$((failures + 1))
else
  echo "ok: unknown-base"
fi

# The repository's own rules against its own go.work: every cross-module read found in the Go tests.
new_repo "$tmp/real" "$here/../go.work" "$here/ci-module-inputs.txt"
repo="$tmp/real"
# real_case <name> <file changed> <modules that must be selected, comma separated>
real_case() {
  local name="$1" file="$2" want="$3" got m
  git -C "$repo" checkout -q -B "real-$name" main
  mkdir -p "$repo/$(dirname "$file")"
  echo "$name" >>"$repo/$file"
  git -C "$repo" add -A
  git -C "$repo" commit -q -m "$name"
  got="$("$repo/scripts/ci-changed-modules.sh" main 2>&1)"
  for m in ${want//,/ }; do
    if ! grep -qF "\"$m\"" <<<"$got"; then
      echo "FAIL: real-$name: $m not selected in $got"; failures=$((failures + 1)); return
    fi
  done
  if grep -qF '"ui"' <<<"$got"; then
    echo "FAIL: real-$name: the ui pseudo-module is in the matrix: $got"; failures=$((failures + 1)); return
  fi
  echo "ok: real-$name"
}
real_case bff-walks-helm-charts releases/charts/bff/values.yaml services/self-service/bff
real_case account-payment-reads-customer-management services/customer-management/internal/domain/x.go services/account-payment,services/customer-management
real_case ui-external-attachment-fixture testdata/attachment-url/cases.json services/party-management
real_case bff-reads-saga-fixtures services/self-service/docs/contracts/saga-status-completed.json services/self-service/bff,services/pocv,services/order-management
real_case order-management-reads-pocv-doc services/pocv/docs/ARCHITECTURE.md services/order-management
real_case quote-reads-shopping-cart services/shopping-cart/internal/core/domain/cart.go services/quote,services/shopping-cart
real_case import-guards-walk-services services/rating/internal/x.go pkg,services/pocv,services/rating
# Every tests/e2e service of the rules selects tests/e2e. The list is spelled out (not read from the rules file)
# so that dropping any one line fails here; scripts/check-e2e-module-inputs.sh keeps it in step with the e2e build.
for svc in customer-management party-management product-catalog-management shopping-cart pocv qualification pricing order-management resource-allocation; do
  real_case "e2e-builds-$svc" "services/$svc/x.go" "services/$svc,tests/e2e"
done
real_case import-guards-walk-tests tests/e2e/x.go pkg,services/pocv
# A JSON-only change under tests/contract/ selects exactly the four modules that read the checkout-rounding fixture (no pkg: the tests/ rule is go-only).
git -C "$repo" checkout -q -B real-contract-json-only main
mkdir -p "$repo/tests/contract"
echo '{}' >>"$repo/tests/contract/checkout-rounding.json"
git -C "$repo" add -A
git -C "$repo" commit -q -m contract-json-only
got="$("$repo/scripts/ci-changed-modules.sh" main 2>&1)"
want='["services/billing-invoicing","services/pocv","services/pricing","services/rating"]'
if [ "$got" != "$want" ]; then
  echo "FAIL: real-contract-json-only: got $got, want $want"; failures=$((failures + 1))
else
  echo "ok: real-contract-json-only"
fi
# The import guards read Go sources only: a non-Go file under services/ or tests/ selects neither pkg nor pocv.
real_case_absent() { # <name> <file changed> <module that must NOT be selected>
  local name="$1" file="$2" got
  git -C "$repo" checkout -q -B "real-$name" main
  mkdir -p "$repo/$(dirname "$file")"
  echo "$name" >>"$repo/$file"
  git -C "$repo" add -A
  git -C "$repo" commit -q -m "$name"
  got="$("$repo/scripts/ci-changed-modules.sh" main 2>&1)"
  if grep -qF "\"$3\"" <<<"$got"; then
    echo "FAIL: real-$name: $3 selected in $got"; failures=$((failures + 1))
  else
    echo "ok: real-$name"
  fi
}
real_case_absent import-guards-ignore-readme services/rating/README.md pkg
real_case_absent import-guards-ignore-migration services/rating/internal/migrations/1_x.sql services/pocv
real_case import-guards-go-mod services/rating/go.mod pkg,services/pocv
real_case pocv-reads-self-service-contracts services/self-service/docs/contracts/new.json services/pocv
real_case pkg-erasure-docs-personal-data docs/architecture/PERSONAL_DATA.md pkg
real_case pkg-erasure-docs-secrets docs/PRODUCTION_SECRETS.md pkg
real_case pkg-erasure-docs-backup docs/BACKUP_RESTORE.md pkg
real_case pgtest-reads-audit-migration services/customer-management/internal/infrastructure/postgres/migrations/x.sql pkg/erasure/pgtest,services/customer-management
real_case interface-contracts docs/interfaces/billing.json services/account-payment,services/quote,pkg
real_case shared-fixtures testdata/customer-status/statuses.json services/party-management,services/customer-management,services/product-catalog-management
# A customer-management change selects exactly its readers, not unrelated services.
git -C "$repo" checkout -q -B real-narrow main
mkdir -p "$repo/services/customer-management"
echo n >>"$repo/services/customer-management/x.go"
git -C "$repo" add -A
git -C "$repo" commit -q -m narrow
want='["pkg","services/account-payment","services/customer-management","services/pocv","tests/e2e"]'
got="$("$repo/scripts/ci-changed-modules.sh" main 2>&1)"
if [ "$got" != "$want" ]; then
  echo "FAIL: real-narrow: got $got, want $want"; failures=$((failures + 1))
else
  echo "ok: real-narrow"
fi

# Every path of the repository's rules exists in the checkout (a renamed or deleted input must not
# leave a rule that silently never matches), and a directory rule ends in /.
while read -r mod prefix _; do
  case "$mod" in "" | "#"*) continue ;; esac
  if [ ! -e "$here/../$prefix" ]; then
    echo "FAIL: rules: $prefix does not exist"; failures=$((failures + 1))
  elif [ -d "$here/../$prefix" ] && [[ "$prefix" != */ ]]; then
    echo "FAIL: rules: directory $prefix lacks a trailing /"; failures=$((failures + 1))
  fi
done <"$here/ci-module-inputs.txt"
echo "ok: rules paths exist"

# The tests/e2e lines must also match what tests/e2e builds, both ways (scripts/check-e2e-module-inputs.sh).
"$here/check-e2e-module-inputs.sh" || failures=$((failures + 1))
# The guard itself: a missing line and a stale line both fail.
mkdir "$tmp/e2e-guard"
grep -v 'services/pricing/' "$here/ci-module-inputs.txt" >"$tmp/no-pricing.txt"
if "$here/check-e2e-module-inputs.sh" "$here/../tests/e2e" "$tmp/no-pricing.txt" >/dev/null 2>&1; then
  echo "FAIL: e2e guard must fail on a missing line"; failures=$((failures + 1))
else
  echo "ok: e2e guard missing line"
fi
{ cat "$here/ci-module-inputs.txt"; echo 'tests/e2e services/gone/'; } >"$tmp/stale.txt"
if "$here/check-e2e-module-inputs.sh" "$here/../tests/e2e" "$tmp/stale.txt" >/dev/null 2>&1; then
  echo "FAIL: e2e guard must fail on a stale line"; failures=$((failures + 1))
else
  echo "ok: e2e guard stale line"
fi

# Parser robustness (scratch e2e dirs): a wrapped call is parsed, a commented-out call is not counted, no calls fails.
e2e_case() { # <name> <want: pass|fail> <inputs file> <go source>
  mkdir "$tmp/e2e-$1"
  printf '%s\n' "$4" >"$tmp/e2e-$1/x_test.go"
  if "$here/check-e2e-module-inputs.sh" "$tmp/e2e-$1" "$3" >/dev/null 2>&1; then got=pass; else got=fail; fi
  if [ "$got" = "$2" ]; then echo "ok: e2e guard $1"; else echo "FAIL: e2e guard $1 (want $2, got $got)"; failures=$((failures + 1)); fi
}
printf 'tests/e2e services/a/\n' >"$tmp/in-a.txt"
printf 'tests/e2e services/a/\ntests/e2e services/b/\n' >"$tmp/in-ab.txt"
call_a='s.buildService("a", "../../services/a/cmd/server", "../../services/a")'
e2e_case single-call pass "$tmp/in-a.txt" "$call_a"
wrapped_b='s.buildService(
	"b",
	"../../services/b/cmd/server",
	"../../services/b",
)'
one_b='s.buildService("b", "../../services/b/cmd/server", "../../services/b")'
e2e_case wrapped-new-service fail "$tmp/in-a.txt" "$call_a
$wrapped_b"
e2e_case wrapped-listed-service pass "$tmp/in-ab.txt" "$call_a
$wrapped_b"
e2e_case commented-call-not-counted fail "$tmp/in-ab.txt" "$call_a
// $one_b"
e2e_case block-commented-call-not-counted fail "$tmp/in-ab.txt" "$call_a
/* $one_b
*/"
e2e_case trailing-comment-with-quotes-not-counted fail "$tmp/in-ab.txt" "$call_a
foo() // see buildService(\"b\", \"../../services/b/cmd/x\", \"x\")"
e2e_case trailing-comment-after-call-kept pass "$tmp/in-ab.txt" "$call_a
$one_b // builds b \"quoted\" // and more"
e2e_case slashes-in-string-kept pass "$tmp/in-a.txt" 's.buildService("a", "../../services/a/cmd/server", "http://x//y") // c'
# Comment/string tracking: // inside a block comment, raw strings (backticks, also across lines), rune literals.
e2e_case slashes-in-block-comment-call-kept pass "$tmp/in-ab.txt" "$call_a
/* see http://x */ $one_b"
e2e_case multiline-block-comment-slashes-call-kept pass "$tmp/in-ab.txt" "$call_a
/* first // line
   second line http://x */ $one_b"
e2e_case multiline-block-comment-call-not-counted fail "$tmp/in-ab.txt" "$call_a
/* first
// $one_b
*/"
e2e_case raw-string-slashes-call-kept pass "$tmp/in-ab.txt" "$call_a
x := \`http://x\` ; $one_b"
e2e_case raw-string-lone-quote-call-kept pass "$tmp/in-ab.txt" "$call_a
x := \`http://x \\\"\` ; $one_b"
e2e_case raw-string-lone-quote-only-call pass "$tmp/in-a.txt" "x := \`a \" b\` ; $call_a"
e2e_case multiline-raw-string-call-kept pass "$tmp/in-ab.txt" "$call_a
x := \`line // one
line \" two\`
$one_b"
e2e_case multiline-raw-string-commented-call-counted-as-text pass "$tmp/in-a.txt" "x := \`
// not a comment
\`
$call_a"
e2e_case rune-quote-comment-not-counted fail "$tmp/in-ab.txt" "$call_a
r := '\"' // $one_b"
e2e_case rune-quote-call-kept pass "$tmp/in-ab.txt" "$call_a
r := '\"'; $one_b"
e2e_case rune-escaped-quote-comment-not-counted fail "$tmp/in-ab.txt" "$call_a
r := '\\'' // $one_b"
e2e_case comment-after-raw-string-not-counted fail "$tmp/in-ab.txt" "$call_a
x := \`a\` // $one_b"
e2e_case rune-backtick-call-next-line-kept pass "$tmp/in-ab.txt" "$call_a
r := '\`'
$one_b"
e2e_case backtick-in-line-comment-call-kept pass "$tmp/in-ab.txt" "$call_a
// a stray \` in a comment
$one_b"
e2e_case rune-backtick-next-line-comment-not-counted fail "$tmp/in-ab.txt" "$call_a
r := '\`'
// $one_b"
e2e_case backtick-in-line-comment-next-line-comment-not-counted fail "$tmp/in-ab.txt" "$call_a
// a stray \` in a comment
// $one_b"
e2e_case unparsable-call-shape fail "$tmp/in-a.txt" "$call_a
s.buildService(name, svcPath, srcDir)"
e2e_case zero-calls fail "$tmp/in-a.txt" "package e2e"
# The comment/raw-string state is per file: an unterminated /* in the first of two files must not hide the second's calls.
mkdir "$tmp/e2e-two-files"
printf '%s\n/* never closed\n' "$call_a" >"$tmp/e2e-two-files/a_test.go"
printf '%s\n' "$one_b" >"$tmp/e2e-two-files/b_test.go"
if "$here/check-e2e-module-inputs.sh" "$tmp/e2e-two-files" "$tmp/in-a.txt" >/dev/null 2>&1; then
  echo "FAIL: e2e guard unterminated block comment must not hide the next file's call"; failures=$((failures + 1))
else
  echo "ok: e2e guard unterminated block comment per file"
fi
mkdir "$tmp/e2e-empty"
if "$here/check-e2e-module-inputs.sh" "$tmp/e2e-empty" "$tmp/in-a.txt" >/dev/null 2>&1; then
  echo "FAIL: e2e guard must fail on an empty dir"; failures=$((failures + 1))
else
  echo "ok: e2e guard empty dir"
fi

[ "$failures" -eq 0 ] && echo "all cases passed"
exit "$failures"
