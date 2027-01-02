#!/usr/bin/env bash
# Failure-message tests for shellcheck.sh with stubbed shellcheck/docker on a restricted PATH (plain shell, no bats).
# shellcheck disable=SC2016 # stub bodies are single-quoted on purpose: $1 and $* must expand in the stub, not here
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/shellcheck.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0

# mkbin <dir> <tool>...: a PATH dir holding only the named real tools (so no real shellcheck/docker leaks in).
mkbin() {
  local d="$1" t
  shift
  mkdir -p "$d"
  for t in "$@"; do ln -s "$(command -v "$t")" "$d/$t"; done
}

# stub <dir> <name> <body>: an executable stub script.
stub() {
  printf '#!/usr/bin/env bash\n%s\n' "$3" >"$1/$2"
  chmod +x "$1/$2"
}

# run_case <name> <expected exit> <expected stderr substring> <unwanted substring or -> <bin dir>
run_case() {
  local name="$1" want="$2" needle="$3" unwanted="$4" bin="$5"
  PATH="$bin" "$BASH" "$script" >"$tmp/$name.out" 2>"$tmp/$name.err"
  local got=$?
  if [ "$got" -ne "$want" ] || { [ -n "$needle" ] && ! grep -qF -- "$needle" "$tmp/$name.err"; } ||
    { [ "$unwanted" != - ] && grep -qF -- "$unwanted" "$tmp/$name.err"; }; then
    echo "FAIL: $name: exit $got, want $want, stderr must contain '$needle'"
    sed 's/^/  /' "$tmp/$name.err"
    failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
}

base=(bash sed dirname)

# Nothing available.
mkbin "$tmp/none" "${base[@]}"
run_case nothing-installed 127 "shellcheck 0.12.0 not found" "found version" "$tmp/none"

# Wrong local version, no docker.
mkbin "$tmp/old" "${base[@]}"
stub "$tmp/old" shellcheck 'printf "ShellCheck - shell script analysis tool\nversion: 0.9.0\n"'
run_case wrong-version-no-docker 127 "shellcheck found version 0.9.0, need 0.12.0" "not found" "$tmp/old"

# Right local version is used (and exec'd with -x over the script files).
mkbin "$tmp/good" "${base[@]}"
stub "$tmp/good" shellcheck 'if [ "$1" = --version ]; then printf "version: 0.12.0\n"; exit 0; fi; echo "ran: $1" >&2; exit 0'
run_case right-version 0 "ran: -x" - "$tmp/good"

# Docker socket broken at `docker create`.
mkbin "$tmp/dk" "${base[@]}"
stub "$tmp/dk" docker 'echo "unable to upgrade to tcp, received 500" >&2; exit 1'
run_case docker-create-fails 127 "docker could not create the shellcheck 0.12.0 container" - "$tmp/dk"
run_case docker-create-hint 127 "shellcheck-v0.12.0.linux.x86_64.tar.xz" - "$tmp/dk"

# Docker broken at `docker cp`: the container is still removed.
mkbin "$tmp/cp" "${base[@]}"
stub "$tmp/cp" docker 'case "$1" in create) echo cid123;; cp) echo "cp failed" >&2; exit 1;; rm) echo "$*" >"'"$tmp"'/rm.log";; esac'
run_case docker-cp-fails 127 "docker could not copy scripts/" - "$tmp/cp"
if ! grep -q "rm -f cid123" "$tmp/rm.log" 2>/dev/null; then
  echo "FAIL: docker-cp-fails: container not removed"
  failures=$((failures + 1))
fi

# Working docker passes the container's exit status through.
mkbin "$tmp/ok" "${base[@]}"
stub "$tmp/ok" docker 'case "$1" in create) echo cid1;; start) exit 3;; esac'
run_case docker-start-status 3 "" - "$tmp/ok"

[ "$failures" -eq 0 ] && echo "all cases passed"
exit "$failures"
