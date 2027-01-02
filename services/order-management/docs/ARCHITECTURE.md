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
                 evt.order.management.held    <- outbox {sagaId, orderId, customerId, reasons}
                 cmd.order.management.review  -> q.order.management  -> approve (held -> inProgress) / reject (held -> rejected)
                 evt.order.management.reviewed <- outbox {sagaId, orderId, customerId, decision, result, reason?}
                 cmd.order.management.create  -> q.order.management  -> store ProductOrder
                 evt.order.management.created <- outbox {sagaId, orderId, customerId}  (consumed by POCV's q.pocv.saga and Customer Engagement's q.customer.engagement)
                 cmd.order.management.cancel  -> q.order.management  -> cancel the ProductOrder
                 evt.order.management.cancelled <- outbox {sagaId, orderId, customerId, result}
                 evt.order.saga.status.changed (COMPLETED) -> q.order.management -> complete the ProductOrder
                 evt.order.management.completed <- outbox {sagaId, orderId, cartId, customerId, items}
                 POST .../productOrder (action delete) -> store a termination order, completed (1.7)
                 evt.order.management.termination.requested <- outbox {sagaId, orderId, customerId, terminationDate, items}
customer.events  evt.customer.deleted        -> q.order-management.customer.erasure -> erase the customer: anonymise the orders (1.8)
privacy.events   evt.privacy.customer.erased <- outbox {customerRef, service, outcome, erasedAt, counts}  (consumed by Customer Management's completion ledger)
ex.domain.service evt.service.order.state.changed -> q.order.management.fulfilment -> record the fulfilment on the ProductOrder (1.4)
                 evt.order.management.fulfilment.changed <- outbox {sagaId, orderId, serviceOrderId, fulfilmentState, fallout, ...}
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
`cancelled` (terminal) and `evt.order.management.cancelled {sagaId, orderId, customerId, result}` is queued in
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
  `sagaId` exactly like `create`, and `evt.order.management.held {sagaId, orderId, customerId, reasons}` is queued. A held order is not
  fulfilled: `evt.order.management.completed` is only published after the saga completes it. The reasons stay in the stored
  cart payload and are shown by the read API as a TMF622 `note` (`Held for credit review: ARREARS`).
* `cmd.order.management.review {orderId, decision: approved|rejected, reason?}` (published by `scripts/review-held-order.sh`;
  no HTTP write API for the review until the backends validate the JWT, `gap-010`; the cancel, s.1.5, is the one HTTP write): under the order's row lock `domain.Review` moves
  `held -> inProgress` (approved) or `held -> rejected` (rejected, terminal) and **every** review is answered with
  `evt.order.management.reviewed {sagaId, orderId, customerId, decision, result, reason?}` in the same transaction. `result`:
  `applied` (the order moved), `already_applied` (the decision was taken before, also an approval of an order that went on
  to complete: nothing changes, the answer is repeated), `conflict` (the opposite decision, or an order that was never
  held: nothing changes). Concurrent decisions cannot both apply. An unknown orderId, a non-UUID orderId, a decision other than
  approved/rejected or a payload that is not JSON is dead-lettered (`q.order.management.dlq`) without an answer.
* `evt.troubleticket.resolved` (`gap-025-assurance-resume-held-order`, s.1.3.1) is the second way the review is decided.
* `inProgress` completes with the saga (`COMPLETED` status -> `completed`) like an acknowledged order; a `rejected` order is
  terminal like a cancelled one: never completed, never cancelled (a cancel is answered `already_cancelled`).
* Rejected alternative: a `PATCH` on the TMF622 resource to change the state. Without caller authentication it would let
  anyone release a held order.

### 1.3.1 The review decided by Assurance (`evt.troubleticket.resolved`, `gap-025-assurance-resume-held-order`)
Assurance opens a credit review ticket for every held order (source `orderHeld`, `orderId`) and publishes
`evt.troubleticket.resolved` when an operator resolves it. Order Management consumes it from its own queue
`q.order.management.assurance` (bound to `ex.domain.assurance`, routing key `evt.troubleticket.resolved`, dead-letter exchange
`q.order.management.assurance.dlx` and queue `.dlq`, `scripts/rabbitmq/definitions.json`; its own queue so a poisoned ticket never
holds up the saga's commands). `OrderHandler.HandleTicketResolved`:
* a ticket whose `source` is not `orderHeld` (a service order fallout ticket, a manual one) changes nothing;
* an `orderHeld` ticket whose `resolutionCode` is `approved` or `rejected` applies that review through the review use case
  (the same `ReviewOrder` as the command, s.1.3), with the reason `assurance ticket <ticket id>`; the decision is answered
  with `evt.order.management.reviewed` as always, so POCV acts on it exactly as on an operator's command;
* any other `resolutionCode` (or none) leaves the order held and logs a warning with the ticket and order ids. Assurance refuses to
  resolve an `orderHeld` ticket with any other code (400, `services/assurance/docs/ARCHITECTURE.md`), so this only happens for a
  ticket resolved before that check or by a publisher other than Assurance;
* a payload that is not JSON, without `troubleTicket.id`, an `orderId` that is not a UUID or one no order has is dead-lettered
  (`q.order.management.assurance.dlq`); a database failure is redelivered. **Operating the DLQ:** the order, if it exists, stays
  held with nobody told, so `q.order.management.assurance.dlq` is alerted on (`OrderManagementAssuranceDlqNotEmpty`, section 1.3.2).
Exactly once: the review is idempotent per order under the order's row lock, so a redelivered or repeated event (Assurance
publishes one per ticket, at-least-once) applies nothing and is answered `already_applied`; a ticket for an order already
reviewed the other way, never held, or cancelled is answered `conflict`, changes nothing and is not an error (so no redelivery
loop); concurrent decisions cannot both apply.
Audit trail across the two systems (`gap-025-assurance-resume-held-order-followups`): the ticket id **does** reach the order side. It is the
`reason` of the review, `assurance ticket <ticket id>`, which `reviewedEvent` puts into the payload of
`evt.order.management.reviewed` (the outbox row, kept for `ORDER_MANAGEMENT_OUTBOX_RETENTION`, and the message POCV and Customer
Engagement receive); `TestRun_ResolvedHeldOrderTicketDecidesTheReview` asserts the exact reason of every answer. An auditor goes from
an approved credit review to the approving operator in two steps: the reviewed event names the ticket, and the ticket (`GET
/tmf-api/troubleTicket/v4/troubleTicket/<id>`, or `?orderId=<orderId>` from the order) has the resolution, the `resolutionCode` and
its audit trail with the operator's token subject. Decision: the `audit.logged_actions` row of the order **stays** attributed to
`system.order-management` alone and does not also carry the reason. That table is a row-change trigger on `product_orders`, which
stores no review reason, so carrying it would mean a new column (a migration, the erasure redaction of it, and a payload no one else
reads) to repeat what the outbox row and the ticket already hold. Rejected for now; revisit if an auditor must start from
`audit.logged_actions` alone.
Audit actor: the review runs as the system, `system.order-management` in `audit.logged_actions`, and the answer's outbox row
carries the correlation id only. The event's `X-User-ID` is the operator who resolved the ticket in Assurance (where the ticket,
its resolution and the audit trail name them); the handler drops it from the context (`pkg/audituser` then falls back to
`SystemUser`), as the write of an erased customer's order does (s.1.8), so one decision is not attributed to two systems' users.
Decision recorded on the task: the event drives the use case **directly**. Rejected: publishing `cmd.order.management.review` to
`ex.domain.order` and letting the command consumer apply it. That adds a broker round trip and a second delivery to lose or
duplicate, a command message that can be published by anyone with publish rights on the exchange to stand for an operator's
decision, and no benefit: the use case already is the single place the transition is decided, and POCV acts on the answer
(`evt.order.management.reviewed`) either way.

