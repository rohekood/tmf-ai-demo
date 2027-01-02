# scripts/

Shell helpers (`pg-backup.sh`: Postgres backup/restore, see `docs/BACKUP_RESTORE.md`; coverage gate, Dockerfile Go-version guard, catalog and reference-data seeds (`scripts/seed/README.md`), smoke runs) and the
container build context for Postgres and RabbitMQ.

## Linting shell scripts with shellcheck

Every `scripts/*.sh` and `scripts/seed/*.sh` must be clean under
[shellcheck](https://www.shellcheck.net/) (exactly 0.12.0, the version CI pins; `scripts/shellcheck.sh` uses a local binary only when it is that version). It is a blocking check in
`.claude/harness.json`:

```sh
shellcheck -x scripts/*.sh scripts/seed/*.sh
```

`scripts/shellcheck.sh` runs the same lint as CI: a local 0.12.0 binary if there is one, otherwise the
pinned docker image. Its failure messages (wrong local version, broken docker socket) are covered by
`scripts/shellcheck.test.sh`, which stubs `shellcheck` and `docker` on a restricted `PATH`.

Install it with one of:

- Debian/Ubuntu (devcontainer): `sudo apt-get install -y shellcheck` (check `shellcheck --version`;
  distro packages are often not 0.12.0).
- macOS: `brew install shellcheck`.
- Any Linux, no root: download the static binary from
  <https://github.com/koalaman/shellcheck/releases> (`shellcheck-v0.12.0.linux.x86_64.tar.xz`),
  extract it and put `shellcheck` on your `PATH`.

Fix findings where possible. When a pattern is intentional, add a
`# shellcheck disable=SCxxxx # reason` directive with the reason (see
`check-dockerfile-go-version.test.sh` and `coverage-gate.sh`); never disable a rule without one.

## Compose smoke of a service on a remote Podman host

`DOCKER_HOST` points at a remote rootless Podman socket, so a few things that work on a local Docker
daemon do not. Workarounds when smoking a backend service (for example `services/appointment`) with
`docker compose`:

- **Do not bind-mount a script into `docker run`.** The mount source path is resolved on the Podman
  host, not in the devcontainer, so the file is not found. Pipe the script over stdin instead:
  `docker run -i --rm <image> sh -s < script.sh`.
- **Compute dates on the host.** The images are busybox based and its `date` has no relative
  expressions such as `date -d 'next monday'`. Compute the date on the host (GNU `date`) and pass it
  in as an argument or environment variable.
- **Override the Go toolchain when `go.work` is ahead of the image.** If `go.work` needs a newer Go
  than the Dockerfile's default, build with `--build-arg GO_VERSION=<x.y.z>` (compose:
  `build.args.GO_VERSION`) for the smoke run only; the committed `ARG GO_VERSION` is bumped by hand as
  described in the README (`scripts/check-dockerfile-go-version.sh`).
