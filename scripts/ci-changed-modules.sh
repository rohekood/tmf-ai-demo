#!/usr/bin/env bash
# Prints the go.work modules CI must check, as a compact JSON array (the matrix of .github/workflows/ci.yml).
# Usage: scripts/ci-changed-modules.sh [<base-ref>]   (run from anywhere; needs git history for <base-ref>)
#
# Without <base-ref> every module is listed. With one, only modules containing a file changed since
# the merge base are, except that a change to a shared input lists every module: go.work, go.work.sum,
# .golangci.yml, pkg/ (the shared library and its nested modules), scripts/ and the Go workflow itself.
# A module is also listed when a file it reads from outside its own directory changed, as declared in
# scripts/ci-module-inputs.txt (e.g. account-payment's contract test reads customer-management's sources).
# A rule may end in the filter `go-only`: only changed *.go, go.mod and go.sum files under the path count
# (not on `ui` rules). More than three fields is an error.
# The pseudo-module `ui` in that file lists the files the self-service UI tests read from outside
# services/self-service/ui/; it is never a go.work module, so it never appears in the matrix: only
# scripts/ci-plan.sh reads those lines (for its ui output).
# Fails closed: an unreadable go.work, no modules, or a failing git diff is an error, never "nothing to do".
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"
base="${1-}"

# Module directories, from the `use` entries of go.work (no Go toolchain needed).
# Handles `use ./x`, `use ( ... )` blocks (also `use (./x` on the opening line, comment-only lines
# in the block), trailing // comments, CRLF line endings and quoted ("..." or `...`) paths.
modules="$(awk '
  # One path per directive line (a quoted path may contain spaces): trim, unquote, drop ./ and a trailing /.
  function emit(p) {
    gsub(/^[ \t]+|[ \t]+$/, "", p)
    gsub(/^["`]|["`]$/, "", p)
    sub(/^\.\//, "", p)
    sub(/\/+$/, "", p)
    if (p != "") print p
  }
  { sub(/\r$/, ""); sub(/[ \t]*\/\/.*/, "") }
  blk && /^[ \t]*\)/ { blk = 0; next }
  blk { emit($0); next }
  /^[ \t]*use[ \t]*\(/ {
    rest = $0; sub(/^[ \t]*use[ \t]*\(/, "", rest)
    if (rest ~ /\)[ \t]*$/) sub(/\)[ \t]*$/, "", rest); else blk = 1
    emit(rest)
    next
  }
  /^[ \t]*use[ \t]+[^( \t]/ { rest = $0; sub(/^[ \t]*use[ \t]+/, "", rest); emit(rest) }
' go.work)"
# A module at the repository root (`use .`) cannot be matched by its path prefix: fail closed.
if grep -qxF '.' <<<"$modules"; then
  echo "FAIL: go.work uses the repository root (use .); only sub-directory modules are supported" >&2
  exit 1
fi
if [ -z "$modules" ]; then
  echo "FAIL: no modules found in go.work" >&2
  exit 1
fi

selected="$modules"
if [ -n "$base" ]; then
  # --no-renames: a moved file must list its old path too, or the module it left would not run.
  changed="$(git diff --name-only --no-renames "$base"...HEAD)"

  # Cross-module inputs: "<module|*> <path prefix>" lines of scripts/ci-module-inputs.txt, read (and
  # validated) even when a shared input already selects everything, so a typo cannot hide.
  inputs="scripts/ci-module-inputs.txt"
  if [ ! -r "$inputs" ]; then
    echo "FAIL: cannot read $inputs" >&2
    exit 1
  fi
  extra=""
  while read -r mod prefix filter more; do
    # A CRLF rules file must not leave a \r on the prefix or the filter (it would never match).
    mod="${mod%$'\r'}"
    prefix="${prefix%$'\r'}"
    filter="${filter%$'\r'}"
    more="${more%$'\r'}"
    case "$mod" in "" | "#"*) continue ;; esac
    if [ -z "$prefix" ] || { [ "$mod" != "*" ] && [ "$mod" != "ui" ] && ! grep -qxF "$mod" <<<"$modules"; }; then
      echo "FAIL: bad rule in $inputs: $mod $prefix" >&2
      exit 1
    fi
    # A directory written without the trailing slash would be an exact-file rule that never matches.
    if [ -d "$prefix" ] && [[ "$prefix" != */ ]]; then
      echo "FAIL: directory rule needs a trailing slash in $inputs: $mod $prefix" >&2
      exit 1
    fi
    if [ -n "$filter" ] && [ "$filter" != "go-only" ]; then
      echo "FAIL: unknown filter in $inputs: $mod $prefix $filter" >&2
      exit 1
    fi
    # A rule has at most three fields: a fourth would be silently ignored, so it is an error.
    if [ -n "$more" ]; then
      echo "FAIL: too many fields in $inputs: $mod $prefix $filter $more" >&2
      exit 1
    fi
    # ui rules feed scripts/ci-plan.sh, which takes no filter: one here would silently over-trigger.
    if [ "$mod" = "ui" ] && [ -n "$filter" ]; then
      echo "FAIL: a ui rule takes no filter in $inputs: $mod $prefix $filter" >&2
      exit 1
    fi
    while IFS= read -r f; do
      # go-only: only Go sources and module files count (an import guard does not read a README or a migration).
      if [ "$filter" = "go-only" ]; then
        case "${f##*/}" in *.go | go.mod | go.sum) ;; *) continue ;; esac
      fi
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
