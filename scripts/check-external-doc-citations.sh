#!/usr/bin/env bash
# Guard for the file:line citations in docs/interfaces/external/*.md.
#
# Every citation such as `services/x/internal/core/ports/ports.go:53` or `activation.go:97-106` must
# point at an existing file, inside that file's length, and the first and last cited line must be
# real code: a blank line, or a first line holding only a brace, means the code moved and the
# citation drifted (a last line may be the closing brace of the block). A bare or partial path (`ports.go`, `cmd/server/main.go`) is resolved against the
# full paths cited earlier in the same document, then against the repository's tracked files; a name
# that matches none, or several different files, is an error (write a longer path).
#
# Two more guards close the gaps of that check. A citation written in a shape the extractor does not
# parse (`file.go#L12`, `file.json:12`, any extension outside the list below) would be skipped and the
# guard still pass, so a source-file name followed by ':' or '#L' and a digit that the extractor did
# not take is an error. And a range can drift onto a neighbouring function with both ends still code,
# so when a citation is written as `Identifier` (`file:N-M`), the identifier (the last part of
# `pkg.Name`) must occur in the cited lines. A citation written as `Name`, path:line (the symbol, a
# comma, then the path) must hold that symbol on its first line: the line-only check cannot see a line
# that moved onto different code. The doc is joined into one line first, so a citation wrapped across
# a line break is still read as one.
#
# Backticks inside single quotes are literal on purpose: the citations and the grep pattern match
# Markdown code spans.
# shellcheck disable=SC2016
#
# Usage: check-external-doc-citations.sh [--self-test | --files] [docs-dir] [repo-root]
#   --files  print the repository files the docs cite (one per line, sorted) and check nothing; the CI
#            plan (ci-plan.sh) uses it to run the scripts job only when a cited file changes.
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

if [ "${1:-}" = "--self-test" ]; then
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  mkdir -p "$tmp/repo/pkg" "$tmp/docs"
  printf 'package a\n\nfunc F() {\n\treturn\n}\n' >"$tmp/repo/pkg/a.go"
  fails=0
  # expect <name> <pass|fail> <citation text>
  expect() {
    printf '%s\n' "See \`$3\`." >"$tmp/docs/x.md"
    if "$0" "$tmp/docs" "$tmp/repo" >/dev/null 2>&1; then got=pass; else got=fail; fi
    if [ "$got" != "$2" ]; then echo "self-test $1: want $2, got $got"; fails=$((fails + 1)); fi
  }
  expect good-line pass pkg/a.go:3
  expect good-range pass pkg/a.go:3-4
  expect bare-name pass a.go:3
  expect missing-file fail pkg/nope.go:1
  expect past-end fail pkg/a.go:9
  expect blank-start fail pkg/a.go:2-4
  expect brace-end pass pkg/a.go:3-5
  expect blank-end fail pkg/a.go:1-2
  expect lone-brace fail pkg/a.go:5
  expect reversed fail pkg/a.go:4-3
  expect symbol-in-range pass '`F` (`pkg/a.go:3-5`)'
  expect symbol-qualified pass '`a.F` (`pkg/a.go:3-5`)'
  expect symbol-outside-range fail '`G` (`pkg/a.go:3-5`)'
  expect symbol-not-identifier pass '`look up: ...` (`pkg/a.go:3-5`)'
  expect anchor-style fail pkg/a.go#L3
  expect unparsed-extension fail pkg/a.json:3
  expect unparsed-alongside-parsed fail 'pkg/a.go:3 and pkg/b.json:4'
  expect plain-port-not-a-citation pass 'pkg/a.go:3 and host.example:8080'
  expect symbol-match pass '`F`, pkg/a.go:3'
  expect symbol-match-backticked pass '(`F`, `pkg/a.go:3`)'
  expect symbol-drifted fail '`G`, pkg/a.go:3'
  expect symbol-partial-word fail '`unc`, pkg/a.go:3'
  expect symbol-partial-word-end fail '`fun`, pkg/a.go:3'
  # A citation wrapped across a line break must still be read as one (the doc is joined first).
  wrapped() {
    printf '%s\n' "See" "$3" "$4" >"$tmp/docs/x.md"
    if "$0" "$tmp/docs" "$tmp/repo" >/dev/null 2>&1; then got=pass; else got=fail; fi
    if [ "$got" != "$2" ]; then echo "self-test $1: want $2, got $got"; fails=$((fails + 1)); fi
  }
  wrapped wrapped-symbol-match pass '`F`,' 'pkg/a.go:3'
  wrapped wrapped-symbol-drifted fail '`G`,' 'pkg/a.go:3'
  wrapped wrapped-symbol-in-range pass '`F`' '(`pkg/a.go:3-5`)'
  wrapped wrapped-symbol-outside-range fail '`G`' '(`pkg/a.go:3-5`)'
  printf 'See `pkg/a.go:3` and `pkg/gone.go:1`.\n' >"$tmp/docs/x.md"
  if [ "$("$0" --files "$tmp/docs" "$tmp/repo")" != "pkg/a.go" ]; then
    echo "self-test files: want only pkg/a.go"; fails=$((fails + 1))
  fi
  [ "$fails" -eq 0 ] && echo "self-test ok"
  exit "$fails"
