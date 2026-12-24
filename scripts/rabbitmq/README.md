# scripts/rabbitmq

The compose broker image (`Dockerfile`, `rabbitmq.conf`, `definitions.json`) provisions the topology the
services expect.

- `definitions.json` is hand-maintained and mirrors `tmf-gitops` `clusters/dev/release/rabbitmq`
  (the vhost is `/` here and `tmf` there, on purpose). Services not yet deployed by gitops may exist only here.
- Drift check: `scripts/check-rabbitmq-gitops-sync.sh <tmf-gitops checkout>` fails when a gitops queue,
  exchange or binding is missing from `definitions.json` or differs in durability/arguments.
  It needs `python3` with PyYAML (`pip install pyyaml` or `apt install python3-yaml`) and exits 2 with a
  message when it is missing. `tmf-gitops` is a separate repository, so it runs locally, not in this repository's CI;
  `scripts/check-rabbitmq-gitops-sync.test.sh` holds its fixture tests.
- The `guest`/`guest` user in `definitions.json` is for local development only; production credentials
  come from the gitops secrets.
