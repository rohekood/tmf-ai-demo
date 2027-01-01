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
# Usage: check-external-doc-citations.sh [--self-test] [docs-dir] [repo-root]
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
  [ "$fails" -eq 0 ] && echo "self-test ok"
  exit "$fails"
fi

docs="${1:-$here/../docs/interfaces/external}"
root="${2:-$here/..}"
cd "$root" || exit 2
tracked="$(git ls-files 2>/dev/null)"
[ -n "$tracked" ] || tracked="$(find . -type f -not -path './.git/*' | sed 's|^\./||')"

bad=0
total=0
for doc in "$docs"/*.md; do
  [ -e "$doc" ] || continue
  seen=""
  while IFS= read -r cite; do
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
    line="$(sed -n "${end}p" "$file")"
    if [ "$end" != "$start" ] && [ -z "${line//[[:space:]]/}" ]; then
      echo "$doc: $cite: last line $end of $file is blank"; bad=$((bad + 1))
    fi
  done < <(grep -oE '[A-Za-z0-9_./-]+\.(go|ts|tsx|sql|yaml|yml|sh):[0-9]+(-[0-9]+)?' "$doc")
done

[ "$total" -gt 0 ] || { echo "no citations found in $docs: the guard would be vacuous"; exit 1; }
if [ "$bad" -gt 0 ]; then echo "$bad bad citation(s) of $total"; exit 1; fi
echo "ok: $total citations"
