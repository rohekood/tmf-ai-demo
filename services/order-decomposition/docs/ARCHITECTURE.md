# Architecture: Order Decomposition Service

## Overview
Order Decomposition is the TMF622 to TMF641 step of the order-to-cash scope (`docs/ANALYSIS.md`
s.5, `docs/ANALYSIS_BROADBAND.md` s.5.2, owner answer D to Q1, task `gap-025-order-to-cash-scope`).
First slice: when an order is accepted it maps every product order item to the service
specifications that deliver it and commands the resulting TMF641 service order. It has no REST API
(only the probes); events in, a command out. Hexagonal layout like the other Postgres services
(`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM, golang-migrate
migrations, the transactional outbox of Order Management for publishing.

## 1. Flow

```
ex.domain.order    evt.order.management.completed {sagaId, orderId, cartId, customerId, items}
                   -> q.order.decomposition -> Decompose -> decompositions row + outbox row (one tx)
                   evt.order.management.termination.requested {sagaId, orderId, customerId, terminationDate, items[delete]}
                   -> q.order.decomposition -> Decompose (delete items, s.1.1) -> the same row and command
ex.domain.service  evt.service.specification.created|updated|deleted
                   -> q.order.decomposition.catalog -> replica of the service catalog (the rules)
outbox relay       -> ex.domain.service  cmd.service.order.create {externalId, orderId, sagaId,
                                                                   customerId, serviceOrderItem[]}
```

* **Input event, and why.** `evt.order.management.completed`: Order Management completes the order
  when the checkout saga reaches `COMPLETED` (inventory reserved, payment authorised, order created,
  `docs/design/04_order_capture_saga.md`), which is what "order accepted, fulfilment can start"
  means until fulfilment components exist, and it is the only order event that carries the items
  (and customer) the decomposition needs. Same trigger and event as Product Inventory and Agreement.
  Rejected: `evt.order.management.created` (the natural "accepted" moment in TMF terms, but it
  carries only `{sagaId, orderId}`: the items would need a REST read of Order Management, an HTTP
  source and a reconciler for its outage, the design Agreement removed; it is also published before
  payment and saga completion, so a service order could be commanded for an order the saga then
  compensates) and `evt.order.saga.status.changed` (no items either).
* **Output.** One command per product order: `cmd.service.order.create` on `ex.domain.service`
  (the service catalog's exchange), payload a TMF641 `ServiceOrder` (`externalId` = product order
  id, `serviceOrderItem[]`), through the outbox so it is never lost when the decomposition commits
  and never sent when it rolls back. A command (not an event) because Service Ordering Management
  (`services/service-ordering`, `gap-025-service-ordering-management`) owns creating the ServiceOrder: this service
  tells it what to order. When that service exists it binds its own queue to the key. Until then
  the relay publishes the command **mandatory** (`rabbitmq.WithMandatory`): the broker returns it as
  unroutable, the relay logs a warning and leaves the outbox row `PENDING` and retries it after a 10s backoff,
  so the command is delivered as soon as a queue is bound and is never marked `PUBLISHED`
  while nobody received it. Rejected: a durable holding queue bound in `definitions.json` (it would
  keep receiving a copy of every command after the real consumer binds, growing without bound
  unless someone deletes it, and needs a matching gitops change) and publishing non-mandatory (the
  command is lost). **Relay hold and backoff** (migration `000004`): a row whose publish failed
  (unroutable, or a broker error) gets `outbox_events.next_attempt_at` pushed 10s ahead, and the
  claim takes only `PENDING` rows with `next_attempt_at <= now()`, ordered by it then `created_at`.
  Without that, `batchSize` (10) or more held rows would be the oldest rows of every poll and
  starve rows of other routing keys; now they leave the claim window, so a routable row behind them
  is published on the next poll. The cost: a held command waits up to 10s after a queue is bound.
  The "No queue bound" warning is rate-limited per routing key (`held_log.go`): once when the key
  is first held, then at most once a minute with `held_rows` (distinct rows held in the window) and
  `oldest_held_age`; a successful publish of a row removes only that row from the key's streams and a
  stream with no row left is dropped (so a row that keeps failing beside succeeding rows of the same
  key stays rate-limited), and a stream not seen for more than a minute expires. The state is in memory, so a
  restart logs once more. The generic publish failure ("Failed to publish event", a broker error) uses
  the same limiter per routing key and error class (`nacked`, `timeout`, `canceled`, `error`) with
  `failed_rows` and `oldest_failed_age`, so an outage logs once a minute instead of once per due row
  every 10s. Rows are counted once per window through a bounded id set (at most 2048 ids per stream;
  past that rows are counted without being remembered). **Outage recovery and ordering**: a broker
  outage backs every claimed row off by 10s per failed attempt, so after the broker returns each row
  waits up to a further 10s (not only the unbound-queue case above). The relay does not order two
  commands for one order: the claim is by `next_attempt_at, created_at`, and a retried row can be
  published after a later one. That is harmless today because at most one command is created per
  `orderId`; a second command per order would need per-order ordering in the relay. The shared relay (`gap-025-outbox-relay-extraction`) should carry the
  same two behaviours.
  The decomposition stays in `decompositions` for audit and replay. **Replay** of a command lost
  before this behaviour (rows already `PUBLISHED` with no consumer bound at the time; pick the
  order ids from `decompositions` decomposed before Service Ordering Management was deployed):
  `UPDATE outbox_events SET status = 'PENDING' WHERE topic = 'cmd.service.order.create' AND
  status = 'PUBLISHED' AND payload->>'orderId' IN (...)` (the relay republishes them; the
  consumer must treat the command as idempotent on `externalId`). The pruner deletes `PUBLISHED`
  rows after `ORDER_DECOMPOSITION_OUTBOX_RETENTION`, so replay inside that window; after it,
  rebuild the row from `decompositions.service_order`. Contract:
  `docs/interfaces/order-decomposition.json`, pinned by `internal/usecase/contract_test.go`.
* **Decomposition rules come from the service catalog** (`domain.Catalog.RuleFor`, task
  `gap-025-order-decomposition-catalog-rules`). The catalog links a product offering to the
  specification that is its service (`productOffering` on a `ServiceSpecification`, see
  `services/service-catalog/docs/ARCHITECTURE.md`); the RFS side is that specification's `dependency`
  relationships, in the catalog's order. The operator seed (`scripts/seed/`) loads `CFS_HSI` and links the Fiber offerings; databases that ran the old migration also hold `PO_FIBER_1G_BUNDLE` and `PO_FIBER_SERVICE`
  to `CFS_HSI` (realised by `RFS_GPON`) and the Wifi 6 router `PO_WIFI6_ROUTER` to `RFS_CPE`. Per matching product item: a service item `<id>.1`
  (`action: add`, `reliesOn` the RFS items) and an RFS item per dependency (`<id>.2`, ...). A rule
  holds only while the specification, and every RFS it depends on, is `Active` or `Launched`: an
  order is never decomposed into half a service. A dependency that is not an RFS is not decomposed
  (this slice goes one level down). An item without a rule (an offering the catalog does not link) yields no service item, is logged at warn and recorded in
  `decompositions.unmapped_items`. An order that decomposes to **no service item at all** (every item unmapped, or no items) has no service
  order that will ever report its fulfilment: the decomposition publishes `evt.service.order.state.changed` itself, through the same outbox
  row as the command would have used (so it is stored and published once per order), as a `completed` service order that was never created
  (`serviceOrder.id` = the decomposition id, `externalId`/`orderId` = the order, no items, `nothingToFulfil: true`; `docs/interfaces/order-decomposition.json`).
  Order Management records it as the order's fulfilment, which lets a product bought that way be terminated
  (`real-product-termination-without-fulfilment`, order-management ARCHITECTURE s.1.7). It uses the routing key Service Ordering already publishes
  and Order Management already consumes, so no new binding (reuse chosen over a new event: no new topology; Service Inventory creates no
  service from an order with no add item, Assurance acts on `failed` only). The same holds for a termination order whose items have no
  termination rule. A catalog that is not loaded yet publishes nothing (the order is retried, see below). The offerings the product catalog *generates* ids for (the seeded
  `Fiber Internet 1000`, `Fiber Internet 500 Installed` and `Wifi 6 Router` are UUIDs) are linked to their
  specification by the demo seed (see below), not by configuration. Rule changes are therefore data
  changes in the service catalog, not code.
* **Where the rules are read from: a local replica fed by events (decision).**
  `catalog_service_specifications` holds, per specification, its type, lifecycle, `dependency` targets,
  linked offerings and characteristic names. It follows `evt.service.specification.created|updated|deleted`
  (`q.order.decomposition.catalog` on `ex.domain.service`) and is ordered by the catalog's own
  `lastUpdate` / `deletedAt`, so redelivered and out-of-order events are harmless (a delete leaves a
  tombstone). This is the way pricing replicates the product catalog's prices: decomposition never
  calls the catalog at order time, so a catalog outage cannot stop orders that the replica can
  already decompose. Rejected: a REST read per order (a runtime dependency with a failure mode for
  every order, and a latency on the saga's completion path) and a cache with a TTL (stale by design,
  with the same REST dependency). The seed publishes no events and an event published before the
  queue existed is gone, so the replica is also **loaded once from REST** (`GET
  SERVICE_CATALOG_URL/tmf-api/serviceCatalogManagement/v4/serviceSpecification`, paged, by
  `adapter/catalogclient`) on startup when `catalog_replica_state` is empty, and not again once
  marked loaded (a catalog that was reachable once is not needed again).
* **The replica is resynced periodically over REST** (`CatalogSyncUseCase.Resync`, every
  `ORDER_DECOMPOSITION_CATALOG_RESYNC_INTERVAL`, default `10m`, `resyncCatalog` in `cmd/server`), so a
  specification event that was lost (purged queue, an event published while no queue was bound) or
  dead-lettered heals itself instead of leaving a stale rule until the table is cleared by hand. It
  reuses the same paged listing as the startup load (which fails unless it reached `X-Total-Count`)
  and applies every listed specification through the same ordered upsert, so an old listing never
  regresses a newer event. A REST list cannot show a **delete whose event was lost** (the
  specification is simply absent), so absence is acted on with care: a replica specification is
  tombstoned only when it is missing from **two consecutive** complete listings (the first absence
  may be a specification created after the listing was cut, or one skipped by a page that shifted
  while it was read; the counter is in memory, a restart restarts it), **never from an empty
  listing** (a broken catalog, not an emptied one). Its tombstone is an **inference, not a delete
  event**: it is stamped with `deletedAt` = the replica's own `lastUpdate` and marked
  `tombstone_source = 'resync'` (a delete event writes `'event'`; migration 5), so a later listing
  that carries the specification, even with that same `lastUpdate`, proves the inference wrong and
  revives it (a false tombstone heals at the next pass), and any newer event revives it too. A
  delete event's tombstone stays authoritative: only a strictly newer update revives it (an older or
  equal-time listing does not), and a resync never overwrites an existing tombstone or a newer
  version. Tombstones that exist before migration 5 read as `'event'` (they cannot be told apart).
  Rejected: tombstoning on one absence (a shifted page would delete a live rule), a clock-based
  grace period (needs the two services' clocks to agree), and a full replace
  of the table (it would race the events). A failed pass is logged and retried at the next tick.
* **An unreachable catalog is retried, not dead-lettered.** Until the first load succeeds the
  replica is empty, and "empty" must not read as "no rule" (the order's services would be silently
  dropped and stored as unmapped for good). `Decompose` then returns `ErrCatalogNotLoaded`, a
  transient error: the consumer retries the order (8 retries, backoff doubling from 500ms: about two
  minutes, up from the default 3.5s) and nothing is stored. The load itself retries every 5s while the
  catalog is unreachable (`loadCatalog`) and logs a warning each time. Only an event that can never
  succeed (an invalid order, a specification event without id, type or `lastUpdate`) is dead-lettered
  (`q.order.decomposition.dlq`, `q.order.decomposition.catalog.dlq`). Readiness deliberately ignores the
  replica, like the other consumers ignore their dependencies: a not-yet-loaded replica delays orders, it does
  not make the pod unfit for the event stream.
* **Replaying the dead letters (runbook).** Do it once the replica is loaded (`catalog_replica_state`
  has its row) and the cause is fixed; an event that was invalid stays invalid and is dead-lettered
  again. Replay goes **through the default exchange to the consumer's own queue** (routing key = queue
  name), never through `ex.domain.*`: the domain exchanges fan out to every bound queue, so other
  services' queues bound to the same key would see the event twice. The pairs are
  `q.order.decomposition.dlq` to `q.order.decomposition` (originally `evt.order.management.completed` on
  `ex.domain.order`) and `q.order.decomposition.catalog.dlq` to `q.order.decomposition.catalog`
  (originally `evt.service.specification.*` on `ex.domain.service`).
  1. **Primary: the management UI "Move messages"** (queue page of the DLQ, "Move messages",
     destination queue = the consumer queue). It is a shovel: a message leaves the DLQ only after the
     consumer queue confirmed it (atomic per message), and headers and body are kept as they are. If it is
     interrupted, what was not yet confirmed is still in the DLQ. It needs the `rabbitmq_shovel` and
     `rabbitmq_shovel_management` plugins: **already enabled in the compose image**
     (`scripts/rabbitmq/Dockerfile`). On other brokers run `rabbitmq-plugins enable rabbitmq_shovel
     rabbitmq_shovel_management` (no restart). The gitops broker does not enable them yet (follow-up task
     `raise-gitops-rabbitmq-shovel-plugins`, on hold with the gitops work).
  2. **Same thing from the CLI: a dynamic shovel** (what the UI creates; it deletes itself once the
     messages present at the start are moved, and can be re-issued safely):
     `rabbitmqctl set_parameter shovel replay-dlq '{"src-protocol":"amqp091","src-uri":"amqp:///%2F","src-queue":"q.order.decomposition.dlq","dest-protocol":"amqp091","dest-uri":"amqp:///%2F","dest-queue":"q.order.decomposition","src-delete-after":"queue-length","ack-mode":"on-confirm"}'`
     (same for the catalog pair; the vhost is `/` in compose and `tmf` in gitops, so there use
     `-p tmf` and `amqp:///tmf`). Afterwards `rabbitmqctl clear_parameter shovel replay-dlq` if it is
     still listed.
  3. **Fallback: `rabbitmqadmin`**, the v1 Python script shipped in `rabbitmq:3.12-management` (v2 has
     other syntax). Never consume-and-ack first (`ackmode=ack_requeue_false` before the publish): a
     failure in between loses the messages. Save, publish, verify, and only then purge; every step can be
     repeated:
     1. Save without removing: `rabbitmqadmin get queue=q.order.decomposition.dlq ackmode=ack_requeue_true
        count=1000 -f raw_json > dlq-saved.json` (the messages go back to the DLQ). `jq length
        dlq-saved.json` is how many; `jq -r '.[].payload_encoding' dlq-saved.json` must say only `string`.
     2. Publish each one to the consumer queue: `jq -c '.[]' dlq-saved.json | while read -r m; do
        rabbitmqadmin publish exchange=amq.default routing_key=q.order.decomposition
        properties='{"delivery_mode":2}' payload="$(jq -r .payload <<<"$m")"; done` (persistent; this
        path keeps the body only, not the headers). Aborting here loses nothing: the DLQ still holds
        every message. Running it again publishes the already published ones a second time, which is
        harmless (see below).
     3. Purge only once all were published and the DLQ still holds exactly what was saved: repeat
        step 1 into `dlq-check.json`, compare `jq -S 'map(.payload)|sort'` of both files, and only if equal
        `rabbitmqadmin purge queue name=q.order.decomposition.dlq`. If they differ (new dead letters
        arrived), do not purge: save again and publish the new ones first. Use this fallback only while
        the DLQ is quiet (the consumer stopped or scaled to zero, or the cause fixed so nothing new is
        dead-lettered), and run the check and the purge back to back, because they are not atomic: a
        message dead-lettered between the check and the purge would be purged without being replayed.
        If in doubt, use the shovel path.
  Replay is safe: a decomposition is idempotent per order
  (`decompositions.order_id` is unique, `idx_decompositions_order`, and `SaveDecomposition` turns a redelivery
  into a no-op), and a replica apply is ordered by the catalog's `lastUpdate` (the upsert only
  overwrites a row whose `last_update` is not newer, and a delete only a row that is not newer, see
  `catalog_repo.go`), so an old replayed specification event cannot regress a newer row.
