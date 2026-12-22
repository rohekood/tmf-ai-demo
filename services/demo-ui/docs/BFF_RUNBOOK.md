# BFF runbook: RabbitMQ connections, broker loss, probes

## RabbitMQ connections

The BFF holds two AMQP connections, named in the RabbitMQ management UI
(Connections tab, "Client-provided connection name"):

| `connection_name` | Owner | What runs on it |
| --- | --- | --- |
| `tmf-bff-rpc` | RPC client (`pkg/rabbitmq` `RPCClient`, `WithConnectionName`) | RPC requests and replies, the publish channel pool, **and the debug consumer's channel** (`/ws/debug`; opened only while a debug client is connected) |
| `tmf-bff-events` | Events consumer (`cmd/server/main.go`, `dialNamed`) | the `q.bff.events` consumer feeding `/ws/events` |

Per BFF replica that is two connections, plus the channels on them. Neither docker-compose nor
the bff or RabbitMQ charts configure a connection limit, so none is enforced; size the broker's
`max_connections`/file descriptors for `2 x replicas` plus the other services if you add one.

## Broker loss: fail fast, restart

The debug consumer (the `#` bindings feeding `/ws/debug`) runs only while at least one debug client is connected: it is started when the first `/ws/debug` client registers and stopped, with its queue, when the last one leaves; with no client the BFF also skips all debug broadcast work for RPCs. The events consumer and a running debug consumer have no in-process reconnect. When the broker drops
either of them, the BFF logs `broker connection lost, exiting so the orchestrator restarts the
BFF`, shuts the HTTP server down (5 s grace) and **exits non-zero**. The orchestrator restarts it,
which re-creates every connection and subscription:

- Kubernetes: the default `restartPolicy: Always`. During a long outage the pod goes through
  CrashLoopBackOff (capped at 5 minutes) and converges once the broker is back.
- docker-compose: `restart: unless-stopped` on `bff`.

The exit error names what was lost and the AMQP reason (for example `events consumer: broker
connection lost: Exception (320) Reason: "CONNECTION_FORCED - broker shutdown"`). If the HTTP
shutdown also fails, the error carries both (the loss and `server forced to shutdown: ...`).

Effects while it restarts:

- Open `/ws/events` and `/ws/debug` WebSockets are closed. The UI clients reconnect on their own
  (`useEventsWebSocket` / `useDebugWebSocket` retry with backoff for a bounded number of attempts,
  then show offline), so a normal restart needs no user action; after a long outage reload the page.
- In-flight `/api` calls fail; callers retry. Other replicas keep serving.
- The RPC client reconnects by itself, but the debug consumer shares the RPC connection: an RPC
  connection drop therefore also ends the debug consumer and **exits the BFF** despite the RPC
  client's own reconnect. This is intended: one restart re-establishes everything.

Diagnose with the BFF log (the loss line above), the broker's own log, and the Connections tab
(both `tmf-bff-*` names should be present again after the restart).

## Probes

Unauthenticated, outside `/api`:

| Endpoint | Meaning |
| --- | --- |
| `GET /healthz` | Liveness: 200 while the process serves HTTP. Deliberately broker-free, so a broker outage does not get pods killed on top of restarting. |
| `GET /readyz` | Readiness: 200 while the RPC connection is open, 503 while it is not (starting, or the RPC client is reconnecting). A Service stops routing `/api` to a pod that is not ready. |

The chart (`releases/charts/bff`) wires them through `startupProbe` (`/healthz`, 2 s x 30 =
60 s to first answer), `livenessProbe` and `readinessProbe` values (set one to `{}` to omit it).

**Probes are opt-in (`probes.enabled`, default `false`).** Images older than the release that
added `/healthz` and `/readyz` answer 404, so liveness would kill the pod (CrashLoop). Chart and
image are versioned independently: chart versions are bumped by hand in `Chart.yaml`, while
`demo-ui-v<semver>-bff` image tags come from semantic-release on `main` and are picked up by the
tmf-gitops ImagePolicy (`^demo-ui-v(.*)-bff$`, `>=0.0.0-0`). Rollout order:

1. Release a demo-ui version containing the endpoints (a `feat:`/`fix:` merge to `main`); wait for
   its `-bff` image.
2. Confirm tmf-gitops has moved the bff image tag to it.
3. Only then set `bff.probes.enabled: true` in the tmf-gitops values.
