# Kubernetes Deployment Guide

This guide explains how to configure `customer-management` and `party-management` services with
Postgres and RabbitMQ connections in Kubernetes.

## 1. Create a Secret for Sensitive Data
Avoid using plain `ConfigMaps` for passwords. Use a `Secret`.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: tmf-secrets
type: Opaque
stringData:
  # Connection Strings (format: postgres://user:password@host:port/db)
  CUSTOMER_DB_URL: "postgres://user:password@postgres-host:5432/customer_db?sslmode=disable"
  PARTY_DB_URL: "postgres://user:password@postgres-host:5432/party_db?sslmode=disable"
  
  # RabbitMQ (format: amqp://user:password@host:port/)
  RABBITMQ_URL: "amqp://user:password@rabbitmq-host:5672/"
```

## 2. Deploy Customer Management
The Customer Management service expects `DB_URL` and `RABBIT_URL`.

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: customer-management
spec:
  replicas: 1
  selector:
    matchLabels:
      app: customer-management
  template:
    metadata:
      labels:
        app: customer-management
    spec:
      containers:
        - name: server
          image: ghcr.io/<your-org>/customer-management:latest
          env:
            - name: DB_URL
              valueFrom:
                secretKeyRef:
                  name: tmf-secrets
                  key: CUSTOMER_DB_URL
            - name: RABBIT_URL
              valueFrom:
                secretKeyRef:
                  name: tmf-secrets
                  key: RABBITMQ_URL
          ports:
            - containerPort: 8080
```

## 3. Deploy Party Management
The Party Management service expects `POSTGRES_URL` and `RABBITMQ_URL`.

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: party-management
spec:
  replicas: 1
  selector:
    matchLabels:
      app: party-management
  template:
    metadata:
      labels:
        app: party-management
    spec:
      containers:
        - name: server
          image: ghcr.io/<your-org>/party-management:latest
          env:
            - name: POSTGRES_URL
              valueFrom:
                secretKeyRef:
                  name: tmf-secrets
                  key: PARTY_DB_URL
            - name: RABBITMQ_URL
              valueFrom:
                secretKeyRef:
                  name: tmf-secrets
                  key: RABBITMQ_URL
          ports:
            - containerPort: 8080
