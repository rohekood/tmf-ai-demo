# Architecture: Customer Engagement Service

## Overview
Customer Engagement is the customer-facing side effects of orders (`docs/ANALYSIS.md` s.2.2; owner
answer D to Q1 on `gap-025-order-to-cash-scope`). One service hosts two ODA components, because
both are driven by the same two Order Management events and neither has another trigger yet:

* **Communication Management** (TMF681): the order-created, -completed, -held, -cancelled and
  -rejected notifications.
* **Loyalty Management** (TMF658): the points a completed order earns.

This is the **first slice**: notifications go through a **mock channel** that writes a redacted
line to the log, and the points follow one rule (section 4). Northbound: a read-only REST API,
unauthenticated until `gap-025-customer-engagement-api-auth`. Southbound: nothing; the service
publishes no events (so it has no outbox).

```
ex.domain.order  evt.order.management.created   -> q.customer.engagement -> notification "orderCreated"
                 evt.order.management.completed -> q.customer.engagement -> points accrued, then
                                                                            notification "orderCompleted"
                 evt.order.management.held      -> q.customer.engagement -> notification "orderHeld"
                 evt.order.management.cancelled -> q.customer.engagement -> "orderCancelled" (result cancelled)
                 evt.order.management.reviewed  -> q.customer.engagement -> "orderRejected" (decision rejected)
                 (dead letters: q.customer.engagement.dlx -> q.customer.engagement.dlq)
```

## 1. Model (`internal/core/domain`)
* **Message** (TMF681 `CommunicationMessage`): `type` (`orderCreated`, `orderCompleted`,
  `orderHeld`, `orderCancelled`, `orderRejected`),
  `channelType` (`log`, the mock channel; TMF `messageType`), `state` (`initial`, then `completed`
  once the channel took it, or `failed` once it refused the send `MaxSendAttempts` = 3 times; the
  count is `attempts`, not exposed), `subject`, `content`, the receiver (the **opaque customer id**) and the
  order id (a `characteristic`). **No name, e-mail address or phone number is stored or logged**:
  the real channel (follow-up) resolves the contact from Customer Management when it sends.
* **LoyaltyAccount** (TMF658): one per customer, `balance` in points (`unit: point`). Created by the
  customer's first accrual.
* **Accrual**: the ledger row of one order: points, the basis they were computed from and its currency.

## 2. Events consumed (`internal/adapter/handler`, `cmd/server`)
One queue, `q.customer.engagement`, bound to `ex.domain.order` for the five keys; contract in
`docs/interfaces/order-management.json`. Delivery is at-least-once (the shared consumer retries a
transient failure three times, then the broker redelivers; a permanent failure is dead-lettered).

| Event | Payload read | Effect |
| --- | --- | --- |
| `evt.order.management.created` | `orderId`, `customerId` | one `orderCreated` message, sent through the channel |
| `evt.order.management.completed` | `orderId`, `customerId`, `items` | points accrued (section 4), then one `orderCompleted` message |
| `evt.order.management.held` | `orderId`, `customerId` (optional) | one `orderHeld` message |
| `evt.order.management.cancelled` | `orderId`, `result`, `customerId` (optional) | one `orderCancelled` message when `result` is `cancelled`; `already_cancelled`, `not_found` and any other result send nothing |
| `evt.order.management.reviewed` | `orderId`, `decision`, `result`, `customerId` (optional) | one `orderRejected` message when `decision` is `rejected` and `result` is `applied` or `already_applied`; an approval (the order resumes and its completion notifies) and a `conflict` send nothing |

**Customer of a held, cancelled or reviewed event.** These three events do not carry a
`customerId` today (`docs/interfaces/order-management.json`). The use case takes the event's own
`customerId` when there is one (so the contract can grow it additively) and otherwise the customer
of any message already stored for the order (`communication_messages.customer_id`, the oldest).
Consequence, accepted until `gap-025-order-management-customer-id-on-order-events`: a **cancelled**
order that was announced by an `orderCreated` message is notified; a **held** order has no earlier
message (a referred checkout publishes `held` instead of `created`), so it and its later rejection
are logged (Warn, order id only) and dropped. A failed lookup (database) is an error, so the event
is retried, not dropped. The message texts are placeholders of the mock channel
(`domain.NewMessage`); product wording is for the real channel.

