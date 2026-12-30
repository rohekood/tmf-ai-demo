#!/usr/bin/env bash
# Prints the go.work modules CI must check, as a compact JSON array (the matrix of .github/workflows/ci.yml).
# Usage: scripts/ci-changed-modules.sh [<base-ref>]   (run from anywhere; needs git history for <base-ref>)
#
# Without <base-ref> every module is listed. With one, only modules containing a file changed since
# the merge base are, except that a change to a shared input lists every module: go.work, go.work.sum,
# .golangci.yml, pkg/ (the shared library and its nested modules), scripts/ and the Go workflow itself.
# A module is also listed when a file it reads from outside its own directory changed, as declared in
# scripts/ci-module-inputs.txt (e.g. account-payment's contract test reads customer-management's sources).
# Fails closed: an unreadable go.work, no modules, or a failing git diff is an error, never "nothing to do".
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
base="${1-}"

# Module directories, from the `use` entries of go.work (no Go toolchain needed).
# Handles `use ./x`, `use ( ... )` blocks and trailing // comments.
modules="$(awk '
  { sub(/[ \t]*\/\/.*/, "") }
  /^[ \t]*use[ \t]*\(/ { blk = 1; next }
  blk && /^[ \t]*\)/ { blk = 0; next }
  blk && NF { sub(/^\.\//, "", $1); print $1; next }
  /^[ \t]*use[ \t]+[^( \t]/ { sub(/^\.\//, "", $2); print $2 }
' go.work)"
if [ -z "$modules" ]; then
  echo "FAIL: no modules found in go.work" >&2
  exit 1
fi

selected="$modules"
if [ -n "$base" ]; then
  changed="$(git diff --name-only "$base"...HEAD)"

  # Cross-module inputs: "<module|*> <path prefix>" lines of scripts/ci-module-inputs.txt, read (and
  # validated) even when a shared input already selects everything, so a typo cannot hide.
  inputs="scripts/ci-module-inputs.txt"
  if [ ! -r "$inputs" ]; then
    echo "FAIL: cannot read $inputs" >&2
    exit 1
  fi
  extra=""
  while read -r mod prefix _; do
    # A CRLF rules file must not leave a \r on the prefix (it would never match).
    mod="${mod%$'\r'}"
    prefix="${prefix%$'\r'}"
    case "$mod" in "" | "#"*) continue ;; esac
    if [ -z "$prefix" ] || { [ "$mod" != "*" ] && ! grep -qxF "$mod" <<<"$modules"; }; then
      echo "FAIL: bad rule in $inputs: $mod $prefix" >&2
      exit 1
    fi
    # A directory written without the trailing slash would be an exact-file rule that never matches.
    if [ -d "$prefix" ] && [[ "$prefix" != */ ]]; then
      echo "FAIL: directory rule needs a trailing slash in $inputs: $mod $prefix" >&2
      exit 1
    fi
    while IFS= read -r f; do
      if [[ "$f" == "$prefix" || ( "$prefix" == */ && "$f" == "$prefix"* ) ]]; then
        extra="$extra$mod"$'\n'
        break
      fi
    done <<<"$changed"
  done <"$inputs"

  if grep -qE '^(go\.work|go\.work\.sum|\.golangci\.yml|\.github/workflows/ci\.yml)$|^(pkg|scripts)/' <<<"$changed"; then
    selected="$modules"
  else
    selected=""
    while IFS= read -r m; do
      if grep -q "^$m/" <<<"$changed" || grep -qxF -e "$m" -e '*' <<<"$extra"; then
        selected="${selected:+$selected$'\n'}$m"
      fi
    done <<<"$modules"
  fi
fi

printf '%s\n' "$selected" | awk 'BEGIN { printf "[" } NF { printf "%s\"%s\"", (n++ ? "," : ""), $0 } END { print "]" }'