```

> [!NOTE]
> Ensure that the variable names (`DB_URL`, `POSTGRES_URL`) match exactly what is defined in the
> application code.

## 4. Resources, autoscaling, disruption budgets and network policies (Helm charts)

Every chart under `releases/charts/` (`bff`, `credit-check`, `customer-management`, `demo-ui`,
`party-management`, `pocv`, `pricing`, `product-catalog-management`, `qualification`,
`service-catalog`, `shopping-cart`, and the `mock-*` stand-ins) sets these in `values.yaml`; the
umbrella `tmf-platform` passes them through under each alias key.

### Requests and limits

| Chart | cpu request | memory request | memory limit |
|-------|-------------|----------------|--------------|
| bff, customer-management, party-management, product-catalog-management, qualification, shopping-cart, pricing, pocv, credit-check, service-catalog | 25m | 64Mi | 256Mi |
| demo-ui (nginx) | 10m | 32Mi | 256Mi |
| mock-* | 10m | 32Mi | 128Mi (unchanged) |

There is no CPU limit on purpose (a limit only throttles a briefly busy Go service). Override under
`resources:`. The bff and demo-ui values were measured (next section); the other Go services'
values are conservative starting points (their e2e peak RSS was 8-29 MiB): check them against
`kubectl top` once a real workload runs.

#### Measured bff and nginx memory (task `measure-bff-nginx-memory`)

Method: the compose stack (`rabbitmq`, `credit-check`, `bff`, `demo-ui`, and the dev `token-issuer`
for tokens the BFF accepts) in a rootless Podman devcontainer, with the containers capped at the
chart limits (`mem_limit`/`memswap_limit` 256m for bff, 128m for demo-ui in the first runs, 256m for
demo-ui afterwards). A small Go load generator ran as a container on the compose network and:

- opened N WebSocket clients to `/ws/events` **through nginx** (`demo-ui`), staged up from 10 to 3000,
  each stage held 40 s, with 500 distinct users (so about N/500 sockets per user) and a token minted
  by the dev issuer per user (`access_token.<jwt>` subprotocol);
- published 200 events/s (about 1 KB each, routing key `evt.catalog.offering.updated`, header
  `X-User-ID` = a random user) to the `catalog_events` exchange, so the BFF fanned each out to the
  sockets of that user (at 2000 sockets about 800 deliveries/s);
- ran 30 HTTP workers (about 50 ms think time) through nginx: `/`, `/index.html`, `/config.js`, an SPA
  route, `/readyz`, and authenticated `/api/offerings` and `/api/catalogs` (no catalog services were
  running, so those API calls ended in the BFF's RPC error path).

`docker stats --no-stream` was sampled every 2 s for `bff` and `demo-ui`; peaks per stage (MiB, the
memory-limit usage `docker stats` reports, page cache included; a cgroup `memory.peak` read for
nginx agreed within 5 %):

| WebSocket clients | bff peak | nginx peak (128Mi run) | nginx peak (256Mi run) |
|-------------------|----------|------------------------|------------------------|
| 10 | 12 | 23 | n/a |
| 50 | 19 | 26 | n/a |
| 100 | 27 | 28 | 26 |
| 250 | 35 | 31 | n/a |
| 500 | 61 | 46 | 40 |
| 1000 | 108 | 72 | 66 |
| 2000 | 158 | 80 | 89 |
| 3000 | n/a | n/a | 112 (bff 205) |

(bff peaks from the first run; the second run, a fresh bff, gave 19 / 47 / 89 / 143 / 205 MiB at 100 /
500 / 1000 / 2000 / 3000.) With the 128Mi nginx limit a separate 4000-socket run **OOM-killed nginx**
(OOMKilled; every socket was dropped, so the bff peak of 204 MiB in that run is not a steady 4000-socket
figure). No run up to 2000 sockets at 128Mi (nginx) / 256Mi (bff), nor the 3000-socket run at 256Mi,
restarted or OOM-killed anything.

Reading: bff grows about 0.07 MiB per socket (1 KiB read/write buffers, send queue, goroutines) on a
~8 MiB base; nginx about 0.045 MiB per socket (two connections and proxy buffers each) on a base of
~20 MiB that depends on the node: `worker_processes auto` starts one worker per node CPU (24 here).
Chosen design point: 1000 concurrent browser sockets per replica (far above a demo's tens of users).

- bff 256Mi: 2.4x headroom at 1000 sockets (2.9x in the other run), 1.6x at 2000. Kept.
- demo-ui nginx 128Mi: only 1.8x at 1000 sockets, and a bigger node (more workers) raises the base.
  **Raised to 256Mi** (3.5x at 1000, 2.9x at 2000, no OOM up to 3000 sockets). The memory request
  (32Mi) is unchanged: idle use is 20-27 MiB.
- Past about 2000 sockets per replica, run more replicas (`autoscaling`) or raise the bff limit.

### HPA and PDB (off by default)

- `autoscaling.enabled` renders an `autoscaling/v2` HorizontalPodAutoscaler (CPU target 80 %,
  `minReplicas: 1`, `maxReplicas: 3`, optional memory target and `behavior`). While it is on, the
  Deployment omits `replicas` so the HPA owns the count. It needs metrics-server and the CPU
  request above. Every chart is still `replicaCount: 1` and the HPA stays off by default: turn it
  on per service deliberately. It is not available for the `mock-*` charts (a mock must stay a
  single consumer). The `bff` has an HPA and PDB like the others (see the bff fan-out below).
- What makes more than one replica safe, and what does not:
  - The `FOR UPDATE SKIP LOCKED` claim covers only the seven outbox relays (customer-management,
    party-management, shopping-cart, pricing, product-catalog-management, pocv, qualification):
    replicas never publish the same outbox row twice.
  - The pocv timeout monitor is a separate loop: it lists stale sagas without a lock, then
    re-reads each saga under `SELECT ... FOR UPDATE` and only transitions it while it is still
    pending and stale, so the replica that loses the race does nothing.
  - Command and RPC consumers read from named durable queues, so replicas are competing
    consumers: each message is delivered to one replica (at-least-once, so a message can be
    redelivered). Redelivery is safe where the handler is idempotent: pocv saga transitions
    re-check state under the row lock and ignore a repeated reply, qualification derives the
    session id from the correlation id so a redelivery maps to the same session, and the catalog
    price sync into shopping-cart is an upsert, and so are the CRUD creates:
    - customer-management (customer, interaction), party-management (Individual, Organization) and
      product-catalog-management (offering, specification, catalog, category) derive the id of an
      id-less create as a UUIDv5 of the entity kind and the message's AMQP correlation id
      (`rabbitmq.DeriveCreateID`; `RPCClient` sets a fresh one per request, unlike the
      `X-Correlation-ID` header, which can span several commands). A redelivery or retry therefore
      hits the primary key of the row the first delivery committed and the handler replies with that
      row, the same success as the first time. Per service:
      - customer-management and party-management: a payload that carries an id uses it as given,
        and a repeat still conflicts on the primary key (`ALREADY_EXISTS`); only an id-less create
        gets the derived id.
      - product-catalog-management: the create handlers ignore any id in the payload and always
        use the derived one, so there is no caller-supplied id path.
    - The reply of a create (first delivery or redelivery) is the row read back from Postgres
      after the commit (microsecond timestamps in UTC), whereas the `evt.*.created` event in the
      outbox is published inside the transaction from the entity the handler built (nanosecond
      timestamps, a caller-supplied offset kept, child timestamps possibly unset). Consumers must
      not diff an event against a reply. The read-back is one extra indexed read per create, after
      the commit on the primary, and it is outside the transaction on purpose: if it fails the
      handler logs a warning (`create committed but read-back failed`, with the entity id and the
      error) and replies with the built entity. See each service's `docs/ARCHITECTURE.md`
      ("Create replies versus events").
    - Limits, the only remaining ways a redelivery can still duplicate or mis-answer a create:
      - A message published without a correlation id (the RPC client's fire-and-forget publish
        sets none) has nothing stable to derive from, so it gets a random id and a redelivery
        inserts a duplicate. Every current publisher of these creates is an RPC request, so each
        carries one. `Publisher.Publish` is different: it copies the flow-wide `X-Correlation-ID`
        header into the AMQP correlation id, so a create sent that way would share one id across
        a flow (the reuse limit below).
      - A publisher that reuses one correlation id for two different creates of the same kind gets
        the first row back for the second create (same derived id, so the second insert hits the
        first row's primary key and the reply is that row). Every publisher must use a fresh
        correlation id per create; the seed script (`scripts/seed/seed-catalog.sh`) does.
    - A redelivery can happen at any replica count (a consumer crash or a nack before the ack), so
      this duplicate risk is not specific to scaling: one replica has it too and more replicas do
      not create it. It now applies only to the limits above.
  - shopping-cart: cart commands (add item, remove item, price update) are a read-modify-write of
    the cart. Each runs in one transaction holding a per-cart Postgres advisory lock
    (`pg_advisory_xact_lock` on the cart id, taken before the cart is read), so concurrent commands
    for the same cart, in one replica or several, are serialised and none is lost; commands for
    different carts do not block each other. The lock is released at commit or rollback. A command
    that locks several carts (a nested `WithCartLock`) must take them in ascending cart id order,
    because opposite orders deadlock between replicas (40P01): a nested lock on a cart not yet held
    whose id is lower than one the transaction already holds fails with the permanent
    `ErrLockOrder` before touching the database. Using a ctx captured from a finished transaction
    fails with `ErrStaleCartTx`. Covered by real-database concurrency tests in the repository
    package.
  - bff, fan-out: every replica must receive every event, because it pushes each event to its own
    `/ws/events` websocket clients. The default `env.eventsQueueMode: shared` (`EVENTS_QUEUE_MODE`)
    consumes the one provisioned durable queue `q.bff.events` (the user needs no declare right):
    each event reaches one replica only, so the chart fails to render this mode with
    `autoscaling.enabled=true` or `replicaCount` above 1, which keeps the HPA exclusive-only.
    `env.eventsQueueMode: exclusive` is the opt-in that lets the bff scale: each replica declares
    its own exclusive, auto-delete, server-named queue bound to `catalog_events` (`evt.#`),
    `ex.domain.order` (`evt.order.saga.#`) and `ex.domain.market` (`evt.qual.#`), so every replica
    gets every event and `replicaCount`/the HPA can be anything. Covered by a real-broker test with
    two bff consumers and one websocket client each. Switching to exclusive has two preconditions:
    - The RabbitMQ user needs configure/write/read rights to declare a queue and bind it. In the
      GitOps deployment topology is provisioned by the topology operator and the app user's
      permissions are not declared there, so verify them first. `RABBITMQ_PASSIVE_DECLARE=true`
      covers only the exchanges (declared passively; they must exist): the server-named queue is
      always declared actively. Without the rights the bff exits at startup (ACCESS_REFUSED) and the
      pod crash-loops (see `services/demo-ui/docs/BFF_RUNBOOK.md`).
    - The provisioned durable queue `q.bff.events` then has no consumer but keeps its bindings,
      so it would grow without bound (no max-length or TTL). In the SAME change that switches the
      mode, remove that Queue and its Bindings from the broker topology (tmf-gitops
      `clusters/dev/release/rabbitmq/bff`; locally `scripts/rabbitmq/definitions.json`), or give it
      `x-max-length` / `x-message-ttl`. The local compose stack keeps the default (shared) and
      is unaffected; whoever sets `EVENTS_QUEUE_MODE=exclusive` there gets the same orphan queue
      from `definitions.json`.

    Consequences of exclusive mode:
    - The queue disappears with the replica's connection. Events published while a replica is
      disconnected are not queued for it and are lost to its clients; the bff has no in-process
      reconnect (it exits and the pod restarts with a fresh queue), and its websocket clients
      reconnect and refetch. This is acceptable for a push stream of UI refresh hints.
    - A handler error drops that event for that replica (auto-ack, no retries, no
      dead-letter queue).
  - demo-ui is nginx serving static files (no database, no queues), so it is stateless and safe to
    scale.
  - Each replica of a database-backed service opens up to `dbPool.maxOpenConns` Postgres
    connections, so keep `maxReplicas x maxOpenConns`, summed over all services, below Postgres
    `max_connections`.
