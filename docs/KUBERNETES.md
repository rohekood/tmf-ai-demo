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

Every chart under `releases/charts/` (`account-payment`, `agreement`, `appointment`, `assurance`, `bff`, `billing-invoicing`, `credit-check`, `customer-engagement`, `customer-management`, `geo-address`, `self-service`,
`order-decomposition`, `order-management`, `party-management`, `pocv`, `pricing`, `product-catalog-management`, `product-configurator`, `product-inventory`, `qualification`,
`quote`, `rating`, `recommendation`, `resource-allocation`, `resource-inventory`, `service-activation`, `service-catalog`, `service-inventory`, `service-ordering`, `shopping-cart`, and the `mock-*` stand-ins) sets these in `values.yaml`; the
umbrella `tmf-platform` passes them through under each alias key.

### Requests and limits

| Chart | cpu request | memory request | memory limit |
|-------|-------------|----------------|--------------|
| account-payment, agreement, bff, customer-management, party-management, product-catalog-management, qualification, shopping-cart, pricing, pocv, credit-check, service-catalog, quote, appointment, assurance, customer-engagement, product-configurator, geo-address, billing-invoicing, order-management, rating, product-inventory, service-ordering, service-inventory, resource-inventory, resource-allocation, service-activation, order-decomposition, recommendation | 25m | 64Mi | 256Mi |
| self-service (nginx) | 10m | 32Mi | 128Mi |
| mock-* | 10m | 32Mi | 128Mi (unchanged) |

There is no CPU limit on purpose (a limit only throttles a briefly busy Go service). Override under
`resources:`. The bff and self-service values were measured (next section); the other Go services'
values are conservative starting points (their e2e peak RSS was 8-29 MiB): check them against
`kubectl top` once a real workload runs.

#### Measured bff and nginx memory (task `measure-bff-nginx-memory`)

Method: the compose stack (`rabbitmq`, `credit-check`, `bff`, `self-service`, and the dev `token-issuer`
for tokens the BFF accepts) in a rootless Podman devcontainer, with the containers capped at the
chart limits (`mem_limit`/`memswap_limit` 256m for bff, 128m for self-service), the self-service image built
from the repository Dockerfile (nginx pinned to 2 workers, see below). A small Go load generator ran
as a container on the compose network and:

- opened N WebSocket clients to `/ws/events` **through nginx** (`self-service`), staged up (100, 1000,
  2000, 3000 in one run; 1000, 2000, 3000, 4000 in a second run on a fresh stack), each stage held
  40 s, with 500 distinct users (so about N/500 sockets per user) and a token minted by the dev
  issuer per user (`access_token.<jwt>` subprotocol);
- published 200 events/s (about 1 KB each, routing key `evt.catalog.offering.updated`, header
  `X-User-ID` = a random user) to the `catalog_events` exchange, so the BFF fanned each out to the
  sockets of that user (at 2000 sockets about 800 deliveries/s);