* **The s.5.2 matrix** (`domain.MatrixCharacteristics`): the characteristics of the order item's
  `productConfig` (the configuration the cart carries; strings or numbers) set service
  characteristics on the **CFS item** as `service.serviceCharacteristic: [{name, value}]` (TMF641):
  `Speed` (or `DownloadSpeed`) `1000` or `1000Mbps` gives `ProfileID = PROFILE_1G_GOLD`, `SLA =
  BestEffort` gives `QoS = BE`, `Place` gives `SiteID` (the place id: the matrix says `Lookup(Addr_55)`
  but there is no site lookup service, so the id names the site until one exists). A configuration
  no row matches sets nothing. An attribute is only set when the service specification declares it as a
  characteristic (the catalog seed declares `ProfileID`, `QoS` and `SiteID` on `CFS_HSI`), so the
  catalog stays the authority on what a service of a specification carries. The value logic stays
  in code: it is keyed by what the customer configured, which neither catalog holds. RFS items carry
  none. (docs/interfaces/order-decomposition.json)
* **The Device rule (`gap-025-order-decomposition-rfs-cpe-rule`, decision): a data change, no code.**
  `RuleFor` does not care whether the linked specification is a CFS or an RFS: an RFS linked straight
  to an offering is a rule with no dependents and decomposes to one item with no relationships
  (`domain` test `TestDecompose_AnOfferingLinkedToAnRFSYieldsAnRFSItem`). The service catalog
  operator seed (`scripts/seed/service-specs.sql`; formerly migration `000006_seed_rfs_cpe`) therefore loads `RFS_CPE` (`Active`) and `scripts/seed/seed-catalog.sh` links the router offering to
  it, and the Wifi 6 router of the Fiber 1G bundle yields an `RFS_CPE` service order item
  (`<id>.1`, `action: add`, no `reliesOn`) instead of being unmapped. Rejected: a static
  `offering type == Device` rule in code (the product item does not carry the offering type, and the
  rules live in the catalog since `gap-025-order-decomposition-catalog-rules`). `RFS_CPE` sets no
  order item characteristic (the matrix has no Device row; the shipping address of s.5.2 step 4 is
  not modelled yet, a new row is one line in `matrix`, `matrix.go`). **The seeded id is linked by the
  migration; a generated one by the demo seed (decision, `gap-025-order-decomposition-router-offering-seed`)**:
  the product catalog generates the id of an offering created through its API, and
  a router offering with a generated id stays unmapped until it is linked to `RFS_CPE` in the service catalog. `scripts/seed/seed-catalog.sh`
  creates the `Wifi 6 Router` offering and links its id (`GET`, then `PATCH /serviceSpecification/RFS_CPE`
  with the existing `productOffering` list plus the id, since the PATCH replaces the list; a re-run finds
  it linked, so the one-specification-per-offering 409 never fires). Rejected: an offering-link env for
  `RFS_CPE` (a second env to keep in step with the seed's ids, and the link would live outside the
  catalog the rules are read from). Smoke: seeded Fiber 1000 plus the router in one cart
  checks out to `CFS_HSI` + `RFS_GPON` + `RFS_CPE`, nothing unmapped.