`customerId` was added to `evt.order.management.created` for this service (additive: POCV reads
`sagaId` and `orderId` only). An event **without** a `customerId` is logged (Warn, order id only)
and dropped: nobody to notify or credit, and a redelivery would not help. An event that can never
be processed (not JSON, an `orderId` that is no UUID, a `customerId` over 128 characters, prices or
quantities that are not non-negative numbers) is dead-lettered (`rabbitmq.Permanent`) into
`q.customer.engagement.dlq`.

**Rollout consequence:** `evt.order.management.created` events published (or still in flight) by an
Order Management that predates the `customerId` change carry no `customerId`, so they are
acknowledged with the warning above and those orders get no `orderCreated` notification. The
`completed` event is unaffected. **Decision (`gap-025-customer-engagement-followups`): no backfill.**
The broker does not retain consumed events and Order Management offers no replay, so a backfill
would have to re-derive "order received" from the order table of another service, and would send
a late "your order has been received" for orders that may long be completed. The demo accepts the
gap; only orders created after the `customerId` change are notified.

## 3. Idempotency
Every step is keyed by the order, in the database, so it holds across redeliveries, restarts and
replicas:
* `communication_messages` has `UNIQUE (order_id, type)`: the insert is `ON CONFLICT DO NOTHING`
  and the stored row is read back. A message already `completed` is not sent again.
* `loyalty_accruals` has `UNIQUE (order_id)`. The accrual insert and the credit of the customer's
  account (`loyalty_accounts`, upsert on `customer_id`, `balance = balance + points`) are **one
  transaction**: a duplicate inserts nothing and credits nothing, and a failure after the insert
  rolls the ledger row back with it.
* **Send** is store, send, mark: the row is committed `initial`, the channel is called, the row
  becomes `completed`. A failure in between returns an error, the event is redelivered and the send
  is repeated: **at-least-once send, exactly-once record**. For the log channel a repeat is one
  more log line; a real channel needs the protection listed in `gap-025-customer-engagement-real-channel`.
