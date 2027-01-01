#!/usr/bin/env bash
# Lints every shell script the way CI does (.github/workflows/ci.yml, job "Scripts"): shellcheck v0.12.0,
# `-x`, over scripts/*.sh and scripts/seed/*.sh.
#
# Uses a local shellcheck when it is exactly SHELLCHECK_VERSION, otherwise the pinned koalaman image
# through `docker create` + `docker cp` + `docker start`, so it needs a docker/podman socket but no bind
# mount (the devcontainer's remote Podman cannot mount the working tree). The whole scripts/ tree is
# copied in, so `-x` still follows `source` with the real relative paths, as in CI. Keep the version in
# step with SHELLCHECK_IMAGE in ci.yml.
set -euo pipefail

SHELLCHECK_VERSION="0.12.0"
SHELLCHECK_IMAGE="${SHELLCHECK_IMAGE:-koalaman/shellcheck:v${SHELLCHECK_VERSION}@sha256:58f379f5dc85dd049c9795f66706745f7cf9c8638f5149f4a5b87c0d42de4149}"

cd "$(dirname "${BASH_SOURCE[0]}")/.."

if command -v shellcheck >/dev/null 2>&1 &&
  grep -qx "version: ${SHELLCHECK_VERSION}" < <(shellcheck --version); then
  exec shellcheck -x scripts/*.sh scripts/seed/*.sh
fi

if command -v docker >/dev/null 2>&1; then
  files=(scripts/*.sh scripts/seed/*.sh)
  id="$(docker create -w /mnt "$SHELLCHECK_IMAGE" -x "${files[@]}")"
  trap 'docker rm -f "$id" >/dev/null 2>&1' EXIT
  docker cp scripts "$id:/mnt/scripts"
  docker start -a "$id"
  exit $?
fi

echo "shellcheck ${SHELLCHECK_VERSION} not found: install it or make docker available" >&2
exit 127
