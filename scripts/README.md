# scripts/

Shell helpers (`pg-backup.sh`: Postgres backup/restore, see `docs/BACKUP_RESTORE.md`; coverage gate, Dockerfile Go-version guard, catalog seed, smoke runs) and the
container build context for Postgres and RabbitMQ.

## Linting shell scripts with shellcheck

Every `scripts/*.sh` and `scripts/seed/*.sh` must be clean under
[shellcheck](https://www.shellcheck.net/) (0.10.0 or newer). It is a blocking check in
`.claude/harness.json`:

```sh
shellcheck -x scripts/*.sh scripts/seed/*.sh
```

Install it with one of:

- Debian/Ubuntu (devcontainer): `sudo apt-get install -y shellcheck` (check `shellcheck --version`;
  older distro packages may be below 0.10.0).
- macOS: `brew install shellcheck`.
- Any Linux, no root: download the static binary from
  <https://github.com/koalaman/shellcheck/releases> (`shellcheck-v0.10.0.linux.x86_64.tar.xz`),
  extract it and put `shellcheck` on your `PATH`.

Fix findings where possible. When a pattern is intentional, add a
`# shellcheck disable=SCxxxx # reason` directive with the reason (see
`check-dockerfile-go-version.test.sh` and `coverage-gate.sh`); never disable a rule without one.