- `podDisruptionBudget.enabled` renders a policy/v1 PDB with `maxUnavailable: 1` (never blocks a
  drain, even with a single replica). Set `minAvailable` (takes precedence) only with two or more
  replicas, otherwise a node drain waits for the pod forever.

### NetworkPolicy (off by default)

`networkPolicy.enabled` renders one NetworkPolicy per chart selecting that chart's pods, with
ingress and egress both restricted. It needs a CNI that enforces NetworkPolicy.

| Chart | Ingress allowed | Egress allowed (besides DNS to kube-system) |
|-------|-----------------|---------------------------------------------|
| bff | demo-ui pods of the release, `ingress-nginx` namespace (port `service.port`) | RabbitMQ 5672/5671, HTTPS 443 (Auth0 JWKS) |
| demo-ui | `ingress-nginx` namespace (80) | bff pods of the release, 8080 |
| customer-management, party-management | `ingress-nginx` namespace (`service.port`) | Postgres 5432, RabbitMQ 5672/5671 |
| pocv, pricing, product-catalog-management, shopping-cart | none (consumers) | Postgres 5432, RabbitMQ 5672/5671 |
| credit-check | none (answers commands over the broker) | RabbitMQ 5672/5671 (no database) |
| service-catalog | none until callers are listed (`networkPolicy.ingress.from`; REST API on `service.port`) | Postgres 5432, RabbitMQ 5672/5671 (publishes only) |
| qualification | none | Postgres 5432, RabbitMQ 5672/5671, Redis 6379 |
| mock-* | none | RabbitMQ 5672/5671 |