- ran 30 HTTP workers (about 50 ms think time) through nginx: `/`, `/index.html`, `/config.js`, an SPA
  route, `/readyz`, and authenticated `/api/offerings` and `/api/catalogs` (no catalog services were
  running, so those API calls ended in the BFF's RPC error path).

`docker stats --no-stream` was sampled every 2 s for `bff` and `self-service`; peaks per stage (MiB, the
memory-limit usage `docker stats` reports, page cache included), run A / run B:

| WebSocket clients | bff peak (256Mi limit) | nginx peak (128Mi limit) |
|-------------------|------------------------|--------------------------|
| idle | 8 | 9 |
| 100 | 28 / n/a | 21 / n/a |
| 1000 | 79 / 87 | 43 / 47 |
| 2000 | 156 / 148 | 83 / 72 |
| 3000 | 198 / 203 | 101 / 101 |
| 4000 | n/a / 252 | n/a / 128 |

No run restarted or OOM-killed anything (`OOMKilled=false`, `RestartCount=0` for bff and self-service after
every run); at 4000 sockets nginx peaked right at its 128Mi limit (the figure includes reclaimable
page cache) and bff at 252 of 256 MiB, so 4000 sockets per replica is the ceiling. An earlier set of
runs with the stock image (`worker_processes auto`, 24 workers on the 24-CPU test node) had a 20 MiB
base and OOM-killed nginx at 128Mi with 4000 sockets (kernel log: `Memory cgroup out of memory:
Killed process ... (nginx)`); that is what the worker pinning removes.

**nginx is pinned in the image.** The stock `nginx.conf` has `worker_processes auto`, which counts
the node's CPUs (the chart sets no CPU limit), so the base memory would grow with node size. The
self-service Dockerfile now sets `worker_processes 2` (plenty for static files plus a proxy), and
`worker_connections 8192` plus `worker_rlimit_nofile 20000` (each proxied WebSocket takes two
connections, so the default 2 x 1024 would cap a replica at about 1000 sockets), with checked `sed`s
that fail the image build if the base image's `nginx.conf` changes shape.

Reading: bff grows about 0.06 MiB per socket (1 KiB read/write buffers, send queue, goroutines) on a
~8 MiB base; nginx about 0.03 MiB per socket (two connections and proxy buffers each) on a ~10 MiB
base that no longer depends on the node. Chosen design point: 1000 concurrent browser sockets per
replica (far above a demo's tens of users).

- bff 256Mi: about 3x headroom at 1000 sockets, 1.7x at 2000. Kept.
- self-service nginx 128Mi: 2.7-3.0x headroom at 1000 sockets and 1.5-1.8x at 2000 with the pinned workers,
  so the first measurement's raise to 256Mi is not needed. **Kept at 128Mi.** The memory request
  (32Mi) is unchanged: idle use is about 10 MiB.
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
    `ex.domain.order` (`evt.order.saga.#`), `ex.domain.market` (`evt.qual.#`) and `ex.domain.commerce` (`evt.cart.item.add_failed`), so every replica
    gets every event and `replicaCount`/the HPA can be anything. Covered by a real-broker test with
    two bff consumers and one websocket client each. Switching to exclusive has two preconditions:
    - The RabbitMQ user needs configure/write/read rights to declare a queue and bind it. In the
      GitOps deployment topology is provisioned by the topology operator and the app user's
      permissions are not declared there, so verify them first. `RABBITMQ_PASSIVE_DECLARE=true`
      covers only the exchanges (declared passively; they must exist): the server-named queue is
      always declared actively. Without the rights the bff exits at startup (ACCESS_REFUSED) and the
      pod crash-loops (see `services/self-service/docs/BFF_RUNBOOK.md`).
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
  - self-service is nginx serving static files (no database, no queues), so it is stateless and safe to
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
| bff | self-service pods of the release, `ingress-nginx` namespace (port `service.port`) | RabbitMQ 5672/5671, HTTPS 443 (Auth0 JWKS), appointment 8080 when `env.appointment.url` is set (the tmf-platform umbrella refuses a url without the appointment Service or `env.appointment.external=true`, without `env.orderManagement.url`, and an `appointment.service.port` missing from `networkPolicy.egress.appointment.ports`), order-management 8080 when `env.orderManagement.url` is set, product-inventory 8080 when `env.productInventory.url` is set (the umbrella refuses a url without the product-inventory Service or `env.productInventory.external=true`, and, with the product-inventory policy on, a url that the policy does not admit) |
| self-service | `ingress-nginx` namespace (80) | bff pods of the release, 8080 |
| customer-management, party-management | `ingress-nginx` namespace (`service.port`) | Postgres 5432, RabbitMQ 5672/5671 |
| pocv, product-catalog-management | none (consumers) | Postgres 5432, RabbitMQ 5672/5671 |
| pricing | none by default; the rating pods of the release once `networkPolicy.ingress.ratingPods` is set (opt-in; Rating's usage rating asks `POST /tmf-api/pricing/v1/usagePrice` on `health.port`, the Service exists only with `service.enabled`, which needs `env.authIssuerUrl` and `env.authAudience`; ClusterIP and no ingress or route), plus any `networkPolicy.ingress.from` | Postgres 5432, RabbitMQ 5672/5671 (consumes the catalog, customer and campaign queues, publishes the outbox to `ex.domain.commerce`), HTTPS 443 (issuer JWKS; `to: []` is accepted by default because Auth0 has no fixed IP, see the note below) |
| shopping-cart | none (consumer) | Postgres 5432, RabbitMQ 5672/5671; the product-configurator pods of the release on 8080 once `networkPolicy.egress.configurator.enabled` is set (opt-in, for `env.configuratorUrl` = `CART_CONFIGURATOR_URL`; the tmf-platform umbrella refuses it when the configurator policy lacks `ingress.cartPods`, and the reverse) |
| credit-check | none (answers commands over the broker) | Postgres 5432 (the credit-history store, read only), RabbitMQ 5672/5671 |
| service-catalog | none by default; the order-decomposition pods of the release once `networkPolicy.ingress.orderDecompositionPods` is set (opt-in; the load of its catalog replica is its only in-cluster caller, and order-decomposition needs the matching egress, `networkPolicy.egress.serviceCatalog.enabled`; the tmf-platform umbrella refuses a mismatch), plus any `networkPolicy.ingress.from` (REST API on `service.port`) | Postgres 5432, RabbitMQ 5672/5671 (publishes only) |
| quote | none until callers are listed (`networkPolicy.ingress.from`; REST API on `service.port`, unauthenticated, ClusterIP and no ingress) | Postgres 5432, RabbitMQ 5672/5671 |
| appointment | the bff pods of the release only (`networkPolicy.ingress.bffPods`; REST APIs on `service.port`, bearer token required, ClusterIP and no ingress) | Postgres 5432, RabbitMQ 5672/5671 (publishes only), HTTPS 443 (issuer JWKS) |
| assurance | none until callers are listed (`networkPolicy.ingress.from`; REST API on `service.port`, bearer token required, ClusterIP and no ingress; no in-cluster HTTP caller, tickets come from broker events) | Postgres 5432, RabbitMQ 5672/5671 (consumes `q.assurance.service` and `q.assurance.order`, publishes the outbox), HTTPS 443 (issuer JWKS) |
| customer-engagement | none by default; the bff pods of the release once `networkPolicy.ingress.bffPods` is set (opt-in, the BFF task sets it), plus any `networkPolicy.ingress.from` (REST APIs on `service.port`, bearer token required, ClusterIP and no ingress) | Postgres 5432, RabbitMQ 5672/5671 (consumes `q.customer.engagement` and `q.customer.engagement.bills`, RPC `query.customer.get`; publishes no events), HTTPS 443 (issuer JWKS) |
| product-configurator | none by default; the shopping-cart pods of the release once `networkPolicy.ingress.cartPods` is set (opt-in; the cart's HTTP check via `CART_CONFIGURATOR_URL` is its only in-cluster caller; the cart needs the matching egress, `shopping-cart` `networkPolicy.egress.configurator.enabled`), plus any `networkPolicy.ingress.from` (REST APIs on `service.port`, unauthenticated until `gap-025-configurator-api-auth`, ClusterIP and no ingress) | Postgres 5432, RabbitMQ 5672/5671 (catalog queries on `catalog_events` by request-reply; declares no queue, publishes no events) |
| billing-invoicing | none by default and no named caller (the periodic bill run, `gap-025-invoicing-periodic-run`, will be one, maybe a CronJob; list it under `networkPolicy.ingress.from`; REST API on `service.port`, bearer token required, ClusterIP and no ingress) | Postgres 5432, RabbitMQ 5672/5671 (`networkPolicy.egress.rabbitmq`), Rating 8080 (`networkPolicy.egress.rating`, appliedCustomerBillingRate), HTTPS 443 (issuer JWKS) |
| order-management | none by default; the bff pods of the release once `networkPolicy.ingress.bffPods` is set (opt-in; the BFF's order reads, appointment ownership check and cancel are its only in-cluster HTTP caller, `gap-008-bff-order-read-chart-wiring` sets it), plus any `networkPolicy.ingress.from` (REST API on `service.port`, bearer token required, ClusterIP and no ingress) | Postgres 5432, RabbitMQ 5672/5671 (consumes `q.order.management`, `q.order.management.fulfilment`, `q.order.management.assurance`, `q.workforce.completed` and `q.order-management.customer.erasure`; publishes the outbox to `ex.domain.order`), Product Inventory 8080 (`networkPolicy.egress.productInventory`, termination check), HTTPS 443 (issuer JWKS and token endpoint) |
| agreement | none by default and no named caller (the BFF does not read agreements yet): any `networkPolicy.ingress.from` peer reaches `service.port` (REST API unauthenticated until `gap-025-agreement-read-api-auth`, ClusterIP and no ingress) | Postgres 5432, RabbitMQ 5672/5671 (consumes `q.agreement`; publishes nothing, no outbox; calls no service, so no egress to order-management) |
| resource-allocation | none by default and no named caller (no service in this repository calls its REST API over HTTP, fulfilment flows over RabbitMQ; list a caller such as an operator tool under `networkPolicy.ingress.from`; REST API on `service.port`, bearer token required (scopes `resourceorder:*:any`, `resourcespecification:read:any`, `resourcepool:*:any`), ClusterIP and no ingress or route) | Postgres 5432, RabbitMQ 5672/5671 (consumes `q.resource.allocation`, `q.resource.checkout` and `q.resource.capacity`; publishes the outbox to `ex.domain.resource` and the checkout and capacity answers; calls no service, and the stand-in network inventory makes no outgoing call), HTTPS 443 (issuer JWKS) |
| resource-inventory | none by default and no named caller (no service in this repository calls its REST API over HTTP; list a caller such as an operator tool under `networkPolicy.ingress.from`; read-only REST API on `service.port`, bearer token with scope `resource:read:any` required, ClusterIP and no ingress or route) | Postgres 5432, RabbitMQ 5672/5671 (consumes `q.resource.inventory` and `q.resource.inventory.activation`, publishes nothing; calls no service), HTTPS 443 (issuer JWKS) |
| service-activation | none by default and no named caller (no service in this repository calls its REST API over HTTP, fulfilment flows over RabbitMQ; list a caller such as an operator tool under `networkPolicy.ingress.from`; read-only REST API on `service.port`, bearer token required (scopes `serviceactivation:read:any` and `servicetest:read:any`), ClusterIP and no ingress or route) | Postgres 5432, RabbitMQ 5672/5671 (consumes `q.service.activation`; publishes the outbox to `ex.domain.service`; calls no service, and the mock NMS makes no outgoing call), HTTPS 443 (issuer JWKS) |
| order-decomposition | none (serves only the probes: no REST API, no authentication, no Service object; list a peer under `networkPolicy.ingress.from` only if one is added) | Postgres 5432, RabbitMQ 5672/5671 (consumes `q.order.decomposition` and `q.order.decomposition.catalog`; publishes the outbox to `ex.domain.service`); the service-catalog pods of the release on 8080 once `networkPolicy.egress.serviceCatalog.enabled` is set (opt-in, for `env.serviceCatalogUrl` = `SERVICE_CATALOG_URL`, the catalog replica's load and resync, unauthenticated; the umbrella refuses a policy without it and a catalog policy that does not admit it); no 443 (no token issuer) |
| service-inventory | none by default and no named caller (no service in this repository calls its REST API over HTTP; list a caller such as a BFF or operator tool under `networkPolicy.ingress.from`; read-only REST API on `service.port`, bearer token required, ClusterIP and no ingress or route) | Postgres 5432, RabbitMQ 5672/5671 (consumes `q.service.inventory` and `q.service.inventory.cancel`, publishes nothing; calls no service), HTTPS 443 (issuer JWKS) |
| service-ordering | none by default and no named caller (no service in this repository calls its REST API over HTTP, fulfilment flows over RabbitMQ; list a caller such as an operator tool under `networkPolicy.ingress.from`; REST API on `service.port`, bearer token required, ClusterIP and no ingress or route) | Postgres 5432, RabbitMQ 5672/5671 (consumes `q.service.ordering`, `q.service.ordering.resource`, `q.service.ordering.activation`, `q.service.ordering.cancel` and `q.service.ordering.assurance`; publishes the outbox to `ex.domain.service` and `ex.domain.resource`; calls no service), HTTPS 443 (issuer JWKS) |
| product-inventory | none by default; the bff, order-management and recommendation pods of the release once `networkPolicy.ingress.bffPods`, `networkPolicy.ingress.orderManagementPods` and `networkPolicy.ingress.recommendationPods` are set (opt-in; the BFF's `/api/me/products` reads, Order Management's termination check and Recommendation's holdings read are its in-cluster HTTP callers; the umbrella refuses a flag whose caller is not enabled in the release, `bffPods` without `bff.env.productInventory.url` and `recommendationPods` without `recommendation.env.productInventory.url`, and a policy that admits neither the flag nor `ingress.from` for a wired caller), plus any `networkPolicy.ingress.from` (REST API on `service.port`, bearer token required, ClusterIP and no ingress or route) | Postgres 5432, RabbitMQ 5672/5671 (consumes `q.product.inventory` and `q.product-inventory.customer.erasure`; publishes nothing, calls no service), HTTPS 443 (issuer JWKS) |
| recommendation | none by default; the bff pods of the release once `networkPolicy.ingress.bffPods` is set (opt-in; the BFF's `/api/me/recommendations` is its in-cluster HTTP caller; the umbrella refuses `bffPods` without `bff.env.recommendation.url`, a `bff.env.recommendation.url` while `recommendation.enabled=false` unless `external=true`, and a policy that admits neither the flag nor `ingress.from` for a wired bff), plus any `networkPolicy.ingress.from` (REST API on `service.port`, ClusterIP, no authentication yet, so no ingress or route) | RabbitMQ 5672/5671 (publishes the catalog queries to `catalog_events` and `query.customer.get` to `customer.events`, replies by direct reply-to; declares no queue); the product-inventory pods of the release on 8080 when `env.productInventory.url` is set (`PRODUCT_INVENTORY_URL`; the umbrella refuses a product-inventory policy that does not admit it, `networkPolicy.ingress.recommendationPods`); HTTPS 443 (issuer token endpoint, `AUTH_TOKEN_URL`); no Postgres (stateless) |
| rating | none by default; the billing-invoicing pods of the release once `networkPolicy.ingress.billingPods` is set (opt-in; the bill run's `RATING_URL` reads are its only in-cluster HTTP caller), plus any `networkPolicy.ingress.from` (REST API on `service.port`, bearer token required, ClusterIP and no ingress) | Postgres 5432, RabbitMQ 5672/5671 (consumes `q.rating`; publishes nothing, no outbox), HTTPS 443 (issuer JWKS) |
| geo-address | none by default and no named caller: qualification asks over RabbitMQ, so no in-cluster HTTP caller exists; any `networkPolicy.ingress.from` peer reaches `service.port` (REST APIs unauthenticated, ClusterIP and no ingress) | Postgres 5432, RabbitMQ 5672/5671 (consumes `q.geo.address.rpc` on `query.gis.geography.check`, replies over direct reply-to; publishes no events) |
| account-payment | none until callers are listed (`networkPolicy.ingress.from`; REST APIs on `service.port`, unauthenticated but for the operator's refund route, which needs a bearer token; ClusterIP and no ingress) | Postgres 5432, RabbitMQ 5672/5671 (consumes `evt.customer.created`, publishes `evt.payment.refunded`) and HTTPS 443 (issuer JWKS); calls no service |
| qualification | none | Postgres 5432, RabbitMQ 5672/5671, Redis 6379 |
| mock-* | none | RabbitMQ 5672/5671 |

So only the services that use the broker or database get an egress rule to them; everything else
(for example self-service) cannot reach RabbitMQ or Postgres at all. In the GitOps deployment
(`tmf-gitops`, `clusters/dev`) RabbitMQ, Postgres and Redis run outside the cluster, so the default
`to: []` means "any destination on that port": pin them with `networkPolicy.egress.<backend>.to`
(for example an `ipBlock` for the broker host) and adjust `ports` if the URLs in the secrets use
other ports. The same holds for the HTTPS 443 rule to the token issuer (`egress.auth`): Auth0 has
no fixed IP, so `to: []` stays the accepted default (a public key set or a token is the only
thing exchanged, and every other port stays denied); an environment with a known issuer address
or an egress proxy narrows it with `ipBlock` or selectors. `networkPolicy.ingress.from` and
`networkPolicy.egress.extra` accept raw peers and rules. Kubelet probes originate from the node; CNIs that do not exempt host traffic need an
ingress peer for the node CIDR.

#### Billing and Invoicing reads Rating with a client-credentials token

Rating answers a bearer token only, so the billing-invoicing chart sets three more variables next
to `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`: `AUTH_TOKEN_URL` (`env.rating.tokenUrl`, the issuer's
token endpoint, for Auth0 `https://<tenant>/oauth/token`), `RATING_CLIENT_ID` (`env.rating.clientId`)
and `RATING_CLIENT_SECRET`, always a `secretKeyRef` to the key `env.rating.clientSecretKey` (default
`RATING_CLIENT_SECRET`) of `tmf-secrets` (or `env.rating.secretName`). The client is an Auth0
machine-to-machine application granted only `charge:read:any` on the platform API; the audience is
`env.authAudience`. The service does not start without the token URL and the client id, so the
tmf-platform umbrella refuses to render `billing-invoicing.enabled=true` without
`billing-invoicing.env.rating.tokenUrl` and `clientId`.

The same service charges each issued bill through Account Payment's `billCollection` operation, which
answers a bearer token with the scope `payment:collect:any` only. The chart therefore also sets
`ACCOUNT_PAYMENT_CLIENT_ID` (`env.accountPayment.clientId`) and `ACCOUNT_PAYMENT_CLIENT_SECRET`, always a
`secretKeyRef` to the key `env.accountPayment.clientSecretKey` (default `ACCOUNT_PAYMENT_CLIENT_SECRET`)
of `tmf-secrets` (or `env.accountPayment.secretName`), plus the optional `BILL_COLLECTION_INTERVAL`
(`env.collectionInterval`, default 15s). **Collection is off by default**: `env.collectionEnabled`
(`BILL_COLLECTION_ENABLED`, default `false`) must be `true` for the worker to start. Off, bills are
issued and get their pending collection but nothing is charged. It stays off until the customer's
consent to off-session charges (the mandate wording and its evidence) exists; that is an owner
decision, pending and tracked in `real-recurring-bill-collection-followups`. The service logs at
start whether collection is enabled. The token endpoint is the same `AUTH_TOKEN_URL`. The client is a
second machine-to-machine application, granted only `payment:collect:any` (a charge on the stored
payment method: never reuse the Rating client). The service does not start without the client id, so
the umbrella refuses to render `billing-invoicing.enabled=true` without
`billing-invoicing.env.accountPayment.clientId`. Creating the application and the secret is a
GitOps item (`raise-gitops-billing-collection-items`).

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

## 5. Credit pre-check of the checkout is on by default

The `bff` chart sets `CREDIT_PRECHECK_ENABLED=true` by default (`env.creditPrecheckEnabled`, owner decision
2026-12-28). The `tmf-platform` umbrella pairs it with credit-check: it ships `credit-check.enabled=false`
together with `bff.env.creditPrecheckEnabled=false`, so a default umbrella install keeps checkout working;
enable both together (`credit-check.enabled=true`, `bff.env.creditPrecheckEnabled=true`).
`scripts/check-helm-charts.sh` fails when the rendered umbrella has the pre-check on without a credit-check
workload. With the standalone `bff` chart the checkout then asks Credit Check over RabbitMQ and **fails closed**: when Credit Check
does not answer, checkout returns `504`/`502`. Before a cluster takes this chart version:

1. enable the `credit-check` chart (`credit-check.enabled=true` plus `bff.env.creditPrecheckEnabled=true` in the
   umbrella, where both are off by default) with its
   database and `CREDIT_CHECK_DB_URL` secret key, the `ex.domain.sales` exchange and the `q.credit.rpc` bindings;
2. give credit-check a real bureau adapter, or explicitly accept the stand-in with
   `credit-check.env.bureauAllowStandin=true` (with `appEnv: production` it refuses to start on the stand-in
   otherwise, and no real adapter exists yet);
3. otherwise set the BFF's `env.creditPrecheckEnabled=false` for that environment (already the umbrella default;
   turning it off while credit-check is on is also valid).

Details and the exemption and referral setup: `services/credit-check/docs/ARCHITECTURE.md` section 5.

## 6. Chart versions and the umbrella Chart.lock

Every change under `releases/charts/<chart>/` bumps that chart's `version` in its `Chart.yaml`, and the
`tmf-platform` umbrella (which Flux deploys from `main`) bumps with it. The convention, as the history of
`releases/charts` shows:

- **Patch** for a change that does not alter what the chart renders or accepts: a comment-only edit, or a
  value, default or doc tweak with no new key or template (for example bff 0.10.0 to 0.10.1, umbrella 0.50.0
  to 0.50.1). The umbrella bumps by the same step (patch for a subchart patch).
- **Minor** for a new or changed template, a new or removed value key, or a changed default (for example
  account-payment 0.6 to 0.7 with umbrella 0.49.0 to 0.50.0). The umbrella bumps minor.
- **Major** only for a breaking change an operator must act on.
- A **lock-only refresh** (committing a regenerated `Chart.lock` and nothing else) renders nothing new and
  does not bump any version.

`releases/charts/tmf-platform/Chart.lock` pins the exact version of every subchart. Whenever a subchart's
`version` changes, refresh it in the same PR and commit only `Chart.lock`. The downloaded `charts/*.tgz` are
not git-ignored, so refresh on a temp copy rather than in the work tree:

```bash
tmp=$(mktemp -d) && cp -R releases/charts "$tmp/charts" && rm -rf "$tmp/charts/tmf-platform/charts"
helm dependency update "$tmp/charts/tmf-platform"
cp "$tmp/charts/tmf-platform/Chart.lock" releases/charts/tmf-platform/Chart.lock
```

`scripts/check-helm-charts.sh` (CI's helm job) fails when a locked version differs from the subchart's
`Chart.yaml`, or when `helm dependency build releases/charts/tmf-platform` cannot restore the lock (stale
digest).
