#!/usr/bin/env bash
# Fixture tests for check-dependabot-coverage.sh (plain shell, no bats).
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/check-dependabot-coverage.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0

# run_case <name> <expected exit> <go.work body> <dependabot entries as "eco dir" lines> <dockerfile paths...>
run_case() {
  local name="$1" want="$2" gowork="$3" entries="$4" d="$tmp/$1"
  shift 4
  mkdir -p "$d/.github"
  printf '%b' "$gowork" >"$d/go.work"
  {
    echo "version: 2"
    echo "updates:"
    while read -r eco dir; do
      [ -n "$eco" ] || continue
      printf '  - package-ecosystem: %s\n    directory: "%s"\n' "$eco" "$dir"
    done <<<"$entries"
  } >"$d/.github/dependabot.yml"
  local f
  for f in "$@"; do
    mkdir -p "$d/$(dirname "$f")"
    echo "FROM scratch" >"$d/$f"
  done
  "$script" "$d" >"$d/out" 2>&1
  local got=$?
  if [ "$got" -ne "$want" ]; then
    echo "FAIL: $name: exit $got, want $want"; sed 's/^/  /' "$d/out"
    failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
}

both=$'gomod /svc\ndocker /svc'
run_case covered 0 'go 1.26.2\n\nuse (\n\t./svc\n)\n' "$both" svc/Dockerfile
run_case single-line-use 0 'go 1.26.2\nuse ./svc\n' "$both" svc/Dockerfile
run_case missing-gomod 1 'go 1.26.2\n\nuse (\n\t./svc\n\t./new\n)\n' "$both" svc/Dockerfile
run_case missing-docker 1 'go 1.26.2\n\nuse (\n\t./svc\n)\n' "$both" svc/Dockerfile other/Dockerfile
run_case named-dockerfile 1 'go 1.26.2\n\nuse (\n\t./svc\n)\n' "$both" svc/Dockerfile scripts/postgres.Dockerfile
run_case variant-same-dir 0 'go 1.26.2\n\nuse (\n\t./svc\n)\n' "$both" svc/Dockerfile svc/Dockerfile.devissuer
run_case no-modules 1 'go 1.26.2\n' "$both" svc/Dockerfile
run_case no-dockerfiles 1 'go 1.26.2\n\nuse (\n\t./svc\n)\n' "$both"
run_case wrong-ecosystem 1 'go 1.26.2\n\nuse (\n\t./svc\n)\n' $'npm /svc\ndocker /svc' svc/Dockerfile

# Missing config files fail closed.
mkdir -p "$tmp/empty"
if "$script" "$tmp/empty" >/dev/null 2>&1; then
  echo "FAIL: missing inputs should exit 1"; failures=$((failures + 1))
else
  echo "ok: missing-inputs"
fi

# The real repository must pass.
if "$script" >/dev/null 2>"$tmp/real.err"; then
  echo "ok: real-repo"
else
  echo "FAIL: real repo"; sed 's/^/  /' "$tmp/real.err"; failures=$((failures + 1))
fi

[ "$failures" -eq 0 ] || { echo "$failures failure(s)"; exit 1; }