So only the services that use the broker or database get an egress rule to them; everything else
(for example demo-ui) cannot reach RabbitMQ or Postgres at all. In the GitOps deployment
(`tmf-gitops`, `clusters/dev`) RabbitMQ, Postgres and Redis run outside the cluster, so the default
`to: []` means "any destination on that port": pin them with `networkPolicy.egress.<backend>.to`
(for example an `ipBlock` for the broker host) and adjust `ports` if the URLs in the secrets use
other ports. `networkPolicy.ingress.from` and `networkPolicy.egress.extra` accept raw peers and
rules. Kubelet probes originate from the node; CNIs that do not exempt host traffic need an
ingress peer for the node CIDR.

#### Prometheus scraping and OTLP traces

Only `customer-management` and `party-management` expose Prometheus metrics (`/metrics`, served on
the same HTTP port as `/health`, which is `service.port`: 8081 for customer-management, 8080 for
party-management) and only they export OpenTelemetry traces
(`otlptracegrpc`, endpoint from `OTEL_EXPORTER_OTLP_ENDPOINT`, default port 4317). The other
services (bff, qualification, pocv, product-catalog-management, shopping-cart) expose neither
today.

- Ingress: with `networkPolicy.enabled`, a Prometheus pod cannot scrape `/metrics`. Ingress is
  `none` for pocv, product-catalog-management, shopping-cart and qualification (and the mocks),
  and `ingress-nginx` only for customer-management and party-management, so scraping is blocked
  wherever a service exposes metrics. To allow it, list the Prometheus pods under
  `networkPolicy.ingress.from` (there is no `ingress.extra`; `from` is the key). A Helm list
  replaces the default, so keep the `ingress-nginx` peer when overriding it for
  customer-management and party-management:

  ```yaml
  networkPolicy:
    enabled: true
    ingress:
      from:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: ingress-nginx
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: monitoring   # your Prometheus namespace
  ```

  The rule opens the chart's service port (`service.port`, or `health.port` for the consumers).
- Egress: the default egress allows only DNS, the broker, the database (and Redis, HTTPS for the
  charts listed above), so the OTLP exporter (gRPC, 4317) to a collector is dropped. Allow it with
  `networkPolicy.egress.extra` on customer-management and party-management, for example:

  ```yaml
  networkPolicy:
    egress:
      extra:
        - to:
            - namespaceSelector:
                matchLabels:
                  kubernetes.io/metadata.name: monitoring
          ports:
            - protocol: TCP
              port: 4317
  ```

`scripts/check-helm-charts.sh` needs `python3` with PyYAML (`pip install pyyaml`; it stops with a
clear message when the module is missing) besides `helm`. It lints and renders every chart and the
umbrella with defaults and with all three flags on, asserts the defaults render no
HPA/PDB/NetworkPolicy, and runs `kubeconform` when it is on `PATH`.
