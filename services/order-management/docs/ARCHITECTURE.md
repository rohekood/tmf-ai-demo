# Architecture: Order Management Service

## Overview
Order Management is the third participant of the checkout saga (`docs/design/04_order_capture_saga.md`
s.2) and a real TMF622 Product Ordering service (owner answer D to Q1, task
`gap-025-order-to-cash-scope`): it stores the order the saga creates and tells POCV, which then
completes the saga. POCV never creates orders itself. Hexagonal layout like the other Postgres services
(`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM, golang-migrate
migrations, transactional outbox.

## 1. Flow

```
ex.domain.order  cmd.order.management.create  -> q.order.management  -> store ProductOrder
                 evt.order.management.created <- outbox {sagaId, orderId}  (consumed by POCV's q.pocv.saga)
                 cmd.order.management.cancel  -> q.order.management  -> cancel the ProductOrder
                 evt.order.management.cancelled <- outbox {sagaId, orderId, result}
                 evt.order.saga.status.changed (COMPLETED) -> q.order.management -> complete the ProductOrder
                 evt.order.management.completed <- outbox {sagaId, orderId, cartId, customerId, items}
```

* The command is the cart payload plus `sagaId` (`docs/interfaces/order-management.json`). The
  order is stored with the whole payload (JSONB), its `cartId` and `customerId`, state
  `acknowledged`.
* The reply echoes the command's `sagaId` and carries the new order's UUID. POCV drops a reply
  missing either field, so both are always set; POCV's `HandleOrderCreated` records `orderId` and
  completes the saga.
* The order and its outbox row are written in **one transaction**; the outbox worker relays
  the row to `ex.domain.order` (at-least-once), re-attaching only the stored `user`, `X-User-ID` and
  `X-Correlation-ID` headers (never an Authorization).
* **Published rows are pruned.** The relay never deletes what it published, so the shared `tmf/pkg/outbox.Pruner`
  (wired by the service) deletes, once an hour, the PUBLISHED rows created more than `ORDER_MANAGEMENT_OUTBOX_RETENTION`
  ago (default 7 days; a Go duration parsed by `pkg/envconfig`, must be positive). PENDING rows are never deleted, however old. The age is the row's
  `created_at` (there is no published-at column; a row is relayed within a second of creation),
  served by the partial index `idx_outbox_published` (migration 4). No reader needs a PUBLISHED row:
  the redelivery lookup (`idx_outbox_pending_saga`) reads PENDING rows only, and idempotency rests
  on `product_orders.saga_id`, so a redelivery after the prune still reads back the first order and
  repeats the reply. The retention is therefore operational (diagnosis, replay), not a correctness bound.
* **Idempotency**: `product_orders.saga_id` is unique. A redelivered command inserts nothing
  (`ON CONFLICT DO NOTHING`), reads back the order of that saga and queues the reply again with the
  *first* order's id, so POCV always hears about one order per saga.
* A command that can never succeed (not JSON, `sagaId` not a UUID) is dead-lettered
  (`rabbitmq.Permanent`) to `q.order.management.dlq`; any other failure is retried by the consumer.

Queue, dead-letter exchange/queue and bindings are provisioned by `scripts/rabbitmq/definitions.json`
(pinned by `cmd/server/topology_test.go`). The queue is named for the service, not the command: both
commands share it, through one consumer with one handler per routing key.

### 1.1 Cancel (`cmd.order.management.cancel`)
POCV queues `{sagaId, orderId, reason}` when `evt.order.management.created` arrives for a saga that
already `TIMED_OUT` (`services/pocv/docs/ARCHITECTURE.md` s.6.2). The order's state becomes
`cancelled` (terminal) and `evt.order.management.cancelled {sagaId, orderId, result}` is queued in
the same transaction, in **every** case:
* `cancelled`: the order existed and was not cancelled; one conditional `UPDATE ... WHERE state <>
  'cancelled'` decides it atomically, so concurrent cancels cannot both answer `cancelled`.
* `already_cancelled`: a redelivered cancel; nothing changes (`updated_at` stays).
* `not_found`: no order has that id (or the id is not a UUID, which no order can have); nothing is
  stored, no tombstone: the command is only queued after the creation reply, so it cannot
  overtake the creation.
* A command that is not JSON or whose `sagaId` is not a UUID can never be answered (the answer is
  matched to a saga by its id) and is dead-lettered to `q.order.management.dlq`; any other failure is
  retried. The `reason` is carried in the command only.
* **Cancels queued before the service runs** wait in `q.order.management`, which exists from broker
  start (definitions.json), and are handled in order once the service starts. A cancel before the
  creation was processed does not occur (see above). No reconciliation of `TIMED_OUT` sagas exists
  or is needed.

### 1.2 Complete (`evt.order.saga.status.changed` COMPLETED)
Until this slice nothing completed an order: it was `acknowledged` when stored and POCV completed
the *saga* on the `created` reply, so the order of record never learnt that the checkout succeeded
(payment authorised) and consumers had to take the saga's status event, which carries neither
customer nor items. Order Management now completes the order itself:
* It consumes POCV's `evt.order.saga.status.changed` on `q.order.management` (binding in
  `scripts/rabbitmq/definitions.json`; the same consumer and queue as the commands, so a create is
  handled before the COMPLETED status that follows it). Only `COMPLETED` matters, and only its
  `orderId` (the saga records it once this service replied `created`).
* In one transaction (row lock on the order) the order becomes `completed` (terminal; `updated_at`
  stamped) and `evt.order.management.completed {sagaId, orderId, cartId, customerId, items}` is
  queued in the outbox: the customer and the cart's items exactly as stored (`[]` when the order has
  none), so a consumer needs no call back. The outbox row carries the status event's
  `X-User-ID` / `X-Correlation-ID`.
* **Idempotent, one event per order**: a redelivered status finds the order `completed` and queues
  nothing. A **cancelled** order is never completed (a cancel is only sent for a saga that timed out,
  which never becomes COMPLETED, so this is defence in depth); it is logged at Warn and acked.
* A COMPLETED status whose `orderId` is not a UUID or names no order, or a payload that is not JSON,
  is dead-lettered (`q.order.management.dlq`). Every other status is acked and ignored.
* Rejected: completing the order on the `created` reply or at create time (before payment is known
  to have succeeded: the order would be "completed" for a saga that can still fail and compensate),
  and POCV publishing the event itself (POCV does not own the order or hold the customer/items
  beyond the cart payload; the order of record must publish its own state changes).
* Consumers: Product Inventory (`q.product.inventory`, one product per item). Agreement Management
  still reads the saga status event and calls this service over REST; whether it should take this
  event instead is a follow-up on `gap-025-agreement-management-followups`.

## 2. REST API (read only)
`GET /tmf-api/productOrderingManagement/v4/productOrder` (`offset`, `limit` <= 500, newest first,
`X-Result-Count`) and `GET .../productOrder/{id}`; unknown or non-UUID id is 404. Fields: `id`,
`href`, `externalId` (the saga id), `state` (`acknowledged`, `completed`, `cancelled`), `orderDate`, `cartId`, `relatedParty` (the customer),
`productOrderItem` (the cart's items). There is no POST: orders exist only as the result of a
saga. The API has no authentication and no gateway route yet (published on `127.0.0.1` in the
compose stack only); the BFF/UI integration is a follow-up.

## 3. Operation
* `DB_URL` (required), `RABBITMQ_URL`, `ORDER_MANAGEMENT_OUTBOX_RETENTION` (Go duration, default
  `168h`, must be positive; an invalid value stops the service at start: how long a PUBLISHED outbox
  row is kept, s.1), `HTTP_PORT` (default 8080; the REST API and the probes
  `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_order_management_db` (`scripts/db-init.sql`, fresh volume only).
* Not covered here: the Helm chart
  and gitops deployment (follow-up on this board), BFF/UI access to orders.