fi

mode=check
if [ "${1:-}" = "--files" ]; then mode=files; shift; fi
docs="${1:-$here/../docs/interfaces/external}"
root="${2:-$here/..}"
cd "$root" || exit 2
tracked="$(git ls-files 2>/dev/null)"
[ -n "$tracked" ] || tracked="$(find . -type f -not -path './.git/*' | sed 's|^\./||')"

# parsed: the extensions the extractor takes; anyshape: what looks like a citation of any source file.
parsed='go|ts|tsx|sql|yaml|yml|sh'
anyshape="[A-Za-z0-9_./-]+\\.($parsed|js|jsx|mjs|json|proto|py|java|md|mod|toml|css|html|tpl|conf)(:|#L)[0-9]+"

bad=0
total=0
for doc in "$docs"/*.md; do
  [ -e "$doc" ] || continue
  seen=""
  # Citations in a shape the extractor cannot parse (see the header).
  while IFS= read -r odd; do
    [ "$mode" = files ] || { echo "$doc: $odd: a citation shape the guard does not parse (use file:N or file:N-M)"; bad=$((bad + 1)); }
  done < <(grep -oE "$anyshape" "$doc" | grep -vE "^[A-Za-z0-9_./-]+\.($parsed):[0-9]+\$" || true)
  while IFS= read -r match; do
    # match is `Identifier` (`file:N-M` (the identifier, if any, must be in the range), `Name`, file:N
    # (the symbol must be on line N) or just file:N-M.
    cite="${match##*\`}"
    cite="${cite#, }"
    ident=""
    sym=""
    case "$match" in
      \`*\`,\ *) sym="${match#\`}"; sym="${sym%%\`*}" ;;
      \`*) ident="${match#\`}"; ident="${ident%%\`*}" ;;
    esac
    total=$((total + 1))
    ref="${cite%%:*}"
    span="${cite#*:}"
    start="${span%%-*}"
    end="${span##*-}"
    file=""
    if [ -f "$ref" ]; then
      file="$ref"
    else
      matches="$(printf '%s\n' "$seen" | grep -E "(^|/)${ref//./\\.}\$" | sort -u)"
      [ -n "$matches" ] || matches="$(printf '%s\n' "$tracked" | grep -E "(^|/)${ref//./\\.}\$")"
      if [ "$(printf '%s\n' "$matches" | grep -c .)" -eq 1 ]; then file="$matches"; fi
    fi
    if [ "$mode" = files ]; then [ -z "$file" ] || echo "$file"; continue; fi
    if [ -z "$file" ]; then
      echo "$doc: $cite: file not found or ambiguous"; bad=$((bad + 1)); continue
    fi
    case "$ref" in */*) seen="$seen"$'\n'"$file" ;; esac
    len="$(wc -l <"$file")"
    if [ "$start" -gt "$end" ] || [ "$start" -lt 1 ] || [ "$end" -gt "$len" ]; then
      echo "$doc: $cite: outside $file ($len lines)"; bad=$((bad + 1)); continue
    fi
    # The first line of a citation must be code (not blank, not a lone closing brace); the last may
    # be the closing brace of the cited block, but never blank.
    line="$(sed -n "${start}p" "$file")"
    if [ -z "${line//[[:space:]\{\}\(\)\[\],;]/}" ]; then
      echo "$doc: $cite: line $start of $file is blank or only a brace: '$line'"; bad=$((bad + 1))
    fi
    if [ -n "$sym" ] && ! grep -qE "(^|[^A-Za-z0-9_])${sym}([^A-Za-z0-9_]|\$)" <<<"$line"; then
      echo "$doc: $cite: line $start of $file does not hold symbol $sym: '$line'"; bad=$((bad + 1))
    fi
    line="$(sed -n "${end}p" "$file")"
    if [ "$end" != "$start" ] && [ -z "${line//[[:space:]]/}" ]; then
      echo "$doc: $cite: last line $end of $file is blank"; bad=$((bad + 1))
    fi
    span="$(sed -n "${start},${end}p" "$file")"
    if [[ "$ident" =~ ^[A-Za-z_][A-Za-z0-9_.]*$ ]] && ! grep -qwF -- "${ident##*.}" <<<"$span"; then
      echo "$doc: $cite: '$ident' does not occur in the cited lines of $file"; bad=$((bad + 1))
    fi
  done < <(tr '\n' ' ' <"$doc" | grep -oE "(\`[A-Za-z0-9_]+\`, \`?|\`[^\`]+\` ?\(\`)?[A-Za-z0-9_./-]+\.($parsed):[0-9]+(-[0-9]+)?")
done

if [ "$mode" = files ]; then exit 0; fi

[ "$total" -gt 0 ] || { echo "no citations found in $docs: the guard would be vacuous"; exit 1; }
if [ "$bad" -gt 0 ]; then echo "$bad bad citation(s) of $total"; exit 1; fi
echo "ok: $total citations"
