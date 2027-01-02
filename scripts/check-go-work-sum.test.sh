#!/usr/bin/env bash
# Fixture tests for check-go-work-sum.sh (plain shell, no bats). A stub `go` stands in for the
# toolchain: `go vet` appends a line to go.work.sum when STUB_APPEND is set, as a real stale file would.
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0

mkdir -p "$tmp/bin"
cat >"$tmp/bin/go" <<'STUB'
#!/usr/bin/env bash
case "$1" in
  list) [ -n "${STUB_NO_MODULES:-}" ] || echo "$STUB_ROOT/mod" ;;
  build) ;;
  vet)
    [ -z "${STUB_VET_FAIL:-}" ] || exit 1
    [ -z "${STUB_APPEND:-}" ] || echo "example.com/new v1.0.0 h1:new=" >>"$STUB_ROOT/go.work.sum" ;;
esac
STUB
chmod +x "$tmp/bin/go"

# run_case <name> <expected exit> <initial go.work.sum ("none" = no file)> <expected go.work.sum after> [ENV=VAL...]
run_case() {
  local name="$1" want="$2" initial="$3" after="$4"
  shift 4
  local d="$tmp/$name"
  mkdir -p "$d/scripts" "$d/mod"
  cp "$here/check-go-work-sum.sh" "$d/scripts/"
  [ "$initial" = none ] || printf '%s\n' "$initial" >"$d/go.work.sum"
  env PATH="$tmp/bin:$PATH" STUB_ROOT="$d" "$@" "$d/scripts/check-go-work-sum.sh" >"$d/out" 2>&1
  local got=$?
  local content="none"
  [ ! -f "$d/go.work.sum" ] || content="$(cat "$d/go.work.sum")"
  if [ "$got" -ne "$want" ] || [ "$content" != "$after" ]; then
    echo "FAIL: $name: exit $got (want $want), go.work.sum '$content' (want '$after')"; sed 's/^/  /' "$d/out"
    failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
}

run_case up-to-date 0 "a h1:a=" "a h1:a="
run_case stale-is-caught-and-restored 1 "a h1:a=" "a h1:a=" STUB_APPEND=1
run_case missing-file-created-is-stale 1 none none STUB_APPEND=1
run_case no-modules 1 "a h1:a=" "a h1:a=" STUB_NO_MODULES=1
run_case vet-failure 1 "a h1:a=" "a h1:a=" STUB_VET_FAIL=1

[ "$failures" -eq 0 ] && echo "all cases passed"
exit "$failures"