* **The Fiber offerings are linked by the seed too; `DECOMPOSITION_FIBER_OFFERING_IDS` is removed (decision,
  `gap-025-order-decomposition-fiber-offering-seed-link`)**: the seed adds the generated ids of `Fiber Internet 1000`
  and `Fiber Internet 500 Installed` to `CFS_HSI`'s `productOffering` (same read, add, PATCH), and the
  service's replica follows the resulting `evt.service.specification.updated`, so no id is copied into the
  environment and no restart follows the seed. The env (a code path of `WithOfferingLinks` and the use
  case's `links`) is gone: an offering is decomposed only when the service catalog links it, one source
  of truth. Rejected: keeping it for other deployments (only the compose stack sets it; the gitops
  repository does not, and an offering id is environment data that belongs in the catalog).
  **Upgrade note**: a stack seeded before this change has no Fiber links on `CFS_HSI`, so Fiber orders
  stay unmapped (`decompositions.unmapped_items`) until `docker compose run --rm catalog-seed` is re-run
  once (idempotent; the replica follows the PATCH by event, no restart needed). A leftover
  `DECOMPOSITION_FIBER_OFFERING_IDS` in `.env` or a compose override is ignored.
* **Idempotency**: `decompositions.order_id` is unique and the outbox row is written only when the
  insert took place, in the same transaction (`ON CONFLICT DO NOTHING` and `RowsAffected`), so the
  command is queued exactly once per order however often the event is delivered. An order with
  nothing to decompose is stored too (no command), so a redelivery is still recognised.
* **Errors**: a message that can never succeed (not JSON, an `orderId` that is not a UUID, items that
  are not a JSON array) is dead-lettered to `q.order.decomposition.dlq`; any other failure (the
  database) is retried by the consumer.
* The writes are audited (`audit.logged_actions`) as the acting user the messaging layer carries
  (`X-User-ID` of the order-completed event), else `system.order-decomposition`; the outbox keeps the
  identity and correlation headers (never an Authorization) and the relay re-attaches them.

Queues, dead-letter exchanges/queues and bindings (`q.order.decomposition` and `q.order.decomposition.catalog`) are provisioned by `scripts/rabbitmq/definitions.json`
(pinned by `cmd/server/topology_test.go`).

### 1.1 Termination (`evt.order.management.termination.requested`, `real-product-termination-order`)
The termination order of a product (`services/order-management/docs/ARCHITECTURE.md` s.1.7) is decomposed into a service order of
**delete** items, so that Service Ordering can take the service down and release its resources.
* **Trigger.** The event is bound to the same queue `q.order.decomposition` (`scripts/rabbitmq/definitions.json`) and handled by
  `HandleTerminationRequested` through the shared handler of the completed event: same idempotency (one decomposition per `orderId`),
  same dead-letter rules, same retry while the catalog replica is not loaded. Its items carry `action: delete`, `offeringId`,
  `originalOrderId` and `originalItemId`: the order item the product was sold with. A delete item without either original id, like an
  event that is not JSON, is `ErrInvalidEvent` and dead-lettered.
* **The rule.** `Catalog.TerminationRuleFor(offeringId)` finds the offering's rule like `RuleFor` but **ignores the lifecycle status**
  of the specification: a service whose specification was retired since the sale can still be taken down. A specification that was
  deleted (the replica's tombstone) gives no rule: the item is recorded in `decompositions.unmapped_items` and yields no service item
  (nothing is taken down for it; logged).
* **Output.** The same `cmd.service.order.create` (`externalId` = the **termination** order id), whose items have `action: delete`
  and, besides the service specification, `terminates: {orderId, itemId}`: the product order that sold the service
  (`originalOrderId`, which is the original service order's `externalId`) and its service order item. Items are numbered exactly as the
  sale numbered them, `<original item id>.<n>`, `n=1` the CFS and then its RFSs in the rule's order, so the pair identifies the service
  item the sale created. A termination order has only delete items (it never mixes with adds).
* **Rejected.** Reading the original service order here to find its items (a synchronous call to Service Ordering): the numbering is
  deterministic, and Service Ordering checks the target exists and is of that specification, failing the delete order with a reason
  otherwise.

### 1.2 GDPR erasure (`real-gdpr-erasure-order-decomposition`)
Contract: `docs/architecture/PERSONAL_DATA.md` section 4; event shapes `docs/interfaces/customer-erasure.json`.
`decompositions` is a supporting record of the order behind an invoice (class D3, kept 7 years), so on erasure
it is **anonymised**, not deleted: the order, saga and item structure stay, the customer link and the place id go.

* **Consumer.** `evt.customer.deleted` (`{"id": ...}`) on the exchange `customer.events`, on the durable queue named by
  `ORDER_DECOMPOSITION_ERASURE_QUEUE` (`q.order-decomposition.customer.erasure`, dead-letter exchange
  `q.order-decomposition.customer.erasure.dlx`, DLQ `.dlq`, binding `customer.events ->
  q.order-decomposition.customer.erasure : evt.customer.deleted`, all in `scripts/rabbitmq/definitions.json` and pinned by
  `cmd/server/topology_test.go`). A malformed body is dead-lettered without retries, a database failure is retried
  (`erasure.Handler`). **The consumer is off while the variable is unset** (a warning is logged at start and no ledger
  is checked): the chart and the compose file must set it together with `ERASURE_REF_KEY` (and `APP_ENV` outside
  production), and tmf-gitops must declare the queue, because production declares queues passively. With the consumer
  on, the service does not start without `ERASURE_REF_KEY` (`erasure.LoadConsumerKeys`).
* **One transaction** (`repository.Eraser.EraseCustomer`, as `system.order-decomposition`, under the customer's
  advisory lock): in the customer's `decompositions` rows `customer_id` and `service_order.customerId` become one fresh
  tombstone id (`erased-<uuid>`) and the `SiteID` characteristic (the place id, s.1) is removed from every
  `serviceOrderItem`; then the customer's `audit.logged_actions` rows are redacted in place (`audit.redact_subject`,
  migration 000007: a redacted `decompositions` row keeps `id`, `order_id`, `saga_id`, `created_at`, `updated_at`;
  `service_order` and `unmapped_items` are dropped; `user_name` equal to the customer becomes the tombstone);
  the `outbox_events` rows whose payload names the customer (`customerId`, or `serviceOrder.customerId` for the
  nothing-to-fulfil state change) lose their payload (`{"redacted": true}`) and, when still `PENDING`, become `DEAD`,
  which the relay (it claims `PENDING` only) never publishes; published rows younger than
  `ORDER_DECOMPOSITION_OUTBOX_RETENTION` lose their payload only; the user is removed from the headers of every row
  written on behalf of the customer (stored `X-User-ID` or `user` equals the customer), whatever its age. The column
  has no CHECK constraint, so `DEAD` needs no migration. The tombstone is written to `erased_customers` (migration
  000006, only HMACs) and `evt.privacy.customer.erased` is queued in the outbox (no user header; the relay publishes
  it to `privacy.events`). Outcome `erased` when anything changed, else `nothing_found`; a second delivery changes
  nothing and confirms again. Counts: `decompositions`, `audit.logged_actions`, `outbox_events`,
  `outbox_events.headers`.
* **Canonical id.** The use case canonicalises the event's customer id (`erasure.CanonicalCustomerID`) before it stores
  it, and the erase matches the canonical form. Rows stored before this change under a non-canonical form of a uuid
  (upper case, braced, `urn:uuid:`, unhyphenated) are rewritten by migration `000008_canonical_customer_id` (the customer id
  column, `service_order.customerId`, the outbox payloads and the uuid `user`/`X-User-ID` headers, the audit copies and a uuid
  `audit.user_name`), and BEFORE INSERT OR UPDATE triggers on `decompositions` and `outbox_events` keep every writer canonical
  (the SQL `canonical_customer_id` is `erasure.CanonicalCustomerID`, no trimming). It is an irreversible data change: a backup and
  a maintenance window agreed with the owner (MIGRATIONS.md s.3); rolling back means restoring the backup.
* **Late writes** (PERSONAL_DATA.md 4.5). `SaveDecomposition` checks the ledger under the customer's lock in the
  transaction that stores the record. For an erased customer the decomposition is a legal record, so it is **stored
  anonymised** under a tombstone id of its own, with no place id, and the outbox command (`cmd.service.order.create`
  or the nothing-to-fulfil state change) is built from that anonymised record, so it never names the customer (the
  use case hands the repository a builder for the event, not the event). A write whose acting user is an erased customer
  is audited as `system.order-decomposition` and stores no user in its outbox headers. Without the consumer (no keys)
  no ledger is read.
* **Migrations 000006 and 000007.** Both set `lock_timeout = '5s'`. 000006's down file drops the ledger (`-- LOSSY`):
  rolling back past it needs a backup first (`docs/architecture/MIGRATIONS.md`, `docs/BACKUP_RESTORE.md`); 000007's down
  drops the two audit functions. The SQL is the kit's templates rendered once
  (`TestErasureMigrations_AreTheKitsTemplatesRendered` fails when the template changes).

## 2. Operation
* `DB_URL` (required), `RABBITMQ_URL`, `HTTP_PORT` (default 8080; `/healthz`, `/readyz`, `/health`),
  `SERVICE_CATALOG_URL` (scheme and host of the service catalog's REST API, for the one initial load of
  the replica and its periodic resync; default `http://localhost:8083`, compose sets
  `http://service-catalog:8080`), `ORDER_DECOMPOSITION_CATALOG_RESYNC_INTERVAL` (a positive duration,
  default `10m`),
  `ORDER_DECOMPOSITION_OUTBOX_RETENTION` (published outbox rows
  are pruned after it, default `168h`), `ORDER_DECOMPOSITION_ERASURE_QUEUE` (the GDPR erasure consumer's queue, off
  while unset, s.1.2) with `ERASURE_REF_KEY` and `APP_ENV` (`docs/PRODUCTION_SECRETS.md`), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_order_decomposition_db` (`scripts/db-init.sql`, fresh volume only), host
  port `ORDER_DECOMPOSITION_PORT` (default 8090, probes only).
* Deployment: `releases/charts/order-decomposition` (off by default in the `tmf-platform` umbrella; it
  serves only the probes, so no Service, no authentication and no issuer setting; `SERVICE_CATALOG_URL`
  is a required value of the umbrella). The cluster items (database, secret key, broker topology,
  enablement) are tracked in `raise-gitops-order-decomposition-chart-items`.
* Not covered here: the consumer of the command (Service Ordering Management), the shipping address
  of `RFS_CPE` items, decomposition errors and the
  `decomposition_error_count` metric of `docs/ANALYSIS_BROADBAND.md` s.6.2, and a site lookup for
  `SiteID`.
