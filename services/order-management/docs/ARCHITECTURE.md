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
ex.domain.order  cmd.order.management.hold    -> q.order.management  -> store ProductOrder held (referred checkout, 1.3)
                 evt.order.management.held    <- outbox {sagaId, orderId, reasons}
                 cmd.order.management.review  -> q.order.management  -> approve (held -> inProgress) / reject (held -> rejected)
                 evt.order.management.reviewed <- outbox {sagaId, orderId, decision, result, reason?}
                 cmd.order.management.create  -> q.order.management  -> store ProductOrder
                 evt.order.management.created <- outbox {sagaId, orderId, customerId}  (consumed by POCV's q.pocv.saga and Customer Engagement's q.customer.engagement)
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
* Consumers: Product Inventory (`q.product.inventory`, one product per item) and Agreement
  Management (`q.agreement`, one agreement per order); neither calls this service back.

### 1.3 Hold and review (`cmd.order.management.hold`, `cmd.order.management.review`)
The credit referral review (`gap-025-credit-referral-review`, `docs/design/04_order_capture_saga.md` s.7). For a
checkout whose credit check was referred POCV sends `cmd.order.management.hold` (the cart payload, `sagaId`, and
`creditReferral {reasons}`) instead of `create`, before anything is reserved or charged:
* The order is stored in TMF622 state **`held`** (acknowledged by the saga and held in the same transaction), idempotent per
  `sagaId` exactly like `create`, and `evt.order.management.held {sagaId, orderId, reasons}` is queued. A held order is not
  fulfilled: `evt.order.management.completed` is only published after the saga completes it. The reasons stay in the stored
  cart payload and are shown by the read API as a TMF622 `note` (`Held for credit review: ARREARS`).
* `cmd.order.management.review {orderId, decision: approved|rejected, reason?}` (published by `scripts/review-held-order.sh`;
  no HTTP write API until the backends validate the JWT, `gap-010`): under the order's row lock `domain.Review` moves
  `held -> inProgress` (approved) or `held -> rejected` (rejected, terminal) and **every** review is answered with
  `evt.order.management.reviewed {sagaId, orderId, decision, result, reason?}` in the same transaction. `result`:
  `applied` (the order moved), `already_applied` (the decision was taken before, also an approval of an order that went on
  to complete: nothing changes, the answer is repeated), `conflict` (the opposite decision, or an order that was never
  held: nothing changes). Concurrent decisions cannot both apply. An unknown orderId, a non-UUID orderId, a decision other than
  approved/rejected or a payload that is not JSON is dead-lettered (`q.order.management.dlq`) without an answer.
* `inProgress` completes with the saga (`COMPLETED` status -> `completed`) like an acknowledged order; a `rejected` order is
  terminal like a cancelled one: never completed, never cancelled (a cancel is answered `already_cancelled`).
* Rejected alternative: a `PATCH` on the TMF622 resource to change the state. Without caller authentication it would let
  anyone release a held order.

## 2. REST API (read only)
`GET /tmf-api/productOrderingManagement/v4/productOrder` (`offset`, `limit` <= 500, newest first,
`X-Result-Count`) and `GET .../productOrder/{id}`; unknown or non-UUID id is 404. Fields: `id`,
`href`, `externalId` (the saga id), `state` (`acknowledged`, `held`, `inProgress`, `rejected`, `completed`, `cancelled`), `orderDate`, `cartId`, `relatedParty` (the customer),
`productOrderItem` (the cart's items), `orderTotalPrice` (the cart's total price list, see below), and for a held order a `note` with the referral reasons. There is no POST: orders exist only as the result of a
saga. The API has no authentication and no gateway route yet (published on `127.0.0.1` in the
compose stack only); the BFF/UI integration is a follow-up.

### 2.1 One-time fee (`gap-008-onetime-fee-order`)
An order whose cart has an install fee carries it as its own price next to the recurring one (owner decision
2026-12-24: a separate `oneTime` line, VAT applies, no tier discount or campaigns, charged once with the first
bill). Nothing new is stored: the order keeps the cart payload as received (JSONB), whose `cartTotalPrice` and
per-item `itemPrice` lists (`docs/interfaces/shopping-cart.json`) already carry the fee. The read derives the TMF622
view from it:
* `productOrderItem[].itemPrice` is the cart item's list as is, present on every item: the recurring entry first, then
  a `oneTime` entry only on an item with a fee (the cart always sends it, so an item without a fee has the recurring
  entry alone); the item's `price` stays the recurring price. The read passes the items through unchanged and does
  not add anything: an order stored before the cart always sent `itemPrice` may lack it on an item without a fee, so a
  client must tolerate a missing `itemPrice` on older orders (orders created with the current cart always have it).
* `orderTotalPrice` is the cart's `cartTotalPrice` as is (recurring entry first, then `oneTime`
  `{priceType, amount (gross), netAmount, taxAmount, taxRate, currency}`), always present when the stored cart
  has a `cartTotalPrice` (the recurring entry alone for an order without a fee, so a client reads one shape); omitted
  only for an order stored before `cartTotalPrice` existed.
Not charged yet: the checkout saga's payment step still authorises the recurring gross only
(`gap-008-onetime-fee-payment` charges the fee).

## 3. Operation
* `DB_URL` (required), `RABBITMQ_URL`, `ORDER_MANAGEMENT_OUTBOX_RETENTION` (Go duration, default
  `168h`, must be positive; an invalid value stops the service at start: how long a PUBLISHED outbox
  row is kept, s.1), `HTTP_PORT` (default 8080; the REST API and the probes
  `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_order_management_db` (`scripts/db-init.sql`, fresh volume only).
* Not covered here: the Helm chart
  and gitops deployment (follow-up on this board), BFF/UI access to orders.
