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
  (`gap-025-service-ordering-management`, not built) owns creating the ServiceOrder: this service
  tells it what to order. When that service exists it binds its own queue to the key. Until then
  the relay publishes the command **mandatory** (`rabbitmq.WithMandatory`): the broker returns it as
  unroutable, the relay logs a warning and leaves the outbox row `PENDING`, and retries it every
  poll, so the command is delivered as soon as a queue is bound and is never marked `PUBLISHED`
  while nobody received it. Rejected: a durable holding queue bound in `definitions.json` (it would
  keep receiving a copy of every command after the real consumer binds, growing without bound
  unless someone deletes it, and needs a matching gitops change) and publishing non-mandatory (the
  command is lost). The cost of mandatory: while no queue is bound the relay retries each held row
  every 500ms (one warn line each); the rows are small and the state is temporary.
  The decomposition stays in `decompositions` for audit and replay. **Replay** of a command lost
  before this behaviour (rows already `PUBLISHED` with no consumer bound at the time; pick the
  order ids from `decompositions` decomposed before Service Ordering Management was deployed):
  `UPDATE outbox_events SET status = 'PENDING' WHERE topic = 'cmd.service.order.create' AND
  status = 'PUBLISHED' AND payload->>'orderId' IN (...)` (the relay republishes them; the
  consumer must treat the command as idempotent on `externalId`). The pruner deletes `PUBLISHED`
  rows after `ORDER_DECOMPOSITION_OUTBOX_RETENTION`, so replay inside that window; after it,
  rebuild the row from `decompositions.service_order`. Contract:
  `docs/interfaces/order-decomposition.json`, pinned by `internal/usecase/contract_test.go`.
* **Decomposition rules** (`domain.DefaultRules`): a static table keyed by `offeringId`. The Fiber
  1G bundle `PO_FIBER_1G_BUNDLE` and its connectivity part `PO_FIBER_SERVICE` map to the CFS
  `CFS_HSI` realised by the RFS `RFS_GPON` (the specifications `services/service-catalog` seeds, and
  the `realised by` relationship between them). Per matching product item: a CFS item `<id>.1`
  (`action: add`, `reliesOn` the RFS item) and an RFS item `<id>.2`. An item without a rule yields no
  service item (the bundle's Wifi 6 router, which needs an `RFS_CPE` shipping item in a later slice),
  is logged at warn and recorded in `decompositions.unmapped_items`. `DECOMPOSITION_FIBER_OFFERING_IDS`
  (comma separated) adds offering ids that decompose like the bundle: the catalog generates ids
  (the seeded `Fiber Internet 1000` is a UUID), the ANALYSIS ids are conventions.
* **Why a static table, not the service catalog's API (decision for the first slice).** The mapping
  from a commercial offering to a CFS is not in the service catalog: TMF633 holds CFS to RFS
  relationships, not which product offering needs which CFS; that link (TMF620 to TMF633) has no
  home yet. Reading the CFS to RFS relationships over HTTP at decomposition time would add a
  runtime dependency (and a failure mode to retry) for data the first slice's single rule already
  encodes. Follow-up `gap-025-order-decomposition-catalog-rules`: read the RFS side from the
  service catalog's relationships once a rule can name only the CFS, and move offering to CFS into
  the catalog.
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

Queue, dead-letter exchange/queue and binding are provisioned by `scripts/rabbitmq/definitions.json`
(pinned by `cmd/server/topology_test.go`).

## 2. Operation
* `DB_URL` (required), `RABBITMQ_URL`, `HTTP_PORT` (default 8080; `/healthz`, `/readyz`, `/health`),
  `DECOMPOSITION_FIBER_OFFERING_IDS`, `ORDER_DECOMPOSITION_OUTBOX_RETENTION` (published outbox rows
  are pruned after it, default `168h`), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_order_decomposition_db` (`scripts/db-init.sql`, fresh volume only), host
  port `ORDER_DECOMPOSITION_PORT` (default 8090, probes only).
* Not covered here: the Helm chart and gitops deployment (`gap-025-order-decomposition-chart`,
  `raise-gitops-order-decomposition-deployment-items`), the consumer of the command (Service
  Ordering Management), the rule source (`gap-025-order-decomposition-catalog-rules`), `RFS_CPE`
  shipping items for devices, decomposition errors and the `decomposition_error_count` metric of
  `docs/ANALYSIS_BROADBAND.md` s.6.2, and the characteristic matrix of s.5.2 (ProfileID, QoS,
  SiteID), which needs the service order to carry characteristics.
