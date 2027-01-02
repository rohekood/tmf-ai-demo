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

local_version=""
if command -v shellcheck >/dev/null 2>&1; then
  local_version="$(shellcheck --version | sed -n 's/^version: //p')"
  if [[ "$local_version" == "$SHELLCHECK_VERSION" ]]; then
    exec shellcheck -x scripts/*.sh scripts/seed/*.sh
  fi
fi

# One line for every failure below: the pinned version and the way to get it without docker.
install_hint="install shellcheck ${SHELLCHECK_VERSION} (static binary: https://github.com/koalaman/shellcheck/releases, shellcheck-v${SHELLCHECK_VERSION}.linux.x86_64.tar.xz) or make a working docker available"

if command -v docker >/dev/null 2>&1; then
  files=(scripts/*.sh scripts/seed/*.sh)
  if ! id="$(docker create -w /mnt "$SHELLCHECK_IMAGE" -x "${files[@]}")"; then
    echo "scripts/shellcheck.sh: docker could not create the shellcheck ${SHELLCHECK_VERSION} container (broken socket or image pull failure); ${install_hint}" >&2
    exit 127
  fi
  trap 'docker rm -f "$id" >/dev/null 2>&1' EXIT
  if ! docker cp scripts "$id:/mnt/scripts"; then
    echo "scripts/shellcheck.sh: docker could not copy scripts/ into the shellcheck ${SHELLCHECK_VERSION} container; ${install_hint}" >&2
    exit 127
  fi
  docker start -a "$id"
  exit $?
fi

if [[ -n "$local_version" ]]; then
  echo "shellcheck found version ${local_version}, need ${SHELLCHECK_VERSION}: ${install_hint}" >&2
else
  echo "shellcheck ${SHELLCHECK_VERSION} not found: ${install_hint}" >&2
fi
exit 127
