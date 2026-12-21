# BFF runbook: RabbitMQ connections, broker loss, probes

## RabbitMQ connections

The BFF holds two AMQP connections, named in the RabbitMQ management UI
(Connections tab, "Client-provided connection name"):

| `connection_name` | Owner | What runs on it |
| --- | --- | --- |
| `tmf-bff-rpc` | RPC client (`pkg/rabbitmq` `RPCClient`, `WithConnectionName`) | RPC requests and replies, the publish channel pool, **and the debug consumer's channel** (`/ws/debug`) |
| `tmf-bff-events` | Events consumer (`cmd/server/main.go`, `dialNamed`) | the `q.bff.events` consumer feeding `/ws/events` |

Per BFF replica that is two connections, plus the channels on them. Neither docker-compose nor
the bff or RabbitMQ charts configure a connection limit, so none is enforced; size the broker's
`max_connections`/file descriptors for `2 x replicas` plus the other services if you add one.

## Broker loss: fail fast, restart

The events consumer and the debug consumer have no in-process reconnect. When the broker drops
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

The chart (`releases/charts/bff`) wires both through `livenessProbe` / `readinessProbe` values
(set one to `{}` to omit it).
