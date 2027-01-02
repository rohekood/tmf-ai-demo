# scripts/

Shell helpers (`pg-backup.sh`: Postgres backup/restore, see `docs/BACKUP_RESTORE.md`; coverage gate, Dockerfile Go-version guard, catalog and reference-data seeds (`scripts/seed/README.md`), smoke runs) and the
container build context for Postgres and RabbitMQ.

## Linting shell scripts with shellcheck

Every `scripts/*.sh` and `scripts/seed/*.sh` must be clean under
[shellcheck](https://www.shellcheck.net/) (0.12.0 or newer). It is a blocking check in
`.claude/harness.json`:

```sh
shellcheck -x scripts/*.sh scripts/seed/*.sh
```

Install it with one of:

- Debian/Ubuntu (devcontainer): `sudo apt-get install -y shellcheck` (check `shellcheck --version`).
  No current release ships 0.12.0 in its main archive (as of 2027-01): Debian 12 0.9.0, Debian 13
  0.10.0 (0.11.0 in trixie-backports), Ubuntu 22.04 0.8.0, Ubuntu 24.04 0.9.0, Ubuntu 26.04 0.11.0.
  On these, use the static binary below instead of the apt package.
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
