# BFF runbook: RabbitMQ connections, broker loss, probes

## RabbitMQ connections

The BFF holds two AMQP connections, named in the RabbitMQ management UI
(Connections tab, "Client-provided connection name"):

| `connection_name` | Owner | What runs on it |
| --- | --- | --- |
| `tmf-bff-rpc` | RPC client (`pkg/rabbitmq` `RPCClient`, `WithConnectionName`) | RPC requests and replies, the publish channel pool, **and the debug consumer's channel** (`/ws/debug`; opened only while a debug client is connected) |
| `tmf-bff-events` | Events consumer (`cmd/server/main.go`, `dialNamed`) | the events consumer feeding `/ws/events`: by default (`EVENTS_QUEUE_MODE=shared`) the provisioned durable queue `q.bff.events` (one replica only); with the opt-in `EVENTS_QUEUE_MODE=exclusive` this replica's own exclusive, auto-delete, server-named queue (`amq.gen-...`, so every replica receives every event) |

Per BFF replica that is two connections, plus the channels on them. Neither docker-compose nor
the bff or RabbitMQ charts configure a connection limit, so none is enforced; size the broker's
`max_connections`/file descriptors for `2 x replicas` plus the other services if you add one.

### Exclusive events queue (opt-in `EVENTS_QUEUE_MODE=exclusive`)

The default is `shared` (one replica; the chart refuses `replicaCount` above 1 and the HPA). Only
switch to `exclusive` to scale the bff, and check two things first:

- **Configure rights.** The events consumer always declares its server-named queue actively, so the
  broker user needs configure/write/read on the vhost. `RABBITMQ_PASSIVE_DECLARE=true` covers only
  the exchanges (declared passively), never this queue. Without the rights the bff logs
  `failed to create event consumer` with `ACCESS_REFUSED`, `run()` returns the error and the pod
  crash-loops. Roll back by setting `env.eventsQueueMode` (chart) or `EVENTS_QUEUE_MODE` to `shared`.
- **Orphan queue.** The provisioned durable `q.bff.events` (tmf-gitops `rabbitmq/bff` Queue and
  Binding, locally `scripts/rabbitmq/definitions.json`) has no consumer in exclusive mode but keeps
  its `catalog_events` binding and grows without bound. Remove that Queue and Binding in the same
  change, or set `x-max-length` / `x-message-ttl` on it. If you roll back to `shared`, it must exist
  again.

## Debug feed (`/ws/debug`): no replay, failed start, observability

- **No replay.** The debug consumer exists only while a `/ws/debug` client is connected, and the
  hub's 50-message buffer only fills while a client is connected. A client that connects therefore
  sees **no traffic from before it connected**; the page starts empty and shows only what happens
  afterwards. This is by design (no permanent copy of all broker traffic).
- **Failed start.** If starting the debug consumer fails (logged `debug subscriber: failed to
  start the debug consumer`), the page shows "live" but stays empty. The start is retried on the
  **next client registration** (every `/ws/debug` connect, not only the first) and when the last
  client leaves. A user who sees an empty feed and that log line can reload the page, or connect a
  second client, to trigger a retry; the BFF has no timer-based retry and does not send the client
  an error message.
- **Visibility.** `debug subscriber: debug consumer started` / `stopped` log lines show whether the
  consumer runs. When the hub's broadcast queue is full it drops messages and logs
  `debug hub: broadcast queue full, N message(s) dropped so far` for the first drop and then each
  power of two. There is no metrics registry yet, so no gauge or counter is exported.
- **Shutdown.** A slow broker start never blocks shutdown: the consumer it builds is stopped as
  soon as the start returns.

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
`self-service-v<semver>-bff` image tags come from semantic-release on `main` and are picked up by the
tmf-gitops ImagePolicy (`^self-service-v(.*)-bff$`, `>=0.0.0-0`). Rollout order:

1. Release a self-service version containing the endpoints (any merge to `main` touching `services/self-service/**` or `pkg/**` releases at least a patch; see `docs/RELEASING.md`); wait for
   its `-bff` image.
2. Confirm tmf-gitops has moved the bff image tag to it.
3. Only then set `bff.probes.enabled: true` in the tmf-gitops values.

## Probes and the demo UI's API status indicator

The self-service nginx exposes the BFF readiness route publicly at `GET /readyz` on the UI origin
(`location = /readyz` in `ui/nginx.conf`, ahead of the SPA fallback; it proxies to the BFF's
`/readyz`). The sidebar's "API online/offline" indicator polls it every 10 s and shows offline after
two consecutive failures (non-200, a body other than `ok`, or no answer within 5 s). The only bodies
are `ok` (200) and `broker connection not ready` (503), so the route leaks nothing; `/healthz` is
not exposed.

**Pre-#402 BFF images answer 404 on `/readyz`** (the endpoints came with PR #402; see Probes above).
Against such an image the sidebar shows "API offline" permanently even though `/api` works. This is
independent of `bff.probes.enabled`: upgrade the BFF image to a release containing the endpoints
rather than treating the indicator as a fault.

## Rate limiting

Callers over their limit get `429` with `Retry-After`; the BFF logs `request rate limited` (scope,
key, rejected_total, throttled to the first and every 100th per scope). If real users are being
limited, check `RATE_LIMIT_TRUSTED_PROXIES` first (without the proxy listed, every anonymous caller
shares the proxy's address), then raise the scope's `RATE_LIMIT_*` values. `RATE_LIMIT_ENABLED=false`
turns the limits off without a rebuild. Details: [BFF_RATE_LIMITING.md](BFF_RATE_LIMITING.md).