### 1.3.2 Runbook: `q.order.management.assurance.dlq` is not empty
Alert `OrderManagementAssuranceDlqNotEmpty` (chart `order-management`, `prometheusRule.enabled`, off by default; needs the Prometheus
Operator CRDs and the RabbitMQ Prometheus plugin's per-queue metrics, `prometheusRule.dlq.metric`, default `rabbitmq_detailed_queue_messages_ready{queue="q.order.management.assurance.dlq"}`).
A message there is an `evt.troubleticket.resolved` this service could never process: not JSON, no ticket id, an `orderId` that is not
a UUID or that no order has. The order (if one exists) was **not** reviewed and stays `held`, and the customer's checkout is
waiting on it. Steps: (1) read the message in the RabbitMQ management UI (Get messages, requeue off) and note the ticket id and
orderId; (2) find the order (`GET /tmf-api/productOrderingManagement/v4/productOrder`, state `held`) and the ticket
(`GET /tmf-api/troubleTicket/v4/troubleTicket/<id>`); (3) decide the held order with the operator's tool, which does not depend on the
ticket: `scripts/review-held-order.sh <orderId> approve|reject --reason "<ticket id>"` (section 1.3); (4) purge or shovel the
message out of the DLQ once the order is decided. An unknown orderId on a real ticket means the ticket and the order disagree:
tell the Assurance owner before deciding anything.
The cluster side (scraping `/metrics/detailed?family=queue_coarse_metrics`, enabling `prometheusRule`, the Prometheus Operator CRDs) is
tracked in `task/raise-gitops-order-management-dlq-alert.json` (tmf-gitops, on hold): until it lands the alert does not fire here.

### 1.4 Fulfilment (`evt.service.order.state.changed`)
Service Ordering (`services/service-ordering`) publishes the state of the service order the decomposition created for a
product order (the event's `orderId`, else its `externalId`, is the product order id; a **retry** of a failed service order,
placed by Service Ordering when the fallout ticket is resolved with `retry`, has an `externalId` of its own,
`<orderId>:retry:<ticketId>`, and `orderId` = the product order: `gap-025-assurance-resume-failed-service-order`). Order Management records it as the product order's **fulfilment**
(`gap-025-service-order-state-to-order-management`).

**Decision: the fulfilment is recorded beside the order's state, it does not map onto it.**
* `evt.order.management.completed` keeps its meaning and timing: the checkout saga completed (payment authorised,
  inventory reserved, order stored). It triggers Product Inventory, Agreement, Customer Engagement and the decomposition
  that creates the service order, so a product order `completed` that waited for the service order would deadlock the flow
  (the service order only exists after `completed`).
* The product order's `state` never changes because of a service order. Its fulfilment is a second, separate fact: the
  service order's id and state (`acknowledged`, `inProgress`, `completed`, `failed`, `cancelled`), its reason and date,
  stored on four nullable columns of `product_orders` (migration 5, all set together or all NULL, CHECK-constrained) and read
  back as `fulfilment {serviceOrderId, state, reason?, fallout, updatedAt}` on `GET .../productOrder`, absent until the
  first report.
* **What the service order's states mean** (Service Ordering, `gap-025-resource-allocation-saga`): `acknowledged` when stored,
  `inProgress` once its resource orders were requested from Resource Allocation (a new order with resource facing items is
  stored and started in one transaction, so its `acknowledged` and `inProgress` events are two events, the first written
  first), `completed` means **the service works** (every resource order answered `completed` and every activation passed its test:
  `gap-025-service-ordering-activation`), `failed` is the first failed resource order or activation (reason `resource allocation failed: <reason>` or `service activation failed: <reason>`), and
  `cancelled` can follow `acknowledged` or `inProgress`. All are covered by the rank below: `cancelled` after `inProgress` is a
  forward move to a final state and is recorded.
* Each recorded state queues the new product order notification `evt.order.management.fulfilment.changed {sagaId, orderId,
  customerId, state (the order's own), serviceOrderId, fulfilmentState, previousFulfilmentState?, reason?, fallout, date}`
  in the same transaction (exchange `ex.domain.order`). Nothing consumes it yet (POCV's `#` binding discards it); the
  completed event's consumers are untouched.
* **A failed service order is recorded as fallout**: `fulfilment.state = failed`, `fallout: true`, the reason, a TMF622 `note`
  (`Fulfilment failed (fallout): <reason>`) and a Warn log. The order stays `completed`. Raising, tracking and resolving the
  fallout is `services/assurance` (it opens a ticket from the service order event, not from this record); the SLA clock is
  `gap-025-assurance-sla-clock` and the customer notice of the delay (ANALYSIS s.6, TMF681) is not done anywhere yet: not done here.
* Rejected: (a) mapping to the order state (`inProgress` while fulfilment runs, `completed` only when the service order is):
  the deadlock above, and it would change what Product Inventory and the others get and when, or make `completed` fire twice;
  (b) publishing a second `completed` or moving the existing one behind the service order: same consumers, same problem, and a
  failed service order would have no state to land in; (c) a new product order state (`failed`, `partial`, `fulfilling`): a
  state the saga's completion and the review's rules (1.2, 1.3) would each have to learn, for what is one fact about a different
  resource; (d) TMF622 per-item state: the first slice of Service Ordering has no per-item report (items carry the order's state),
  so item states would repeat the order's; (e) a failed service order cancelling or compensating the product order: the
  customer was charged and inventory moved, undoing that is the fallout process's decision.

**Consumer.** Its own queue `q.order.management.fulfilment` (dead-letter `q.order.management.fulfilment.dlx` and `.dlq`),
bound to `ex.domain.service` for `evt.service.order.state.changed`: a consumer reads one exchange and the commands' queue is
on `ex.domain.order`, and fulfilment progress must neither queue behind nor hold up the checkout's commands.
(`scripts/rabbitmq/definitions.json`, pinned by `cmd/server/topology_test.go`.)
* **Idempotent on (serviceOrder.id, state)** and **ordered**: under the order's row lock `domain.ApplyFulfilment` decides.
  A state ahead of the recorded one (`acknowledged` < `inProgress` < `completed`, `failed`, `cancelled`) is recorded and
  notified; the same state again is a `duplicate`; an older state, a different final state after a final one, or an event of
  another service order is `stale` (except a retry, below); both change and queue nothing and are acked (Info log). States may be skipped (an
  `inProgress` before the delayed `acknowledged` is recorded, and the `acknowledged` is then stale).
* **Ordered by the state machine, not by the event dates.** The event carries `orderDate`, `startDate`, `completionDate` and
  `cancellationDate` and a failed order has no date of its own (its latest date equals the `inProgress` event's), so dates
  alone cannot order `inProgress` and `failed`. The state machine is monotonic and Service Ordering's only moves forward, so
  the rank is exact; the latest date the event carries is stored as `fulfilment.updatedAt` / `date`. Rejected: ordering by
  `orderDate`/`updated_at` (ties, and clock reads that do not exist in the payload).
* **A retry supersedes a failed service order.** A failed service order is final, so Service Ordering places a new one for
  the product order. When the recorded fulfilment is `failed`, the events of another service order **newer than the recorded
  date** (`At`) are recorded in turn (the retry's `acknowledged` replaces the fallout, `fallout` is false again); the failed
  order's events delivered again or late are not newer and stay stale, also after a second failure, and another service order never replaces a running,
  completed or cancelled one. Rejected: ranking by service order creation (not in the event), and keeping the first service order
  (the retry would be invisible and the fallout would never clear). The event's `orderId` names the product order because the retry's
  `externalId` cannot (it is unique).
* A payload that is not JSON, ids that are not UUIDs (a service order whose `orderId`, else `externalId`, is not a product order, e.g. one
  posted by hand), an unknown state, no `orderDate`, or an `orderId`/`externalId` that names no product order is dead-lettered
  (`q.order.management.fulfilment.dlq`); any other failure is retried.
* Deployment items **not done** (tmf-gitops work is on hold, nothing is raised there): the gitops mirror of the topology this
  slice added to `definitions.json`: the fanout exchange `q.order.management.fulfilment.dlx`, the queues
  `q.order.management.fulfilment` (`x-dead-letter-exchange: q.order.management.fulfilment.dlx`) and
  `q.order.management.fulfilment.dlq`, the bindings `ex.domain.service -> q.order.management.fulfilment` for
  `evt.service.order.state.changed` and `q.order.management.fulfilment.dlx -> q.order.management.fulfilment.dlq`. No new
  environment variable, secret or chart value (the database migration runs at start).

### 1.5 Product order cancel (`POST .../cancelProductOrder`, `gap-025-product-order-cancel`)
A customer or an operator can cancel a product order after its checkout, so that Service Ordering cancels the service order and
the resources are released. Until now `evt.order.management.cancelled` was only the answer to POCV's compensation command (s.1.1),
which never reaches a completed order.

**API shape (decision): TMF622 v4 `CancelProductOrder`, not a state `PATCH`.** `POST /tmf-api/productOrderingManagement/v4/cancelProductOrder`
with `{productOrder: {id}, cancellationReason?, requestedCancellationDate?}` (TMF622 v4 models a cancel as its own
resource; a `PATCH` of `state` would let any caller set any state, and `review` (s.1.3) already rejected it for that reason).
The cancel is applied before the answer, so the answer is `201` with `state: done`, the order reference and a fresh `id`; the
`CancelProductOrder` is **not stored** (no `GET .../cancelProductOrder`, no `href`): the order's `state` and the outbox event
are the record. `X-User-ID` and `X-Correlation-ID` are carried to the audit trigger and the event's headers. Errors are TMF
`{code, reason}`: `400` (no body, no `productOrder.id`), `404` (unknown or non-UUID id), `409 conflict` (see below, the reason
says why), `500`.

**Which orders (decision, the safe minimal rule, `domain.RequestCancel`).** Under the order's row lock:
* a `completed` order (the checkout saga finished: payment authorised, inventory reserved, `evt.order.management.completed`
  published, decomposition under way or done) is cancelled, unless its recorded **fulfilment is `completed`** (the service order
  allocated its resources) or it has a recorded **installation** (s.1.6). A fulfilment that is absent (decomposition has not created the service order yet),
  `acknowledged`, `inProgress` or `failed` does not hold the cancel back;
* a `cancelled` order answers `already_cancelled` (idempotent, nothing changes, an event is queued again);
* everything else is `409`: `acknowledged`/`inProgress` (still inside the saga: a cancel would leave the saga's payment and
  inventory behind and the saga would go on to complete), `held` (decided by the review: reject it), `rejected` (final), and a
  completed order whose service order completed (that is a return/disconnect, not built), and an **installed** order (a completed
  work order was recorded, s.1.6: "it is installed, a return is not supported").
Not decided here, left to the owner (nothing silently chosen): cancellation fees. **Account Payment gives the payment back** (`real-payment-refund-on-cancel`):
it consumes this event and refunds the order's captured payment in full, so this service sends no payment command and a partial cancel does not exist (a whole-order cancel is a whole refund; `services/account-payment/docs/ARCHITECTURE.md` s.5, "Order cancelled"). A service order that completes in the instant between the check and
Service Ordering's handling of the event stays completed while the product order is `cancelled` (Service Ordering leaves a
final order alone, its s.9): the operator reconciles that case.

**Event.** In the same transaction as the state change `evt.order.management.cancelled {sagaId, orderId, customerId, result,
reason?}` is queued through the outbox: `sagaId` is the **order's own saga** (the consumers require one; POCV discards the event for
a finished saga), `result` is `cancelled` or `already_cancelled` (Service Ordering cancels its order on either, so a repeat
re-delivers the cancel), `customerId` is the order's, `reason` (additive) the request's `cancellationReason`. A refused or unknown
cancel queues nothing. Customer Engagement sends its "order cancelled" notice for `cancelled` only. A cancel that is
quicker than Service Ordering's create of the service order is not lost (Service Ordering records it, `services/service-ordering/docs/ARCHITECTURE.md` s.9).

**Known limitations (follow-up: `gap-025-product-order-cancel-followups`).** A cancel changes the order, queues the event and, through
Service Ordering, cancels the service order and releases its resources, and nothing else:
* it does not deactivate the product inventory instances of the order: Product Inventory has no consumer of `evt.order.management.cancelled`,
  so the instances created from `evt.order.management.completed` stay `active` (decision: it will terminate them on the event, see
  `services/product-inventory/docs/ARCHITECTURE.md` s.4; refusing the cancel once instances exist is rejected, because the saga's own
  order `completed` event always creates them and the cancel would then never be possible; task `gap-025-product-inventory-cancel-consumer`);
* it does not reverse rating charges itself: Rating consumes `evt.order.management.cancelled` (when its queue is provisioned and named) and
  records a reversal per charge (`services/rating/docs/ARCHITECTURE.md` s.9); invoicing acting on it is task `gap-025-invoicing-reverse-cancelled-charges`. Customer Engagement reverses the loyalty points
  (`evt.order.management.cancelled` takes back what of the order's points is still unspent) and Assurance ends the order's SLA clock as `cancelled`
  (its ARCHITECTURE.md), so neither keeps the order's effects; a support ticket already open for the order stays open until an operator closes it;
* it does not charge a cancellation fee (the payment itself is refunded by Account Payment, which consumes the event);
* a product order cancelled while its service order is already completed or failed leaves the service order as it is. **How an
  operator finds that case:** Service Ordering logs at Warn the message `product order cancelled but its service order is final and stays` with the fields `orderId` (the product order),
  `serviceOrderId` and `state` (the final state). In that race Service Inventory terminates the
  order's services on the cancel event (`services/service-inventory/docs/ARCHITECTURE.md` s.1) but the
  resources stay allocated (Resource Inventory `reserved`/`installed`/`inService`, as Service Ordering sends no
  `cmd.resource.order.cancel` for a completed service order): services `terminated` with their resources still in use, until an
  operator retires them. The trace is that Warn log and nothing else: Service Ordering does not answer the cancel back, so this service
  records the cancel as done (task `gap-025-product-order-cancel-refused-answer` makes the refusal a fact Order Management records);
* a cancelled product order keeps its technician appointment until an operator cancels it (follow-up: `gap-025-appointment-order-integration-followups`).

**Authentication (decision).** Like the rest of the service the API validates no token: it must stay reachable only inside the
cluster/compose network (published on `127.0.0.1` in compose), and the BFF is where the caller's rights are checked when it
exposes the cancel (a follow-up: a customer cancels their own order only; whether an operator-only rule applies after
installation is the owner's call above). This is a write surface where s.1.3 said "no HTTP write API until the backends validate
the JWT (`gap-010`)": the difference is that the cancel can only move a finished order to a terminal state that the saga's own
compensation already produces, not release a held order for fulfilment. Rejected: leaving it a command only (`cmd.order.management.cancel`
needs a saga to compensate and cancels any non-terminal order, completed ones included, so it cannot carry the rule above) and
building a command with the same rule that only a script can send (the BFF needs a request/response).

### 1.6 Installation (`evt.workorder.completed`, `gap-025-appointment-order-integration`)
The installation visit is booked by the customer after the order exists (`services/appointment/docs/ARCHITECTURE.md` s.7). When
the technician completes the work order, Appointment and Work Force Management publishes `evt.workorder.completed
{workOrder: {id, state, appointmentId, productOrderId, completionDate, ...}}` to `ex.domain.workforce`. This service consumes it from
the **existing queue `q.workforce.completed`** (bound and dead-lettered in `definitions.json` by the appointment slice, so no
topology change) and records it as the product order's **installation**, a third fact beside the order's `state` and its
`fulfilment`: two nullable columns (migration 6, set together), shown by the REST read as `installation {workOrderId, completedAt}`,
and one `evt.order.management.installation.completed {sagaId, orderId, customerId, state, workOrderId, appointmentId?, date}` through the outbox.
* **Idempotent on the work order id and the first visit stands**, under the order's row lock: a redelivery changes nothing; a second
  completed work order of the same order is logged and ignored. A work order with no `productOrderId` (booked by hand) or a non-UUID one is
  acknowledged and ignored; a payload that is not JSON, has a non-UUID work order id, a state other than `completed` or no
  `completionDate`, or names an unknown product order, is dead-lettered (`q.workforce.completed.dlq`). A visit of a cancelled order is
  recorded and logged at Warn.
* **A visit that happened makes the order not cancellable** (`RequestCancel`: "it is installed, a return is not supported"), like a
  completed service order.
* **Why no service order state change (decision).** The service order completes when its resources are allocated and its completion will
  be gated by the installation (`gap-025-service-ordering-activation`, which changes Service Ordering's completion flow). Driving that state
  machine from a field event here would collide with it, so the visit is recorded and announced and the service order is not touched.
  Moved: letting the installation advance or gate the service order belongs to that task (`gap-025-appointment-order-integration-followups` decided not to gate it yet: which orders need a visit is a product rule, see its follow-up `gap-025-installation-gates-service-order`).

### 1.7 Product termination (`POST .../productOrder` with `action: delete`, `real-product-termination-order`)
A customer, or an operator for a customer, ends a product they own by ordering its deletion (TMF622: a product order item with
`action: delete` and `product.id`). This is the only order that can be created over REST; purchases still come from the checkout.

```
POST /tmf-api/productOrderingManagement/v4/productOrder
{"productOrderItem":[{"action":"delete","product":{"id":"<product uuid>"}}], "note":[{"text":"..."}]}
```

**Acceptance (`usecase.TerminateProducts`).** In order:
1. The body must name 1 to 20 items, every one `action: delete` with a UUID `product.id`, no product twice (`400`); an item of any other
   action is a `400` too (a purchase is not an API order).
2. **Ownership.** The service reads each product from Product Inventory (`ProductDirectory` port, `adapter/productinventory`, `GET
   /tmf-api/productInventory/v4/product/{id}` with its own client-credentials token, scope `product:read:any`). A customer token
   (`order:create` and the customer claim) reaches only its own products: another customer's product, a product with no owner and an
   unknown id are the same `404 {"code":"notFound"}`, so the API does not reveal which products exist. An operator token
   (`order:create:any`) may end the products of any customer, but one order is for **one** customer (`400` otherwise). A product that is
   already `terminated` is `409`.
3. **The sale must be over.** Under the transaction that stores the order, the order that sold the product (the product's
   `productOrderItem`) is read from this service and checked by `domain.CheckOriginal`: it must be `completed` with a recorded
   fulfilment that is `completed`, `failed` or `cancelled`, or `cancelled` (s.1.5: a cancelled order's products were never withdrawn, so
   they can be ended). A sale still being fulfilled (no fulfilment reported yet, `acknowledged`, `inProgress`) is `409` with the reason:
   a termination that ran before the service order finished would leave a service nobody owns. A sale whose service order reported
   `nothingToFulfil` is accepted whatever its state (see "A sale with no fulfilment to wait for" below). A termination order is not a sale.
4. **One termination per product.** The table `product_terminations(product_id primary key, order_id)` is claimed in the same
   transaction as the order, so two requests for the same product (a retry, a double click, an operator and the customer) create one
   order; the loser is `409`.
5. The order is stored with `kind = termination` (migration 7), state **`completed`** (the termination is accepted and published, as a
   purchase is completed once its checkout is; the fulfilment is tracked below), its own `saga_id` (a fresh UUID: no saga runs, but every
   consumer of an order event keys on one), the document `{items, terminationDate, note?}` as its cart, and, in the same
   transaction, the outbox row `evt.order.management.termination.requested`. The answer is `201` with the order and a `Location`.
   The termination date is the moment of acceptance: a product ends at once, there is no future-dated termination.

**Why a new event and not `evt.order.management.completed` (decision).** The completed event of a purchase is consumed by Product
Inventory (creates a product per item), Rating (charges), Agreement (an agreement per order), Customer Engagement (notification and
loyalty points) and Order Decomposition. A delete item would make each of them create something for an ended product. A separate event
keeps those consumers unchanged; the consumers of the termination event are Product Inventory, Order Decomposition and Billing
Invoicing (queues `q.product.inventory`, `q.order.decomposition`, `q.billing.invoicing`, bound in `scripts/rabbitmq/definitions.json`).

**Payload** (`docs/interfaces/order-management.json`): `{sagaId, orderId, customerId, terminationDate, items:[{id, action:"delete",
product:{id}, offeringId, originalOrderId, originalItemId}]}`. `originalOrderId`/`originalItemId` name the order item the product was
sold with, so no consumer calls back: Order Decomposition finds the service items, Service Ordering the service order and Billing the
charges by it.

**What happens next (the whole flow).**
```
order-management  evt.order.management.termination.requested
  -> product-inventory   product.status = terminated, terminationDate = the event's (checked against the customer again)
  -> order-decomposition cmd.service.order.create  (a service order of delete items, each naming the item it terminates)
       -> service-ordering   service order of delete items: cmd.service.deactivation.create per activated item
            -> service-activation   rolls the configuration back at the NMS; evt.service.deactivation.completed|failed
            -> service-ordering     all deactivated: cmd.resource.order.cancel (ports, VLANs, ONT back to the pool), order completed
       -> service-inventory  (evt.service.order.state.changed completed) the services of the product end up terminated
  -> billing-invoicing   later charges of the product are not billed
  evt.service.order.state.changed (externalId = the termination order id) -> q.order.management.fulfilment: s.1.4 records the fulfilment
```
The fulfilment of the termination order is recorded on it as for a purchase (s.1.4), so `fulfilment.state` is `completed` once the
resources are released, or `failed` (with the reason, the resources kept) when a deactivation failed.

**Superseded (2026-12-31, `real-product-termination-order-followups-followups`): TMF622 settles it, so the order state is to follow its fulfilment (acknowledged, inProgress, completed, failed, partial); implementation is task `product-order-state-follows-fulfilment`. Until it lands, the text below describes the behaviour.**

**The order's state does not follow its fulfilment (decision, `real-product-termination-order-followups`; deviation from TMF622).** TMF622
would hold a product order in `acknowledged`/`inProgress` and move it to `completed` or `failed` when it is fulfilled. This service
stores a termination as `completed` when it is accepted and keeps the take-down in `fulfilment` (s.1.4), exactly as for a purchase.
Why: Product Inventory, Billing and Order Decomposition act on the termination event, not on the order's state, so nothing needs the
order to wait; a `completed` order that is only `accepted` is the same convention the whole service uses (the purchase is `completed`
when its checkout saga is, long before it is fulfilled); and one rule for both kinds keeps the cancel rules (s.1.5), the review rules and
every reader of `state` unchanged. The cost: a client that reads only `state` sees `completed` for a termination that may still fail, so
a TMF622 client must read `fulfilment.state` (`completed`, `failed`) for the outcome; the interface doc says so. Rejected: moving
`state` to `failed` when the service order fails (the product *has* ended in Inventory and Billing: `failed` would say the opposite, and
a retry would have to undo it), and a new `inProgress` state for terminations only (a second meaning of `completed` per kind).

**A failed take-down (`fulfilment.state = failed` on a termination).** Product Inventory has marked the product `terminated` and Billing
has stopped charging it, `product_terminations` keeps the claim (a second request for the product is `409`, which is right: the product
is ended), but a deactivation failed, so the service stays configured on the network and its resources are kept (Service Ordering,
s.Termination: a configuration that may still run must not free its port). Nothing else records this, so it is surfaced here:
* the REST read of the order carries `fulfilment.fallout: true` and a note `Termination failed: ...` with the reason (`TerminationFailed`);
* the fulfilment notification `evt.order.management.fulfilment.changed` carries `kind: termination`, so a consumer can tell it from a failed purchase;
* Order Management logs it at Error with `alert=product_termination_failed` (orderId, serviceOrderId, reasonLength): the alert rule matches that
  attribute (this service has no metrics endpoint; a counter would add a new mechanism for one event);
* the operator lists the failures with `GET .../productOrder?kind=termination&fulfilmentState=failed` (scope `order:read:any`).
* The failure reason is free text from Service Ordering and logs are not erasable, so neither this Error nor the Warn of a failed purchase logs it: they log `reasonLength` (its length in bytes). The text is in the order's `fulfilment_reason` (read it through the REST read), which an erasure clears (s.1.8).
Services/assurance opens its fallout ticket from the same service order event (s.1.4). **Operator action:** remove the configuration at
the NMS (or fix the provider), then resolve the ticket. **Not built: an automatic retry of the failed deactivation**, because it needs
a new delete service order for an original whose first delete order is failed and final, and Service Ordering decides that (follow-up
`real-product-termination-deactivation-retry`, services/service-ordering and service-activation). Rejected here: an endpoint that
re-publishes `evt.order.management.termination.requested` (Product Inventory, Billing and Decomposition would all handle it again, and
Service Ordering would see a second delete order for the same original).

**A deactivation that never answers (dead-lettered).** When Service Activation cannot reach the NMS it retries, then dead-letters
the command (`q.service.activation.dlq`) and the deactivation stays `requested` (`docs/interfaces/external/nms.md` s.2.3): there is no
result event, so the fulfilment of the termination order stays `inProgress` (or `acknowledged`) with no failure to alert on. This service
makes it visible by age: `GET .../productOrder?kind=termination&fulfilmentState=open&createdBefore=<now minus the expected take-down time>`
lists the terminations with no final answer (an hour is far beyond a normal one), and the same query without `kind` finds purchases
whose service order is stuck. Operator action: read the message in `q.service.activation.dlq`, fix the provider and replay it
(`nms.md` s.2.3). Not built: a scheduled sweep that raises the alert by itself, and a dead-letter metric in Service Activation
(follow-up `real-product-termination-deactivation-retry`, which owns both).

**A termination order cannot be cancelled** (`RequestCancel` answers `ErrNotCancellable`, `409`): it is already completed, and undoing
a termination is a new purchase.

**Proration and refund (owner decision 2026-12-28: pro-rata credit on the next bill).** When a product is ended part-way through a paid
period, the unused days of the period it started are credited pro-rata on the next bill. This service decides nothing about it: Billing
and Invoicing consumes the termination event and makes a credit note per ended item for the unused whole UTC days of the charge's
calendar-month period (the day of the termination counts as used), VAT reversed at the rate of the credited charge, applied to the next
bill as a negative line (billing-invoicing s.9). The recurring charge of the first period was prepaid at the checkout and stays invoiced as
paid at checkout, so the credit is what the customer gets back. Billing stops: no charge rated at or after the termination date for the
product is billed. A credit larger than the bill is **kept as account credit** (owner decision 2026-12-28): it stays on the
customer's account and offsets future bills; it is not refunded to the card by default. **Not built yet:** refunding the account credit when
the customer asks or leaves (`real-product-termination-credit-payout`). Rejected: voiding the unbilled prepaid charge (money was
collected at checkout, so it would leave collected money without a VAT invoice).

**A sale with no fulfilment to wait for (`real-product-termination-without-fulfilment`).** Two kinds of sale never reach a final
fulfilment, and `CheckOriginal` accepts both once the service order has said so (`Fulfilment.NothingToFulfil`):
* an offering with **no decomposition rule** (or no termination rule) yields no service order at all: Order Decomposition publishes
  `evt.service.order.state.changed` itself (`completed`, `nothingToFulfil: true`, no items) for an order that decomposed to no service
  item;
* a service order **with no item that needs a pool resource** (a router: only `RFS_CPE`) is never started and stays `acknowledged`: Service
  Ordering announces its acknowledged event with `nothingToFulfil: true`.

The flag is stored with the fulfilment (migration 11, `fulfilment_nothing_to_fulfil boolean not null default false`), is that of the
latest recorded event (the next state, e.g. an operator driving the order, replaces it), and is shown by the REST read as
`fulfilment.nothingToFulfil`. The delete flow then ends the product in Product Inventory and Billing as for any product, and takes nothing
down: Order Decomposition finds no termination rule (its own `nothingToFulfil` event is the termination order's fulfilment) or Service
Ordering skips an original that is acknowledged with no resource order and completes the delete order at once.
Decision, with the alternatives rejected:
* *Reuse `evt.service.order.state.changed` with an additive field*, not a new event: it is already bound to `q.order.management.fulfilment`
  (and to Service Inventory and Assurance, which ignore it: no add item, not failed), so there is **no new routing key, queue or binding**
  (no change to `scripts/rabbitmq/definitions.json` or the cluster topology), and an older Order Management that ignores the field still
  accepts the termination of a `completed` report. Rejected: a new `evt.order.decomposition.no-fulfilment` event (new topology in a shared
  area for one boolean); Order Management reading the decomposition (it would call another service's database or API, and the answer
  changes with the catalog); Order Management guessing from the order's items (the rules live in the catalog replica of Order Decomposition).
* *Decomposition reports "no service items", Service Ordering reports "no resource items"*, each at the point where it knows, rather than
  one of them for both: Service Ordering never sees an order with no service item, and Order Decomposition does not know which
  specifications need pool resources.
* *Service Ordering does not complete (or cancel) such an order.* Rejected: Service Inventory creates an active service for every item of a
  `completed` order, with nothing provisioned behind it, and `completed` would claim a fulfilment that never ran; `cancelled` would
  say the customer cancelled. The order keeps its documented meaning (it starts when a component takes it).
* A `completed` report for the no-service-item case, an `acknowledged` one for the no-resource-item case: the first is final (there is no
  service order to move on), the second is the order as it is.

**Deploy order and compatibility.** The event change is additive (a new optional field; a new publisher of an existing event; no new
topology). Order Management, Order Decomposition and Service Ordering can be rolled in any order: a consumer still on the old version ignores
`nothingToFulfil`, and Order Management reads a `completed` event from Order Decomposition like any other. Until Order Management is
upgraded the products of such sales stay `409`, as before. In the dev cluster (`tmf-gitops` `clusters/dev/release/apps/tmf-platform.yaml`)
order-management, order-decomposition and service-ordering are not enabled (the chart default is `false`), so nothing is deployed
today. The migration is an expand (a column with a default): the older binary runs on the new schema. Orders decomposed or acknowledged
**before** the upgrade have no such event, so their products stay `409` until they are fixed by hand (set the fulfilment of the order, or
re-send the event).

**A termination order that decomposes to no item.** When the offering of every product being ended has no termination rule, Order Decomposition
reports the termination order itself (its `orderId`) `completed` with `nothingToFulfil: true`; the fulfilment, flag included, is recorded on the
termination order like on a sale, and means "nothing was taken down", not that a service was removed. The products are ended in Product
Inventory and Billing regardless.

**Known limitations.** Assurance's B2B order SLA clock ends only on `evt.order.management.fulfilment.changed` `completed` or `cancelled`, and
that event does not carry `nothingToFulfil`: the clock of a sale Service Ordering leaves `acknowledged` with `nothingToFulfil` stays open and
eventually breaches (tracked in `real-product-termination-without-fulfilment-followups`; fixing it needs the event to carry the flag and
Assurance to close on it, i.e. a change in `services/assurance`). A product whose sale was `failed` is ended in Inventory and Billing, with no service to take down. A sale that
was decomposed or announced before this change (above) still needs the manual fix. Service Ordering marks an order `nothingToFulfil`
only with fulfilment on (`SERVICE_ORDERING_RESOURCE_ALLOCATION`, the default): an order driven by hand over REST keeps the 409 until
an operator takes it to a final state.

### 1.8 Customer erasure (`evt.customer.deleted`, `real-gdpr-erasure-order-management`)
The contract is `docs/architecture/PERSONAL_DATA.md` s.4 (event shapes: `docs/interfaces/customer-erasure.json`); the shared kit is
`pkg/erasure`. Orders are legal records behind invoices and are **kept 7 years, anonymised, never deleted** (owner decision, EU/GDPR);
the audit copies of other data are kept 13 months.

* **Consumer.** `q.order-management.customer.erasure` is the service's own durable queue, bound to `customer.events` with
  `evt.customer.deleted`, with `q.order-management.customer.erasure.dlx` and `.dlq` (`scripts/rabbitmq/definitions.json`, pinned by
  `cmd/server/topology_test.go`). `erasure.Handler` parses the body: not an object, an id that is not a string, blank or over 255
  characters is `rabbitmq.Permanent` (dead-lettered without retries); a database failure is retried and the message acknowledged only
  after the commit.
* **One transaction** (`repository.Eraser.EraseCustomer`, port `ports.CustomerEraser`), under a per-customer advisory lock. The erase is itself
  audited as `system.order-management`: `app.current_user` is set to it as the first statement, whoever is in the request context (a
  self-service deletion carries the customer's own id, and the erase's own audit rows name the system, not the customer), and the confirmation row carries the correlation id and no user:
  1. every `product_orders` row of the customer (purchases and terminations): `customer_id` becomes one fresh `erased-<uuid v4>` for
     the run; `cart` is rewritten by `domain.AnonymiseCart`, a **whitelist** (cart id, status, version, totals and `cartTotalPrice`; per
     item the offering, quantity, prices and, for a termination, the ended product id): the place, `productConfig`, notes and any field not
     listed are dropped, the cart's `customerId` is the tombstone; `fulfilment_reason` (free text) is set to NULL. State, fulfilment state
     and installation columns stay (not personal);
  2. `audit.redact_subject` (migration 000009, rendered from the kit) redacts the audit rows of those orders in place, after the data
     change, keeping only the whitelisted keys;
  3. the outbox rows whose payload names the customer lose their `headers` (the acting user) and their payload (`{"redacted": true}`); a
     row still PENDING moves to `DEAD`, which the relay never selects. `outbox_events.status` has no CHECK constraint, so no
     `erasure.OutboxStatusMigration` is needed;
  4. the tombstone `erased_customers(customer_ref)` (migration 000008), `customer_ref` = HMAC of the id with `ERASURE_REF_KEY`;
  5. the confirmation `evt.privacy.customer.erased` as an outbox row. The relay publishes that topic to `privacy.events` (every other topic
     to `ex.domain.order`). Outcome `erased` when any row changed, else `nothing_found`; counts per table.
* **Idempotent.** A second delivery finds nothing (the ids are tombstones), changes nothing, adds no second tombstone and confirms again
  (`nothing_found`). An unknown customer is `nothing_found` and still writes the tombstone.
* **Late writes** (s.4.5). `CreateOrder` (create and hold) and `CreateTermination` check the ledger under the same lock. An order for an erased
  customer is still stored (the saga needs its reply and it is a legal record), but under its own tombstone id and with an anonymised cart; a
  termination is refused as `ErrProductNotFound` (404): the customer's products were erased with it. A fulfilment event for an anonymised
  order records the state without the reason.
  Every write on an erased customer's order (the late create and hold, a review, a fulfilment or installation event, a completion, a cancel)
  is made as the system: its `outbox_events.headers` carry the correlation id but no `user` / `X-User-ID`, and the transaction's
  `app.current_user` is switched to `system.order-management` before the first write, so the audit row's `user_name` is the system user
  and not the customer or the user the message was propagated from (`quiet` in `postgres_repo.go`). A compensating cancel reads the order
  `FOR UPDATE` before it decides, so one that races the erase waits for it and then sees the tombstone. The payload names only the tombstone,
  so no later erase delivery could scrub either record.
  Audit `user_name` (migration `000010`, the kit's `PseudonymiseActor` opt-in, owner decision 2026-12-29): an `audit.logged_actions.user_name` equal to the customer's id (exact match) becomes the tombstone id; staff and system names stay.
* **Runbook: a saga of an erased customer left without its reply.** The erase moves the customer's PENDING outbox rows to `DEAD`, so an
  `evt.order.management.created|completed|cancelled|...` reply that was still queued is never published (`PERSONAL_DATA.md` s.4.5.3 accepts
  this only when the saga reaches a terminal state first). It does: Process Order Capture's monitor (`docs/design/04_order_capture_saga.md`
  s.4.4 and s.6, `services/pocv/docs/ARCHITECTURE.md` s.6.2) sets a saga that waits longer than `SAGA_TIMEOUT` (5 minutes) to `TIMED_OUT` and, in
  one transaction, queues `cmd.inventory.resource.release` and (in `PAYMENT` or `ORDER_CREATION`) `cmd.payment.void`, so the inventory and
  the payment are released without any reply from here. What is not undone is the anonymised order itself: a late `created` reply that
  never comes cannot trigger the compensating `cmd.order.management.cancel`, so the order can stay `acknowledged` or `inProgress` (a legal
  record, kept 7 years, under its `erased-<uuid>` id). Operator queries, run on `tmf_order_management_db`:
  * orders of erased customers that did not reach a terminal state (an operator cancels one with the cancel API, scope `order:cancel:any`,
    if it must not stay open; the customer is gone, so nothing else is done for it):
    `SELECT id, saga_id, state, created_at FROM product_orders WHERE customer_id LIKE 'erased-%' AND state NOT IN ('completed','cancelled','rejected') ORDER BY created_at`;
  * the replies the erase discarded (payload and headers are already blanked, so only topic and time remain):
    `SELECT topic, created_at FROM outbox_events WHERE status = 'DEAD' AND payload = '{"redacted": true}' ORDER BY created_at`;
  * the saga side, on `tmf_pocv_db`, for each `saga_id` of the first query:
    `SELECT status, current_step, updated_at FROM saga_instances WHERE id = '<saga_id>'`; a saga that is still `PENDING`, `IN_PROGRESS` or
    `COMPENSATING` more than `SAGA_TIMEOUT` after `updated_at` means the monitor is not running: page the pocv owner.
* **Keys.** `ERASURE_REF_KEY` is required (`erasure.LoadConsumerKeys`): the service does not start without it unless `APP_ENV` is `dev`,
  `development`, `test` or `local` (a public development key and a warning); docker compose sets `APP_ENV=local`.

## 2. REST API
`GET /tmf-api/productOrderingManagement/v4/productOrder` (`offset`, `limit` <= 500, newest first,
`X-Result-Count`) and `GET .../productOrder/{id}`; unknown or non-UUID id is 404. Fields: `id`,
`href`, `externalId` (the saga id), `state` (`acknowledged`, `held`, `inProgress`, `rejected`, `completed`, `cancelled`), `orderDate`, `cartId`, `relatedParty` (the customer),
`productOrderItem` (the cart's items), `orderTotalPrice` (the cart's total price list, see below), for a held order a `note` with the referral reasons, and once Service Ordering has reported, `fulfilment` (s.1.4; a failed one also adds a `note`). Orders are never created over REST (only as the result of a
saga, with one exception, the termination `POST .../productOrder` of s.1.7); the other write is the cancel, `POST .../cancelProductOrder` (s.1.5). Every call needs a bearer token (s.2.2); there is no gateway route yet (published on `127.0.0.1` in the
compose stack only). The BFF reads an order for the customer's confirmation page with its own service credential (`GET /api/me/orders/{id}`).

### 2.2 Authentication and authorization (`real-order-management-api-auth`)
The shared mechanism is `pkg/apiauth` (`docs/architecture/API_AUTH.md`): the service validates the same JWT the BFF accepts (RS256,
signature from the issuer's JWKS, issuer, audience, expiry) and fails closed.
* **No token, an invalid, expired or wrong-audience token: `401`** (`WWW-Authenticate: Bearer`), on every `/tmf-api/` path (an unknown
  path included) before the router or the use case is reached. The probes (`/healthz`, `/readyz`, `/health`) stay open.
* **Scopes** (a `scope` string and/or an Auth0 `permissions` array):

  | Operation | Customer token | Operator / service token |
  | --- | --- | --- |
  | `GET .../productOrder/{id}` | `order:read` + customer claim, own orders only | `order:read:any`, any order |
  | `GET .../productOrder` (list) | `403` | `order:read:any` |
  | `POST .../cancelProductOrder` | `order:cancel` + customer claim, own orders only | `order:cancel:any`, any order |
  | `POST .../productOrder` (delete items, s.1.7) | `order:create` + customer claim, own products only | `order:create:any`, the products of one customer |

* **Customer scoping.** A customer token carries the customer's id in the claim `https://tmf.rohekood.com/customer_id`
  (`CUSTOMER_ID_CLAIM_KEY` overrides the name); it is compared with the order's customer (`relatedParty` role `customer`). Another
  customer's order, an order with no customer and an unknown id all answer the same `404 {"code":"notFound"}`, so the API does
  not reveal which order ids exist, and a cancel of a foreign order is never attempted. Missing scope, or the plain scope without a
  customer claim, is `403` with `WWW-Authenticate: Bearer error="insufficient_scope", scope="..."` (the answer depends on the token only,
  never on the order). The scope is checked before the body is read; the ownership check precedes the cancel.
* **Reading Product Inventory.** The termination reads the product as itself (OAuth2 client credentials, scope `product:read:any`,
  `PRODUCT_INVENTORY_CLIENT_ID` / `_SECRET` at `AUTH_TOKEN_URL`, audience `AUTH_AUDIENCE`, `PRODUCT_INVENTORY_URL`): it does the
  customer scoping itself with the caller's customer claim. Blast radius: the credential reads every product, so give it a dedicated M2M
  application holding only `product:read:any`. An empty `PRODUCT_INVENTORY_URL` turns the termination off (`501`).
* **Audit identity.** The audit user and the outbox `X-User-ID` are the token's `sub`, no longer the `X-User-ID` request header (a
  caller could set any value there). `X-Correlation-ID` is still taken from the header.
* **Configuration (required at start).** `AUTH_ISSUER_URL` (the exact `iss`, trailing slash included; Auth0:
  `https://<tenant>/`) and `AUTH_AUDIENCE`; the service refuses to start without them. A plain-`http` issuer (the dev-auth local issuer)
  is refused when `KUBERNETES_SERVICE_HOST` is set or `APP_ENV` is `production`/`prod`. Compose derives both from `AUTH0_DOMAIN` /
  `AUTH0_AUDIENCE` and, with `--profile dev-auth`, `AUTH_ISSUER_URL=http://token-issuer:9000/`.
* **Callers.** The BFF is the only caller. It cannot forward the customer's token (Auth0's access token has no customer id: the BFF
  resolves email -> party -> customer itself), so it uses a service credential, the OAuth2 client-credentials grant
  (`ORDER_MANAGEMENT_CLIENT_ID` / `_SECRET`, scope `order:read:any`, plus a token of `order:cancel:any` for the customer's cancel, `pkg/apiauth.ClientCredentials`, cached until shortly before expiry),
  and keeps doing the customer scoping on `/api/me/orders/{id}` (and the appointment routes' ownership check). The smoke script
  `scripts/smoke-pocv-saga-payment.sh` takes `ORDER_MANAGEMENT_TOKEN`.
* **Blast radius of the BFF credential.** `order:read:any` and `order:cancel:any` read and cancel every order, so a compromise of the BFF (or of its client secret)
  exposes every customer's orders, not just the signed-in one: the BFF's customer scoping is the only per-customer barrier. Run the BFF
  with a dedicated M2M application that holds only these scopes (not shared with other clients), rotate its secret on a schedule and on
  any suspected exposure, and add a network policy so that only the BFF can reach order-management. See `docs/architecture/API_AUTH.md`.
* **Decisions.** (1) Shared package `pkg/apiauth` rather than per-service copies or the BFF's `internal/auth` (not importable): it reuses
  the same validator library (`go-jwt-middleware/validator`) and JWKS discovery as the BFF. (2) Scope names `order:read[:any]` and
  `order:cancel[:any]`, a plain scope for the customer's own and `:any` for the operator, so a customer role can never be granted
  cross-customer access by a missing check alone. (3) Listing is operator-only: the collection has no customer filter and a customer
  reads the orders it knows by id. (4) 404, not 403, for a foreign order, so existence is not leaked.

**Known limitations.**
* The identity provider must emit the customer claim for customer tokens (an Auth0 Login Action reading the provisioned customer; today
  it only adds the email claim, `docs/plans/08_login_customer_provisioning.md`). Until it does, a customer token reaches no order
  directly (a `403`); the BFF is unaffected because it uses its service credential.
  Follow-up: `real-auth0-customer-id-claim`.
* The scopes are not yet granted by a role model: `gap-010-jwt-roles-scopes-authorization` defines the platform's roles and scopes and
  should map operators/agents to `order:read:any` / `order:cancel:any`.
* A customer cannot list its own orders over this API (operator-only); the BFF offers the customer a cancel of its own order
  (`POST /api/me/orders/{id}/cancel`, `real-bff-order-cancel`): it checks ownership itself and calls cancelProductOrder with a client-credentials
  token of scope `order:cancel:any`, so that scope is granted to the BFF's application as well (blast radius: it can cancel any order).
* No Helm chart or gitops values exist yet (`gap-002-order-management-chart`): it must set `AUTH_ISSUER_URL` (https) and `AUTH_AUDIENCE`, and
  the BFF chart `ORDER_MANAGEMENT_URL`, `ORDER_MANAGEMENT_CLIENT_ID` and the secret `ORDER_MANAGEMENT_CLIENT_SECRET`.
* The JWKS is cached for five minutes: a rotated signing key is accepted after at most that long.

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
* `PRODUCT_INVENTORY_URL`, `AUTH_TOKEN_URL`, `PRODUCT_INVENTORY_CLIENT_ID`, `PRODUCT_INVENTORY_CLIENT_SECRET` (s.2.2: the termination's
  ownership check; empty `PRODUCT_INVENTORY_URL` = termination off, the other three are required when it is set).
* `ERASURE_REF_KEY` (hex, at least 32 bytes, the same value in every service that consumes `evt.customer.deleted`; required unless `APP_ENV` is `dev`, `development`, `test` or `local`, s.1.8; `docs/PRODUCTION_SECRETS.md`).
* Queues consumed: `q.order.management`, `q.order.management.fulfilment`, `q.order.management.assurance` (s.1.3.1), `q.workforce.completed`
  and `q.order-management.customer.erasure`; each with a dead-letter chain in `scripts/rabbitmq/definitions.json`.
* `DB_URL`, `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (required, s.2.2), `APP_ENV`, `CUSTOMER_ID_CLAIM_KEY`, `RABBITMQ_URL`, `ORDER_MANAGEMENT_OUTBOX_RETENTION` (Go duration, default
  `168h`, must be positive; an invalid value stops the service at start: how long a PUBLISHED outbox
  row is kept, s.1), `HTTP_PORT` (default 8080; the REST API and the probes
  `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_order_management_db` (`scripts/db-init.sql`, fresh volume only).
* Not covered here: the Helm chart
  and gitops deployment (follow-up on this board).
