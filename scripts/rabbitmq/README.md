# scripts/rabbitmq

The compose broker image (`Dockerfile`, `rabbitmq.conf`, `definitions.json`) provisions the topology the
services expect.

- `definitions.json` is hand-maintained and mirrors `tmf-gitops` `clusters/dev/release/rabbitmq`
  (the vhost is `/` here and `tmf` there, on purpose). Services not yet deployed by gitops may exist only here.
- Drift check: `scripts/check-rabbitmq-gitops-sync.sh <tmf-gitops checkout>` fails when a gitops queue,
  exchange or binding is missing from `definitions.json` or differs in durability/arguments.
  A reverse pass reports (lines starting `reverse:`) `definitions.json` objects gitops should have for the
  services it deploys, meaning every service with a `rabbitmq/<service>/` folder there: the dead-letter chain of
  each of that service's queues (the `x-dead-letter-exchange` exchange, the `<queue>.dlq` queues bound to it and
  those bindings) and every binding that targets one of its queues. Services without a gitops folder are not
  reported. Exit codes: 0 in sync, 1 differences, 2 usage or missing dependency.
  It needs `python3` with PyYAML (`pip install pyyaml` or `apt install python3-yaml`) and exits 2 with a
  message when it is missing. `tmf-gitops` is a separate repository, so it runs locally, not in this repository's CI;
  `scripts/check-rabbitmq-gitops-sync.test.sh` holds its fixture tests.
- The `guest`/`guest` user in `definitions.json` is for local development only; production credentials
  come from the gitops secrets.

## Probes and a deleted queue

A consumer whose queue is deleted on an open connection fails the service's `/healthz` and the pod restarts. With `RABBITMQ_PASSIVE_DECLARE=true` the restarted pod cannot recreate the queue, so it shows `CrashLoopBackOff` until the topology is restored (re-apply `definitions.json`).
