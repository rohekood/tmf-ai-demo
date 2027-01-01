#!/usr/bin/env bash
# Guard: .github/dependabot.yml must cover every Go module in go.work (gomod entry) and every
# directory holding a Dockerfile (docker entry), so a new service cannot be added without
# dependency updates. Fails closed: no go.work modules or no Dockerfiles is an error.
#
# Usage: check-dependabot-coverage.sh [root]   (root defaults to the repository root; it must
# hold go.work and .github/dependabot.yml; Dockerfiles are listed with git or, outside git, find).
set -euo pipefail

root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
cd "$root"

cfg=.github/dependabot.yml
if [ ! -f go.work ] || [ ! -f "$cfg" ]; then
  echo "FAIL: $root needs go.work and $cfg" >&2
  exit 1
fi

# "<ecosystem> <directory>" pairs declared in dependabot.yml.
declared="$(awk '
  /^[[:space:]]*-[[:space:]]+package-ecosystem:/ { eco = $NF }
  /^[[:space:]]+directory:/ { print eco, $NF }
' "$cfg" | tr -d '"')"

# Module directories from go.work (block or single-line `use`), as /<dir>.
modules="$(awk '
  /^use[[:space:]]*\(/ { inuse = 1; next }
  inuse && /^\)/ { inuse = 0; next }
  inuse { print $1; next }
  /^use[[:space:]]+[^(]/ { print $2 }
' go.work | sed 's|^\./||; s|^|/|')"

list_files() {
  if git rev-parse --is-inside-work-tree >/dev/null 2>&1 && [ "$(git rev-parse --show-toplevel)" = "$PWD" ]; then
    git ls-files -co --exclude-standard
  else
    find . -type f | sed 's|^\./||'
  fi
}
dockerdirs="$(list_files | { grep -Ei '(^|/)([^/]*\.)?dockerfile[^/]*$' || true; } | while IFS= read -r f; do
  d="$(dirname "$f")"
  if [ "$d" = . ]; then echo /; else echo "/$d"; fi
done | sort -u)"

if [ -z "$modules" ]; then
  echo "FAIL: no modules found in go.work" >&2
  exit 1
fi
if [ -z "$dockerdirs" ]; then
  echo "FAIL: no Dockerfiles found" >&2
  exit 1
fi

fail=0
while IFS= read -r d; do
  if ! grep -Fxq "gomod $d" <<<"$declared"; then
    echo "FAIL: go.work module $d has no gomod entry in $cfg" >&2
    fail=1
  fi
done <<<"$modules"
while IFS= read -r d; do
  if ! grep -Fxq "docker $d" <<<"$declared"; then
    echo "FAIL: Dockerfile directory $d has no docker entry in $cfg" >&2
    fail=1
  fi
done <<<"$dockerdirs"

if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "OK: $(wc -l <<<"$modules") go.work modules and $(wc -l <<<"$dockerdirs") Dockerfile directories covered by $cfg"
