#!/usr/bin/env bash
# Lints every shell script the way CI does (.github/workflows/ci.yml, job "Scripts"): shellcheck v0.10.0,
# `-x`, over scripts/*.sh and scripts/seed/*.sh.
#
# Uses a local shellcheck when it is exactly SHELLCHECK_VERSION, otherwise the pinned koalaman image
# (needs a docker/podman socket and a bind-mountable working tree). Keep the version in step with
# SHELLCHECK_IMAGE in ci.yml.
set -euo pipefail

SHELLCHECK_VERSION="0.10.0"
SHELLCHECK_IMAGE="${SHELLCHECK_IMAGE:-koalaman/shellcheck:v${SHELLCHECK_VERSION}}"

cd "$(dirname "${BASH_SOURCE[0]}")/.."

if command -v shellcheck >/dev/null 2>&1 &&
  shellcheck --version | grep -qx "version: ${SHELLCHECK_VERSION}"; then
  exec shellcheck -x scripts/*.sh scripts/seed/*.sh
fi

if command -v docker >/dev/null 2>&1; then
  exec docker run --rm -v "$PWD:/mnt" -w /mnt "$SHELLCHECK_IMAGE" -x scripts/*.sh scripts/seed/*.sh
fi

echo "shellcheck ${SHELLCHECK_VERSION} not found: install it or make docker available" >&2
exit 127