* **A channel that refuses the send** is counted (`RecordSendFailure`, one statement, only on an
  `initial` row): below `MaxSendAttempts` (3) the error is returned and the event is retried; the
  shared consumer retries a handler three times in process, so one delivery reaches the ceiling:
  the message becomes `failed` and the event is **acknowledged** (an error log with ids only; the
  channel's own cause is not logged here, it may hold a contact). A `failed` message is not sent
  again by an event; re-sending it is an operator action (`gap-025-customer-engagement-resend`,
  which needs the API's operator role first). Tests: `TestNotify_ABrokenChannelFailsTheMessageAtTheCeiling`,
  `TestRecordSendFailure_CountsAndFailsAtTheCeiling`.
* For a completed order the points are accrued **before** the notification, so a retried
  notification never touches the balance.

Tests: `TestAccrue_ConcurrentRedeliveriesCreditOnce`, `TestCreateMessage_ConcurrentDuplicatesInsertOne`
(8 racers: one winner), `TestOrderCompleted_AccruesPointsAndNotifiesOncePerOrder`, and
`TestRun_EndToEnd` (real broker and database: duplicated events change nothing).

## 4. The points rule
**One point per whole currency unit of the order's recurring net amount, rounded down.** The amount
is the sum over the order's items of the recurring unit price times the quantity.
* The unit price is the `itemPrice` entry of `priceType` `recurring`, else `unitAmount` (docs/interfaces/shopping-cart.json);
  an item with neither adds nothing, an item without `quantity` counts once.
* A one-time fee (install fee) earns nothing: it is not the customer's commitment.
* **Net, not gross**: the completed event carries the items' net prices and no tax rate, and the
  rule must not call back. Gross is a follow-up (needs the tax rate or `cartTotalPrice` in the event).
* No currency conversion: points are currency-agnostic; the basis and the first item's currency
  are kept on the accrual for audit. An order under one currency unit earns 0 points and still
  records its accrual (so it is not re-evaluated).
* Example: 2 x 49.99 + 10.00 (EUR, plus a 99 one-time fee) = 109.98 -> **109 points**.

## 5. REST API (`internal/adapter/handler`)
| Method and path | Meaning |
| --- | --- |
| `GET /tmf-api/communicationManagement/v4/communicationMessage?receiver.id=<customer>` | TMF681 list, newest first; `receiver.id` (1-128 chars) is **required** (400 without), `offset`/`limit` (default 100, max 500), `X-Total-Count` |
| `GET /tmf-api/communicationManagement/v4/communicationMessage/{id}` | one message (404 for an unknown or non-UUID id) |
| `GET /tmf-api/loyaltyManagement/v4/loyaltyAccount?relatedParty.id=<customer>` | TMF658 list: the customer's account, `[]` before the first completed order; `relatedParty.id` is required |
| `GET /tmf-api/loyaltyManagement/v4/loyaltyAccount/{id}` | one account with `balance: {amount, unit: "point"}` |

There is no unfiltered listing. Errors use the TMF envelope `{code, reason, message, status}`; an
unexpected error is a 500 whose cause is logged, never sent. Probes on the same port: `/healthz`
(liveness, also red when the consumer stopped), `/readyz` and `/health` (database, broker
connection and consumer).

## 6. Persistence (`internal/adapter/repository`)
PostgreSQL (`tmf_customer_engagement_db`), migrations embedded in the binary, GORM, all three tables
audited (`audit_trigger`; the acting user is set per transaction by `TransactionManager.Run`, the
system user `system.customer-engagement` when the event carries none; writes take `WriteTx`, so a
write outside a transaction is refused, pinned by a source scan and a runtime test).

## 7. PII and logging
The service holds the opaque customer id and the order id, nothing else about a person. The mock
channel logs `{channel, messageId, type, customerId, orderId}`: not the subject, not the content.
HTTP request logs carry method, path, status and correlation id, **never the query string**
(it names the customer). `TestLog_SendWritesARedactedSummary` and
`TestMiddleware_EchoesTheCorrelationIdAndNeverLogsTheQuery` pin both.

## 8. Operations
Environment: `DB_URL` and `RABBITMQ_URL` (required), `HTTP_PORT` (default 8080), the `DB_*` pool
settings of `pkg/dbpool`. Compose: service `customer-engagement`, port
`${CUSTOMER_ENGAGEMENT_PORT:-8094}`, database from `scripts/db-init.sql`. The broker topology is in
`scripts/rabbitmq/definitions.json` (queue, dead-letter exchange and queue, six bindings; pinned
by `TestDefinitionsBindTheEngagementFlow`); the tmf-gitops mirror is recorded in
`gap-025-customer-engagement-chart` (its binding list predates the held, cancelled and reviewed
bindings: run `scripts/check-rabbitmq-gitops-sync.sh` when the gitops items exist).

## 9. Not here yet
* No chart (`gap-025-customer-engagement-chart`); the API is unauthenticated
  (`gap-025-customer-engagement-api-auth`).
* BFF and demo-ui view: `gap-025-customer-engagement-bff-ui`.
* A real channel and its at-most-once send protection: `gap-025-customer-engagement-real-channel`;
  the operator re-send of a `failed` or `initial` message: `gap-025-customer-engagement-resend`.
* Gross points basis, a ledger API, redemption, expiry and reversal:
  `gap-025-customer-engagement-points`.
* Appointment notifications: `gap-025-customer-engagement-appointment-notifications`.
* `customerId` on the held, reviewed and cancelled events (so held and rejected orders are
  notified): `gap-025-order-management-customer-id-on-order-events`.
