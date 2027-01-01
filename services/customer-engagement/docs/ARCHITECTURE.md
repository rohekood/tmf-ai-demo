# Architecture: Customer Engagement Service

## Overview
Customer Engagement is the customer-facing side effects of orders (`docs/ANALYSIS.md` s.2.2; owner
answer D to Q1 on `gap-025-order-to-cash-scope`). One service hosts two ODA components, because
both are driven by the same two Order Management events and neither has another trigger yet:

* **Communication Management** (TMF681): the order-created, -completed, -held, -cancelled and
  -rejected notifications, and the new-bill notification (Billing's `evt.bill.issued`, section 2).
* **Loyalty Management** (TMF658): the points a completed order earns.

This is the **first slice**: notifications go through a **mock channel** that writes a redacted
line to the log, and the points follow one rule (section 4). Northbound: a REST API (read-only but for the operator message resend),
behind a bearer token (section 5.1). Southbound: one RPC query to
Customer Management (`query.customer.get`, section 4.4) to learn whether a customer is B2C or B2B;
the service has no outbox and publishes one event only, the erasure confirmation (section 10). Notifications leave through the
`ports.Channel` port, whose provider contract is `docs/interfaces/external/notification-channel.md`.

```
ex.domain.order  evt.order.management.created   -> q.customer.engagement -> notification "orderCreated"
                 evt.order.management.completed -> q.customer.engagement -> notification "orderCompleted",
                                                                            then points accrued
                 evt.order.management.held      -> q.customer.engagement -> notification "orderHeld"
                 evt.order.management.cancelled -> q.customer.engagement -> unspent points reversed, then "orderCancelled" (result cancelled)
                 evt.order.management.reviewed  -> q.customer.engagement -> "orderRejected" (decision rejected)
                 (dead letters: q.customer.engagement.dlx -> q.customer.engagement.dlq)
ex.domain.billing evt.bill.issued               -> q.customer.engagement.bills -> notification "billIssued"
                 (dead letters: q.customer.engagement.bills.dlx -> q.customer.engagement.bills.dlq)
customer.events  evt.customer.deleted           -> q.customer-engagement.customer.erasure -> the customer's data erased (section 10)
                 (dead letters: q.customer-engagement.customer.erasure.dlx -> q.customer-engagement.customer.erasure.dlq)
```

## 1. Model (`internal/core/domain`)
* **Message** (TMF681 `CommunicationMessage`): `type` (`orderCreated`, `orderCompleted`,
  `orderHeld`, `orderCancelled`, `orderRejected`, `billIssued`),
  `channelType` (`log`, the mock channel; TMF `messageType`), `state` (`initial`, then `completed`
  once the channel took it, or `failed` once it refused the send `MaxSendAttempts` = 3 times; the
  count is `attempts`, not exposed), `subject`, `content`, the receiver (the **opaque customer id**) and the
  order id or, for a bill notification, the bill id (a `characteristic` `orderId` or `billId`: a
  message is about exactly one of them). **No name, e-mail address or phone number is stored or logged**:
  the real channel (follow-up) resolves the contact from Customer Management when it sends.
* **LoyaltyAccount** (TMF658): one per customer, `balance` in points (`unit: point`). Created by the
  customer's first accrual.
* **Accrual**: the audit row of one order: points, the amount they were computed from (gross for a
  B2C customer, net for a B2B one), the customer type that decided it (`customer_type`, NULL on the
  accruals of before it was recorded, which were earned on net) and its currency.
* **Transaction** (TMF658 `loyaltyTransaction`): one entry of the customer's points ledger, with
  signed points: an `accrual` adds; a `reversal`, a `redemption` and an `expiry` take away. The
  balance is always the sum of the customer's transactions. An accrual is also a **lot**: its
  `remaining` points are what is still unspent, which is what a reversal takes back, a redemption
  spends and an expiry forfeits.

## 2. Events consumed (`internal/adapter/handler`, `cmd/server`)
The order queue, `q.customer.engagement` (the bill queue is section 2.1), bound to `ex.domain.order` for the five keys; contract in
`docs/interfaces/order-management.json`. Delivery is at-least-once (the shared consumer retries a
failure three times and then dead-letters the message to `q.customer.engagement.dlq`, nothing
redelivers it: an operator replays it; a permanent failure is dead-lettered at once, without retries).
The consumer handles one message at a time, so a failing event **blocks the events behind it** on the
queue while it is retried (head-of-line blocking): about 25 s for a lookup that times out, which the
Customer Management circuit breaker (section 4.4) cuts to a few seconds once an outage is detected.

**Waiting for a held message row.** Delivering a notification stores, locks, sends and settles the
message in one transaction (the lock is the one the operator's resend takes). When a resend holds
the row, the consumer waits for it, polling every 250 ms up to `DefaultLockWait` (12 s, counted on
the service clock from the first look, so the time each lock query takes counts; only the final
query can run past it, by its own duration), because the holder is sending and settles within the
send bound (10 s), longer than the consumer's three short retries (about 3.5 s). The cost: the
wait keeps the delivery transaction open (idle in transaction, one pooled connection) and the
single consumer blocked, so one message behind a held row occupies it for up to about 12 s per
attempt, four attempts (about 51 s) before it is dead-lettered, and the messages prefetched behind
it wait too (head-of-line blocking). Both are bounded and need an operator resend of the same
message at the same moment, which is rare. Options considered and not taken: locking with
NOWAIT/SKIP and returning the event at once (the consumer's retries are shorter than a send, so
valid events behind a slow resend would be dead-lettered, which is why the wait exists);
checking the row before opening the transaction (racy, the in-transaction lock is still needed,
and it adds a repository operation for a rare case); releasing the connection while waiting
(the store, claim and settle must stay one transaction). The message timeout is shared as
`usecase.ConsumerMessageTimeout` between the consumer wiring and the bound tests.

| Event | Payload read | Effect |
| --- | --- | --- |
| `evt.order.management.created` | `orderId`, `customerId` | one `orderCreated` message, sent through the channel |
| `evt.order.management.completed` | `orderId`, `customerId`, `items` | one `orderCompleted` message, then points accrued (section 4) |
| `evt.order.management.held` | `orderId`, `customerId` | one `orderHeld` message |
| `evt.order.management.cancelled` | `orderId`, `result`, `customerId` | the order's unspent points reversed (section 4.3) when `result` is `cancelled` or `already_cancelled`, then one `orderCancelled` message when `result` is `cancelled`; `not_found` and any other result do nothing |
| `evt.order.management.reviewed` | `orderId`, `decision`, `result`, `customerId` | one `orderRejected` message when `decision` is `rejected` and `result` is `applied` or `already_applied`; an approval (the order resumes and its completion notifies) and a `conflict` send nothing |

**Customer of a held, cancelled or reviewed event.** These three events carry the order's
`customerId` (`docs/interfaces/order-management.json`): Order Management always publishes it, empty when the order has none. The use case
takes the event's own `customerId` when there is one and otherwise the customer of any message
already stored for the order (`communication_messages.customer_id`, the oldest), a fallback that only matters
for an event from an older Order Management (or an empty `customerId`). A **held** order has no
earlier message (a referred checkout publishes `held` instead of `created`), so it is notified from
the event's `customerId` alone; with none, it and its later rejection are logged (Warn, order id
only) and dropped. A failed lookup (database) is an error, so the event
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
a late "your order has been received" for orders that may long be completed. The service accepts the
gap; only orders created after the `customerId` change are notified.

### 2.1 Bill issued (`evt.bill.issued`)
Billing and Invoicing publishes it through its transactional outbox to `ex.domain.billing` once
per bill (`docs/interfaces/billing-invoicing.json`). It has a queue of its own,
`q.customer.engagement.bills` (a consumer is bound to one exchange; the dead-letter chain is
`q.customer.engagement.bills.dlx` -> `.dlq`), and its own consumer on the same connection, so the
supervisor, the probes (`/readyz` reports the consumers of the connection) and the reconnect work as
for the order queue. Handler: `HandleBillIssued`, use case `BillIssued`.

| Event | Payload read | Effect |
| --- | --- | --- |
| `evt.bill.issued` | `billId`, `customerId`, `period`, `currency`, `gross`, `amountDue`, `billDate` | one `billIssued` message per bill, sent through the channel |

* **What the notification carries (decision).** The subject `New bill` and a text with the **bill
  id** (the customer's reference to the bill), the **period**, the **total** (`gross`) and the
  **amount due** with the currency, and the **bill date**: `Your bill <id> for 2026-12 is ready.
  Total 349.78 EUR, amount due 217.80 EUR. Bill date 2026-12-25T10:00:00Z.` The amount due is the
  total less what checkout already collected, so it is `0.00` for a bill that is fully prepaid;
  such a bill is still announced (the customer is told every bill exists). Rejected: a **due date**
  (Billing has no payment terms, so any date would be invented; it joins the text when Billing
  publishes one), and a **link** (no customer-facing bill page exists yet; the bill id is the
  reference and the operator reads it at `GET .../customerBill/{id}` on Billing). The wording is a
  placeholder of the mock channel like the order texts (`domain.NewBillMessage`).
* **Nothing personal anywhere.** The event holds the opaque customer id only; the message stores
  the same; the log lines (`notification sent`, `notification failed ... left for an operator`)
  carry message id, type, customer id and bill id, never the subject or content (the amounts) or
  a contact. The contact is resolved by the real channel adapter at send time.
* **Validation.** Everything the text is built from is checked first (`BillEvent.Validate`: a UUID
  bill id, a customer id of 1-128 characters, `YYYY-MM`, a three-capital-letter currency, two
  non-negative decimals, an RFC 3339 date); an event that fails is dead-lettered at once
  (`rabbitmq.Permanent`) for an operator, because retrying cannot fix it. Unlike an order event, one
  **without a customer is not dropped**: a bill always has one, so its absence is a defect to see
  in the dead-letter queue, not a case to skip.
* **Exactly-once record per bill (at-least-once send).** `communication_messages` now holds messages about an order or about a
  bill (`order_id` is nullable, `bill_id` is new, a `CHECK` makes it exactly one of them, migration
  000006) and has `UNIQUE (bill_id, type)` next to `UNIQUE (order_id, type)`. The insert is
  `ON CONFLICT DO NOTHING` and the stored row is read back: a message already `completed` or
  `failed` is not sent again, so a redelivery (the relay is at-least-once), an operator's replay of a
  dead letter and a second replica send nothing more. Same store-send-mark sequence, the same
  three-attempt ceiling and the same crash window as the order messages (section 3): the record
  is exactly-once, the send is at-least-once and the provider deduplicates by `Message.ID`.
  Tests: `TestBillIssued_SendsOneNotificationPerBillWhateverTheDeliveries`,
  `TestCreateMessage_ConcurrentDuplicatesOfABillInsertOne`, `TestRun_EndToEnd_BillIssuedNotifiesOncePerBill`
  (real broker and database: five deliveries, one message, one send).
* **Rollout.** Bills issued before Billing publishes the event are not announced (no backfill, see
  Billing's `ARCHITECTURE.md` section 8). Billing and this service can be deployed in either order:
  an event published before this queue exists is dropped by the broker (the compose and production
  topology is provisioned from `definitions.json` / tmf-gitops, which must carry
  `ex.domain.billing`, the queue, its dead-letter chain and the binding).

## 3. Idempotency
Every step is keyed by the order (or, for a bill notification, the bill), in the database, so it holds across redeliveries, restarts and
replicas:
* `communication_messages` has `UNIQUE (order_id, type)` and `UNIQUE (bill_id, type)`: the insert is
  `ON CONFLICT DO NOTHING` and the stored row is read back. A message already `completed` is not
  sent again.
* `loyalty_accruals` has `UNIQUE (order_id)`. The accrual insert and the credit of the customer's
  account (`loyalty_accounts`, upsert on `customer_id`, `balance = balance + points`) are **one
  transaction**: a duplicate inserts nothing and credits nothing, and a failure after the insert
  rolls the ledger row back with it.
* **Send** is store, claim, send, mark, in **one transaction** (`gap-025-customer-engagement-resend-followups`):
  the row is inserted `initial` (or read back), claimed with the row lock Resend takes
  (`SELECT ... FOR UPDATE SKIP LOCKED`), the channel is called, the row becomes `completed`, and the
  transaction commits. A row another transaction holds (a resend, or another consumer replica) is
  not sent: deliver first **waits** for the holder, looking again every 250ms for up to
  `DefaultLockWait` (12s: the 10s send bound plus a margin for the holder's commit; below the
  consumer's 30s message timeout), because the consumer's own retries (500ms, 1s, 2s: about 3.5s)
  are shorter than a send and would dead-letter a valid event behind a slow resend. Only a row
  still held after that returns `domain.ErrResendInProgress` (transient, never `Permanent`: the
  consumer retries the event), which then finds the message
  completed or, if the holder rolled back, sends it; so an event and an operator resend of the
  same `initial` message cannot both send it. A failure returns an error, the consumer retries the
  event (three attempts in all, then it is dead-lettered and an operator replays it) and the send is
  repeated: **at-least-once send, exactly-once record**. The remaining window is a send that
  succeeded whose **commit** then fails (or the process dies between the two): the row is still
  `initial`, so the retry sends again; see section 5.1. For the log channel a repeat is one
  more log line; a real channel needs the protection listed in `gap-025-customer-engagement-real-channel`.
  Tests: `TestDeliver_*`, `TestDeliver_ConcurrentDeliveriesAndResendsSendOnce` (real Postgres).
  Tests: `TestDeliver_WaitsForAHolderThatSettlesWithinTheLockWait`,
  `TestDeliver_GivesUpAfterTheLockWaitWithTheTransientError`,
  `TestEvents_AHeldMessageIsRetriedNotDeadLettered`.
  **Connection budget**: a delivery holds one pooled connection for the whole transaction, up to
  the 10s send bound, or up to 12s more while it waits for a holder. The orders and the bills
  consumer run in parallel (one delivery each at a time), next to the outbox relay (one
  connection) and the HTTP requests (a resend holds one for up to 10s). The `pkg/dbpool` default
  `MaxOpenConns` of 10 covers the two consumers and the relay with 7 left for requests; a
  deployment that lowers `DB_MAX_OPEN_CONNS` below 4 (two consumers, relay, one request) can
  stall deliveries and must raise it instead of the send bound.
* **A channel that refuses the send** is counted (`RecordSendFailure`, one statement, only on an
  `initial` row): below `MaxSendAttempts` (3) the error is returned and the event is retried; the
  shared consumer retries a handler three times in process, so one delivery reaches the ceiling:
  the message becomes `failed` and the event is **acknowledged** (an error log with ids only; the
  channel's own cause is not logged here, it may hold a contact). A `failed` message is not sent
  again by an event; re-sending it is an operator action (section 5.1, `POST .../{id}/resend`). Tests: `TestNotify_ABrokenChannelFailsTheMessageAtTheCeiling`,
  `TestRecordSendFailure_CountsAndFailsAtTheCeiling`.
* For a completed order the notification comes **before** the points: the points need a lookup of
  the customer's type that can fail or refuse (section 4.4), and the customer must still be told
  the order is completed. Both steps are idempotent per order, so a retry or a replay repeats neither and
  a retried notification never touches the balance.
* The reversal of an order's points is `UNIQUE (order_id, type)` on the ledger (one reversal per
  order); every change of a customer's points (accrual, reversal, redemption, expiry) first takes
  the customer's `loyalty_accounts` row `FOR UPDATE`, so they are serialized per customer and each
  one reads the lots and the balance exactly. A redemption is `UNIQUE (customer_id, reference)`.

Tests: `TestAccrue_ConcurrentRedeliveriesCreditOnce`, `TestCreateMessage_ConcurrentDuplicatesInsertOne`
(8 racers: one winner), `TestOrderCompleted_AccruesPointsAndNotifiesOncePerOrder`, and
`TestRun_EndToEnd` (real broker and database: duplicated events change nothing).

## 4. The points rule
**One point per whole currency unit of the order's recurring amount, rounded down, on the gross
amount for a B2C customer and on the net amount for a B2B customer** (owner, 2026-12-26). The
amount is the sum over the order's items of the recurring unit price times the quantity.
* The unit price is the `itemPrice` entry of `priceType` `recurring`, else `unitAmount` (docs/interfaces/shopping-cart.json);
  an item with neither adds nothing, an item without `quantity` counts once.
* A one-time fee (install fee) earns nothing: it is not the customer's commitment.
* **Gross for B2C, net for B2B.** The completed event already carries what gross needs: the
  recurring `itemPrice` entry's `taxRate` (a fraction, nullable; Pricing's answer, which Rating
  reads too), so **no Order Management contract change** was made. For a B2C customer an item
  counts `unitPrice x (1 + taxRate)`; a priced item whose VAT rate is unknown (its entry has no
  `taxRate`, or it is priced by `unitAmount` only) is an **invalid event**: the rate comes from the
  catalog tax category and an unknown one is never guessed as 0%, so the order earns nothing, the
  event is dead-lettered (permanent, no retries) with an error log naming the order and the item,
  and the completion notification is still sent; an explicit `taxRate` of 0 is a known rate and
  stays valid; a `taxRate` outside 0..1 is an invalid event too. For a B2B
  customer an item counts its net price and the tax rate is not read. Which type a customer is
  comes from Customer Management (section 4.4). The basis is **not configuration** any more: the
  global `LOYALTY_POINTS_BASIS` of the first version is retired, and a deployment that still sets
  it fails to start rather than earn on a basis nobody chose. A change applies to later orders
  only (an accrual is never recomputed); accruals made before this rule were earned on net.
* No currency conversion: points are currency-agnostic; the amount and the first item's currency
  are kept on the accrual for audit. An order under one currency unit earns 0 points and still
  records its accrual (so it is not re-evaluated).
* Example, an order of 2 x 49.99 recurring at 20% VAT (EUR, plus a 99 one-time fee): a B2C
  customer earns floor(119.976) = **119 points**, a B2B customer floor(99.98) = **99 points**.

### 4.1 Ledger and lots
Every accrual writes a ledger entry (`loyalty_transactions`, type `accrual`, `remaining` = its
points, `expires_at` when an expiry period is configured) in the same transaction as the account
credit. The migration backfilled the accruals of before the ledger as never-expiring lots with
their original ids.

### 4.2 Redemption and expiry
* **Redemption** (`Engagement.Redeem(customer, points, reference, orderAmount)`): the points are a
  discount on an order of `orderAmount` (a decimal string, up to six decimals) in `currency` (an
  ISO 4217 code, three capitals; otherwise `ErrInvalidRequest`). **The discount is rounded down to
  the currency's minor unit** (never up) and written with exactly that many decimals: 2 for most
  (`0.99`), 0 for JPY, KRW, VND and the like (`999`), 3 for KWD, BHD and the like (`0.999`), 4 for CLF and UYW (`0.0012`), from a
  table in `domain.MinorUnits`; the same for `RedemptionLimit.MaxDiscount`. **What a point is
  worth** is `LOYALTY_POINT_VALUE` (a decimal above 0 and up to 1000 with at most six decimals,
  default `0.01`: 1 point = 0.01 in the order's currency; points are currency-agnostic) and **the
  largest share of the order points may pay for** is `LOYALTY_REDEEM_MAX_SHARE` (above 0 and up to
  1 with at most four decimals, default `0.5`), both the owner's (2026-12-26), both validated at
  startup (a bad value stops the start). The cap is `floor(orderAmount x share / point value)`
  points (`Engagement.RedemptionLimit` returns it with its money value, for the checkout to
  display), computed in integers (millionths and basis points, no floats); more is
  `ErrRedemptionTooLarge` and nothing is touched. `Redeem` returns the discount the points are
  worth. It spends points soonest-expiring lot first (never-expiring lots last), skipping lots
  already past `expires_at`. More than the unexpired points left is `ErrInsufficientPoints` and
  **nothing changes** (the whole transaction rolls back), so the balance never goes negative; the
  table also has `CHECK (balance >= 0)` as the last guard. The `reference` makes a redemption
  idempotent per customer: a repeat spends nothing more and is not an error, even when the balance
  would no longer cover it. **Redemption is a use case with no caller in this service**: it is not
  on the REST API (a write needs its own scope and caller design first: section 5.1) and no bus command reaches it. The checkout flow that spends points as a discount, with
  the points reserved in the saga and released on compensation, is the task
  `real-loyalty-checkout-redemption`; it takes the limit and the discount from here. Points
  earned and redeemed are currency-agnostic, so the B2C gross / B2B net rule above is about earning
  only; a redemption is capped on the order amount the checkout passes.
* **Expiry** (`LOYALTY_POINTS_EXPIRY_DAYS`, default `0`: points never expire): an accrual's
  `expires_at` is its date plus that many days, fixed at accrual time. A sweeper started by the
  service (only when the period is above 0, every hour) forfeits the unspent points of each lot
  past its date, one transaction per lot, as one `expiry` entry per order. A lot that was spent,
  reversed or expired meanwhile takes nothing. A lot whose expiry fails (a poison lot) is logged
  (`lotId`), skipped for the rest of the sweep and counted, the sweep goes on with the other lots and
  then fails with the count and the first failure; it gives up after 50 failing lots.

### 4.3 Reversal of a cancelled order
A completed order can be cancelled (TMF622 `cancelProductOrder`, `evt.order.management.cancelled`
with `result` `cancelled`). The service then takes back **what of the order's points is still
unspent**: points the customer already redeemed or that expired are not clawed back, so the
balance cannot go negative (the alternative, a negative balance or a debt, was rejected: the
account is never overdrawn). The reversal is one `reversal` entry per order (zero points when
everything was spent), idempotent under redelivery and under concurrent deliveries. It also runs
for `already_cancelled`, which is harmless (idempotent) and repairs a lost first event. A cancel
of an order that never accrued (cancelled before completion, e.g. the saga-timeout compensation)
finds no lot and does nothing. It needs no new queue or binding: `q.customer.engagement` is
already bound to `evt.order.management.cancelled` in `scripts/rabbitmq/definitions.json` (the
notification), so `TestDefinitionsBindTheEngagementFlow` is unchanged; the reversal runs before the
notification, so a retried notification never reverses twice.

### 4.4 Where the customer type comes from
Customer Management owns the customer and records the `partyType` it was onboarded with
(`Individual` or `Organization`, the party type of Party Management). The completed event carries
only the customer id, and no other event or service says whether a customer is a consumer or a
business, so the service asks: RPC `query.customer.get` on `customer.events` with
`{"customerId"}`, the same pricing-summary query Pricing and Recommendation use, whose reply
Customer Management extended (additively) with `partyType` for this. The binding exists in
`scripts/rabbitmq/definitions.json`; the service declares no queue for it (replies come back on the
RPC client's direct reply-to), so the topology is unchanged. The lookup has a 5 s timeout.
`Individual` is **B2C** (gross), `Organization` is **B2B** (net), compared case-insensitively.

What is not guessed at: a customer that Customer Management does not know (a `NOT_FOUND` reply), a
`partyType` that is neither of the two, and none at all (a customer onboarded without one, or an
older Customer Management whose reply has no `partyType`) earn **nothing** and the event fails with
`ErrUnclassifiedCustomer`, which is **dead-lettered** (`q.customer.engagement.dlq`, no retries: it
would answer the same) with an error log that names the order and customer ids. The completion
notification is sent anyway (it comes first). An operator fixes the customer (or Customer
Management) and replays the dead letter: the accrual is idempotent per order. Treating unknown as
B2C or B2B was rejected: either would silently credit the wrong amount to a customer whose
classification nobody recorded. A failed lookup (no answer, an unreadable or erroneous reply) is
**not** a verdict on the customer: it is a plain error: the consumer retries the event three times (about 25 s with the 5 s RPC
timeouts) and then dead-letters it to `q.customer.engagement.dlq`. Nothing redelivers it; an
operator replays it once Customer Management answers (section 4.5). So a Customer Management outage
longer than the retries sends the completed events that arrive meanwhile to the DLQ (reason
`customer_lookup_failed`), and their points (the completion notification already went out) are
lost until replayed. The dead-letter hook stores each in `dead_lettered_completions`, so the
operator list shows them and replays them one by one, no separate re-drive of the DLQ is needed.

**Circuit breaker** (`internal/adapter/customer`): the consumer handles one message at a time, so
an unanswered query (5 s timeout, three attempts per event) would hold every other event on
`q.customer.engagement` for ~25 s per completed event for as long as the outage lasts. After 3
consecutive failed lookups (no answer, an unreadable or erroneous reply) the client fails fast with
`ErrCircuitOpen` (it wraps `ErrLookup`, so it is the same `customer_lookup_failed` dead letter)
for `BreakerCooldown`, with no request sent; the next query after that is a probe (one at a time,
half-open), whose failure reopens the circuit and whose answer (even `NOT_FOUND`) closes it. The
cool-down is derived from the consumer's retry policy (`pkg/rabbitmq`: 3 retries, backoff 500 ms
doubling, so attempts at 0, 0.5, 1.5 and 3.5 s): the last retry waits 2 s after a fast failure,
and the cool-down is half of that (1 s), so every event's last attempt is a probe and Customer
Management coming back is never masked by an open circuit (a 15 s cool-down would have
dead-lettered every event for up to 15 s after a short outage ended: worse than no breaker). A
unit test pins `BreakerCooldown` below that wait and replays the retry schedule against a recovered
service. During an outage an event then costs about two probes instead of four, and the
operator's replay answers `502` at once while the circuit is open. A query cancelled by its caller
(shutdown) is not counted. The
state is per process (a few seconds of probing per replica after a restart). Rejected: a
shorter RPC timeout alone (a slow but healthy Customer Management would then dead-letter events
it could have answered), and an automatic re-drive of the DLQ (it needs broker credentials and
cannot tell events apart, section 4.5): operators replay by order id, and an alert on
`q.customer.engagement.dlq` depth is owned by `raise-gitops-customer-engagement-dlq-alert` (nothing here exposes it).

### 4.5 Operator replay of a dead-lettered completed event (`gap-025-customer-engagement-unclassified-replay`)

A completed event is dead-lettered for one of three causes an operator can fix, and the operator
sees which: `unclassified_customer` (section 4.4), `unknown_vat` (a B2C item priced without a known
VAT rate, section 4), `customer_lookup_failed` (the Customer Management query failed three times).
Two more are kept so no dead-lettered completion drops out of view: `invalid_event` (the items
cannot be priced at all) and `other` (a database failure, a failed notification).

* **How the replay finds the event: a durable table, not the broker.** The order consumer has a
  dead-letter hook (`rabbitmq.WithDeadLetterHook`, `Events.HandleDeadLetter`) that runs just before the
  message is rejected to `q.customer.engagement.dlq`. For `evt.order.management.completed` it stores the
  event in `dead_lettered_completions` (one row per order: `order_id`, `customer_id`, the `items` the
  accrual needs, `reason`, `detail`, `state`, `dead_lettered_at`, `replays`, `replayed_at`). The
  operator lists and replays from that table by order id. Browsing or re-driving the DLQ itself was
  rejected: it needs broker credentials and the management API in the service, reading a queue is
  destructive or position-dependent (get and requeue), a DLQ holds every event type and bill
  events, and nothing in it can be queried by order or reason. Limit: the hook runs after the
  attempts and cannot change the outcome, so if the service cannot write the row (database down at that
  moment) the event is only in the DLQ; the ids and reason are logged at `error` ("not kept for
  replay") and the event can be re-driven from the DLQ by hand (the replay then finds the row the
  consumer writes again). An event with no valid `orderId`/`customerId` is not kept (nothing to replay
  by id).
* **Replay** (`POST .../completedOrderDeadLetter/{orderId}/replay`, section 5.1): the row is read
  without a lock, and when it is still open and unaccrued the customer's type is read **now** from
  Customer Management (5 s timeout) *before* any transaction, so the row lock (one pooled connection)
  never waits on a remote call. One transaction then takes the row lock (`SELECT ... FOR UPDATE SKIP
  LOCKED`), re-validates (the row is not accrued meanwhile, the order has no accrual, the row still
  names the customer that was looked up; otherwise the lookup is redone under the lock, a rare race
  with an event dead-lettered again), accrues on the type read (B2C gross, B2B net: the same pricing
  the consumer uses), and settles the row. Concurrent replays may each look the customer up (a
  read-only call); only one wins the lock and credits. Replaying again after it accrued is a no-op (`credited:
  false`, no lookup). Concurrent replays credit **once**: the loser of the lock is `409`, one arriving
  after the commit finds it accrued; the accrual's unique key per order is the backstop under the
  lock. A cause that still stands answers `422 replayRefused` (or `502 customerLookupFailed` for a
  failed lookup) with the `reason`; the row stays `dead_lettered`, its `reason`/`detail` refreshed and
  `replays` counted, so the list shows what the last replay found. The completion notification is not
  repeated (it is sent before the points, so it went out at the first attempt).
* **Decide it is B2B instead.** The type is Customer Management's; the operator fixes it there, or for an
  order of unknown VAT decides the customer is an Organization, and replays: B2B earns on the net, which
  needs no VAT rate. Fixing the order's price data upstream is not possible here (the stored items are
  the event's), so an `unknown_vat` order of a customer who is B2C stays refused.
* **Audit and erasure.** The table has the audit trigger, so the operator's token subject is on every
  change. It holds the customer id and the order's items: personal data, covered by erasure
  (`docs/architecture/PERSONAL_DATA.md` 3.5): rows are to be deleted with the customer's other rows
  (`real-gdpr-erasure-customer-engagement-dead-letters`: the erase of section 10 does not delete them
  yet), and a replay of an erased customer's order is `404`: the erase path already refuses a replay
  whose customer was erased (the accrual finds the tombstone), and a completed event of an erased
  customer is not recorded as a dead letter (section 10.3).
* **Does Customer Management re-read a changed `partyType`?** Not decided here: it is Customer
  Management's behaviour, recorded as an open question on the task. The replay needs nothing from it:
  it reads whatever Customer Management answers at replay time.

Rejected sources: the order's `relatedParty` roles (the event does not carry them and Order
Management does not store a customer type); Party Management's `@type` through the customer's
`partyId` (authoritative, but the pricing-summary reply does not carry the `partyId` and a second
hop doubles the dependencies; Customer Management's `partyType` is the copy it keeps from
onboarding, which the BFF's `provision` and `cmd.customer.onboard` set); replicating
`evt.customer.created` (a replica that can be empty for customers created before this service ran,
which the query cannot be).

## 5. REST API (`internal/adapter/handler`)
| Method and path | Meaning |
| --- | --- |
| `GET /tmf-api/communicationManagement/v4/communicationMessage?receiver.id=<customer>` | TMF681 list, newest first; `receiver.id` (1-128 chars) is **required** (400 without), `offset`/`limit` (default 100, max 500), `X-Total-Count` |
| `GET /tmf-api/communicationManagement/v4/communicationMessage/{id}` | one message (404 for an unknown or non-UUID id) |
| `GET /tmf-api/loyaltyManagement/v4/loyaltyAccount?relatedParty.id=<customer>` | TMF658 list: the customer's account, `[]` before the first completed order; `relatedParty.id` is required |
| `GET /tmf-api/loyaltyManagement/v4/loyaltyAccount/{id}` | one account with `balance: {amount, unit: "point"}` |
| `GET /tmf-api/loyaltyManagement/v4/loyaltyTransaction?relatedParty.id=<customer>` | TMF658 ledger of the customer, newest first (`created_at DESC`, then insertion order); `relatedParty.id` is **required**, `offset`/`limit` (default 100, max 500), `X-Total-Count`. Each entry: `transactionType` (`accrual`, `reversal`, `redemption`, `expiry`), signed `points: {amount, unit: "point"}`, `characteristic` (`orderId`, `reference`), `expirationDate` on an accrual that can expire, `date` |
| `GET /tmf-api/loyaltyManagement/v4/loyaltyTransaction/{id}` | one entry (404 for an unknown or non-UUID id) |

There is no unfiltered listing (a customer token may leave the filter out: it then names the token's
customer). Every path needs a token (section 5.1). Errors use the TMF envelope `{code, reason, message, status}`; an
unexpected error is a 500 whose cause is logged, never sent. Probes on the same port: `/healthz`
(liveness, also red when the consumer stopped), `/readyz` and `/health` (database, broker
connection and consumer).

### 5.1 Authentication and authorisation (`gap-025-customer-engagement-api-auth`)
Bearer JWT through `pkg/apiauth` (`docs/architecture/API_AUTH.md`), secure by default:
* **The service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`** (and refuses a
  plain-http issuer with `APP_ENV=production` or in Kubernetes). The refusal comes before the
  database is opened. `handler.NewREST` takes the `Authenticator`, so a handler cannot be built without one.
* **Every path but the three probes needs a valid token**, including an unknown path and a wrong
  method (all `401` with `WWW-Authenticate: Bearer`). One mux serves both: `GET /healthz`,
  `/readyz` and `/health` are the only open entries. With a valid token (any scope), a known path
  called with the wrong method is `405` with `Allow` (`GET, HEAD` or `POST`) and the TMF error body
  `methodNotAllowed`; an unknown path stays `404` (`gap-025-customer-engagement-api-auth-followups`).
* **Scopes.** A plain scope is a customer's own and needs the customer claim; an `:any` scope is an
  operator's (or a calling service's) and reaches every customer:

| Routes | Customer scope | Operator scope |
| --- | --- | --- |
| `communicationMessage`, `communicationMessage/{id}` | `communication:read` | `communication:read:any` |
| `loyaltyAccount`, `loyaltyAccount/{id}`, `loyaltyTransaction`, `loyaltyTransaction/{id}` | `loyalty:read` | `loyalty:read:any` |
| `POST communicationMessage/{id}/resend` | none: operators only | `communication:resend:any` |
| `GET /engagement-api/v1/completedOrderDeadLetter`, `POST .../{orderId}/replay` (section 4.5) | none: operators only | `loyalty:replay:any` |

* **Ownership.** The scope is checked first (`403` with `error="insufficient_scope"`), before the
  query string or the id is read. A customer list reads the token's customer: `receiver.id` /
  `relatedParty.id` may be left out or name that customer; naming another customer is `403` (not an
  empty page), and a present but empty value, or a repeated filter (`receiver.id=a&receiver.id=b`, in
  either order, even the same value twice), is `400`: a customer filters on itself alone. An operator's
  repeated filter uses the first value. The customer claim is canonicalised before it is compared
  with the stored id: any uuid spelling (upper case, braced, without hyphens) becomes the lowercase
  hyphenated form, as does the filter value; an id that is no uuid is compared as it is (only trimmed).
  The same form is **stored**: every customer id the service reads from an event, a redemption or a
  query (`domain.CanonicalCustomerID`, `erasure.CanonicalCustomerID` of the trimmed id) is canonical
  before it is written, and migration `000008_canonical_customer_id` rewrites the rows of before (merging
  `loyalty_accounts` rows that differ only in spelling; a redemption reference under two spellings fails
  the migration for an operator to resolve) and adds a `BEFORE INSERT OR UPDATE OF customer_id`
  trigger `a_canonical_customer_id` (function pinned by `000009` to `pg_catalog`, the schema of `canonical_customer_id`, `pg_temp`; operator notes in section 8.1) on `communication_messages`, `loyalty_accounts`,
  `loyalty_accruals`, `loyalty_transactions` and `dead_lettered_completions`, so no other writer can
  store another spelling (same function as agreement and credit-check 000008). A customer reads a record by id only when its
  customer is the token's: another customer's record, and one without a customer, are `404`,
  identical to an unknown id. An operator names the customer itself (the filter stays required).
  A customer token that carries no customer claim owns nothing (`403`).
* **Operator resend** (`gap-025-customer-engagement-resend`): `POST .../communicationMessage/{id}/resend`
  (no body) puts a `failed` or `initial` message through the channel once more. Only
  `communication:resend:any` allows it (`403` otherwise, before the id is read; no customer scope, a
  customer cannot resend anything; grant it to named operators, never to a customer-facing or service
  credential). The use case locks the message row (`SELECT ... FOR UPDATE SKIP LOCKED`) for the whole
  step, lock, send, settle, in one transaction, so concurrent resends send **once**: a loser that
  finds the row held answers `409` (it sends nothing), one that arrives after the commit finds the
  message completed. Answers: `200` with the message (`completed`) after a send, and `200` with the
  message unchanged for one already `completed` (a repeat is a no-op, not an error, so a retried
  click is harmless); `404` for an unknown id; `409` while another resend holds it; `502
  sendFailed` when the channel refuses it, the message is then `failed` with `attempts` = 1 (reset,
  then the one refusal; the channel's cause is not logged, it may hold a contact). A success resets
  `attempts` to 0. The operator's token subject is the audit user of the change and is logged
  (`message resend requested by an operator`). Erasure (section 10)
  deletes an erased customer's messages (`docs/architecture/PERSONAL_DATA.md` 3.5), so a resend of
  one is `404` and nothing is sent. The event path takes the same row lock (section 3, Send), so a
  resend and an event consumer never send one message at once (the loser of a resend is `409`, the
  event is retried). **Send deadline:** `Channel.Send` runs inside the open row-lock transaction
  (one pooled connection held per resend or delivery), so both paths call it under a context
  deadline, `usecase.DefaultSendTimeout` (10s, `WithSendTimeout`), kept below the database's
  statement and idle-in-transaction timeouts and the consumer's 30s message timeout; a provider
  that hangs becomes a refused send (counted; `502` on a resend), never a stuck lock. A real
  channel must honour the context it is given, and any database timeout configured for the
  service must stay above this bound. **At-least-once, commit after send:** a send that succeeds
  but whose commit then fails (connection lost, process killed) leaves the message `initial` or
  `failed`, so the next event retry or operator resend sends it again. This holds for Resend as
  for the event path, so the real channel's protection must cover both: **the provider (or the
  channel adapter) deduplicates by `Message.ID`**, which is stable across every retry and resend
  of a message, or a claimed `sending` state is committed before the send; a `Resend` of a
  message whose earlier send may have reached the provider is then a no-op for the customer.
  The gateway/BFF route and operator UI are not part of this task (section 9). Tests: `TestResend_*` (usecase, handler), `TestChannelSend_IsBoundedByADeadline`, `TestResend_ConcurrentResendsSendOnce`,
  `TestLockMessageForResend_*`.
* **Operator replay of dead-lettered completions** (section 4.5): `GET /engagement-api/v1/completedOrderDeadLetter`
  (`?state=dead_lettered|accrued`, `?reason=`, `offset`, `limit`, `X-Total-Count`; newest first; each
  entry has `orderId`, `customerId`, `reason`, `detail`, `state`, `deadLetteredAt`, `replays`,
  `replayedAt`, never the items) and `POST .../{orderId}/replay` (no body). Only `loyalty:replay:any`
  allows either (`403` otherwise, before the id is read; no customer scope; the list shows customer
  ids, so it is not under `loyalty:read:any`; grant it to named operators only). Answers: `200` with the
  dead letter, `credited` and `points` (`credited: false` for an order that accrued already); `404` for an
  order with no dead letter; `409` while another replay holds it; `422` with `{code: replayRefused,
  reason, message}` for a customer still unclassified, an unknown VAT rate or an unpriceable order;
  `502 customerLookupFailed` when the lookup fails again. The token subject is the audit user and is
  logged (`completed order replay requested by an operator`). The path is not a TMF resource; a gateway or BFF route
  for the operator UI is a follow-up. Tests: `TestReplay_*`, `TestDeadLetters_*`, `TestHandleDeadLetter_*`,
  `TestReplay_ConcurrentReplaysCreditOnce`, `TestRun_OperatorReplaysDeadLetteredCompletedOrders`.
* **No audit user for reads.** The read routes write nothing; what the service writes on events is
  caused by broker events, which carry no token, and `X-User-ID` is not read.
* **No internal caller today.** Nothing in the repository (BFF, pocv, other services, e2e tests,
  scripts, compose) calls this API; `gap-025-customer-engagement-bff-ui` will have the BFF read the
  signed-in customer's own messages and balance with a client-credentials token of
  `communication:read:any` and `loyalty:read:any` after its own check of the session's customer
  (the way it reads orders and products), or forward the customer's token. Until then a human
  operator or a script mints a token.

## 6. Persistence (`internal/adapter/repository`)
PostgreSQL (`tmf_customer_engagement_db`), migrations embedded in the binary, GORM, all five tables
audited (`audit_trigger`; the acting user is set per transaction by `TransactionManager.Run`, the
system user `system.customer-engagement` when the event carries none; writes take `WriteTx`, so a
write outside a transaction is refused, pinned by a source scan and a runtime test).

Rollback of migration 000006 (bill messages) is lossy: its down file deletes every bill
notification row (`bill_id IS NOT NULL`), because they have no `order_id` and cannot satisfy the
restored `NOT NULL`. The send history of bill messages is lost, and a bill whose event is replayed
afterwards is notified again. Take a backup before rolling back past 000006.

## 7. PII and logging
The service holds the opaque customer id and the order id (or bill id), nothing else about a person.
The mock channel logs `{channel, messageId, type, customerId, orderId or billId}`: not the subject,
not the content (the bill amounts are in the content).
HTTP request logs carry method, path, status and correlation id, **never the query string**
(it names the customer). `TestLog_SendWritesARedactedSummary`, `TestLog_SendNamesTheBillOfABillNotificationAndLogsNoText` and
`TestMiddleware_EchoesTheCorrelationIdAndNeverLogsTheQuery` pin both.

## 8. Operations
Environment: `DB_URL`, `RABBITMQ_URL`, `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (required; section 5.1), `HTTP_PORT` (default 8080), the `DB_*` pool
settings of `pkg/dbpool`, `LOYALTY_POINTS_EXPIRY_DAYS` (0-3650, default 0: never),
`LOYALTY_POINT_VALUE` (default 0.01) and `LOYALTY_REDEEM_MAX_SHARE` (default 0.5); a bad value stops
the start, and so does the retired `LOYALTY_POINTS_BASIS`. `CUSTOMER_ENGAGEMENT_ERASURE_QUEUE` turns the GDPR
erasure consumer on (default off, section 10.1), with `ERASURE_REF_KEY` and `APP_ENV` (the
kit's key rules, `docs/PRODUCTION_SECRETS.md`). The service needs Customer Management
answering `query.customer.get` on `customer.events` to accrue points (section 4.4). Compose: service `customer-engagement`, port
`${CUSTOMER_ENGAGEMENT_PORT:-8094}`, database from `scripts/db-init.sql`. The broker topology is in
`scripts/rabbitmq/definitions.json` (queue, dead-letter exchange and queue, six bindings; pinned
by `TestDefinitionsBindTheEngagementFlow`; and the bill queue `q.customer.engagement.bills` with its
dead-letter chain, bound to `ex.domain.billing` for `evt.bill.issued`, pinned by
`TestDefinitionsBindTheBillQueueToBillingsExchange`); the tmf-gitops mirror is recorded in
`gap-025-customer-engagement-chart` (its binding list predates the held, cancelled and reviewed
bindings: run `scripts/check-rabbitmq-gitops-sync.sh` when the gitops items exist).

### 8.1 Migration 000008 (canonical customer ids): operator notes
Migration `000008_canonical_customer_id` rewrites customer ids in five tables, in one transaction.

* **Failing path: a redemption reference under two spellings of one customer.** The migration raises
  `canonical_customer_id: N redemption reference(s) of loyalty_transactions exist under two spellings`
  and applies nothing, so the pod does not start. The rows are rolled back, but golang-migrate has
  already marked `schema_migrations` **dirty at version 8**, and a dirty database is never retried: every
  later start fails at once with `Dirty database version 8. Fix and force version.`, whatever was done to
  the rows, until a person resets it (step 5). The runbook has six steps, in this order. The SQL of steps 4
  and 5 is pinned by `TestRunbook81_*` in `internal/adapter/repository/runbook_8_1_test.go`, which reads the
  two `sql` blocks from this file (found by content, the one containing `:end_cmd;` and the one
  containing `schema_migrations`, each exactly once, so other `sql` blocks may be added to the section)
  and runs them, so the runbook cannot drift from the schema.

  1. **Find the rows** (the migration has not run, so look at the raw ids):
     `SELECT canonical_customer_id(customer_id) AS customer, reference, count(*), array_agg(id), array_agg(customer_id), array_agg(points), array_agg(created_at) FROM loyalty_transactions WHERE reference IS NOT NULL GROUP BY 1, 2 HAVING count(*) > 1;`
     `canonical_customer_id` exists only once 000008 has been applied or tried. If the migration failed
     and rolled back it does not exist: create it in the session with the `CREATE OR REPLACE FUNCTION
     canonical_customer_id ... $fn$;` statement copied unchanged from
     `internal/adapter/repository/migrations/000008_canonical_customer_id.up.sql`, not with a lookalike (the
     same definition is then replaced by the migration). **Connect as the role that owns the schema and
     runs the migrations (the migration role), not as a separate operator role, and end the session with
     `DROP FUNCTION canonical_customer_id(text);` before the pod restarts.** A function created by
     another role is owned by it, and 000008 (`CREATE OR REPLACE` of the same function) then fails with
     `must be owner of function canonical_customer_id (42501)` and the pod does not start. If the wrong
     role was used, run the `DROP` as that role or as a superuser and then do step 5 (the `DROP` alone
     does not clear the dirty mark); the migration creates the function again. Do not use
     `lower(btrim(customer_id))` to decide anything: it is only a first look and misses the `urn:uuid:`,
     braced and 32-hex spellings, so it hides duplicates the migration will find.

  2. **Decide per group which row is the real redemption** (check the order or checkout that carries the
     reference). Take a backup first (`BACKUP_RESTORE.md`), and keep the script in the change record.

  3. **Work out what to give back.** The direction: a redemption is stored with negative points
     (`loyalty_transactions_sign` in migration 000004: only an accrual is >= 0), and the balance must equal
     the sum of the customer's ledger. Removing a redemption of -5 therefore raises the ledger sum by 5,
     and the balance must go up by 5 (points are given back, never subtracted). Do not adjust the balance
     by hand: recompute it from the ledger inside the same transaction.

     The points the removed redemption spent came off the `remaining` of one or more accrual lots, and the
     row does not say which. `Redeem` (`engagement_repo.go`) takes the customer's accrual lots with
     `remaining > 0` that had not expired at the redemption's `created_at`, in the order
     `expires_at NULLS LAST, created_at, seq` (soonest-expiring first), and takes `min(need, remaining)`
     from each until the need is met. So a redemption of 5 over lots A (3 left) and B (10 left) took 3
     from A and 2 from B, and giving 5 back to one lot would be wrong (A cannot exceed its `points`, and
     B would be 3 too high). Give the points back **per lot**: list the lots in that order with
     `SELECT id, points, remaining, expires_at, created_at, seq FROM loyalty_transactions WHERE type = 'accrual' AND canonical_customer_id(customer_id) = canonical_customer_id('<customer>') AND created_at <= '<created_at of the removed redemption>' AND (expires_at IS NULL OR expires_at > '<created_at of the removed redemption>') ORDER BY expires_at NULLS LAST, created_at, seq;`
     and replay the customer's redemptions in `created_at` order over it (each took the soonest lots first;
     every lot it touched except the last was emptied). A lot that had already expired at the redemption
     was not touched by it and gets nothing.

     **A lot that has expired since the redemption** still gets its share back (it was spent from that
     lot), in two cases that differ. If the expiry job has not swept it yet (no `expiry` row for its
     order), the share goes back and the job forfeits the whole remaining of the lot on its next run (one
     `expiry` row, a lower balance), so the balance is briefly higher, by design. If the job **has**
     already forfeited the lot (an `expiry` row exists for its order), giving points back to it would leave
     `remaining > 0` on a lot past `expires_at`, and the job could never forfeit them: `Expire` inserts a
     second `expiry` row for the same order, which violates `loyalty_transactions_order_type_key`
     (pinned by `TestExpire_AForfeitedLotCannotBeForfeitedTwice`), `ExpirePoints` logs that failure,
     skips the lot for the rest of the sweep (at most 50 such lots per sweep), forfeits the others and
     returns an error naming how many lots failed, so the `loyalty points expiry sweep failed` log line
     (`lotId` of each failure is logged just before it) is the alert; the next hourly sweep tries the lot
     again. The script therefore **refuses** a pair whose lot already has an `expiry`
     row (its row count check fails and nothing commits). That share is not given back: the points had
     expired (TMF658 gives loyalty points a validity period), and handling it is a change of its own to
     agree with the owner, not something to force through this script.

     The script takes the result as a list of (lot, points) pairs and refuses to run when it does not add
     up. It checks only that the points of the pairs sum to the removed redemption, that each pair fits
     its lot (an accrual of this customer whose `remaining` plus the points stays within its `points`) and
     that the lot has no `expiry` row. It does **not** check that these are the lots `Redeem` actually
     used: pairs that sum right and fit but name the wrong lots pass. The per-lot split rests entirely on
     the operator's replay of the candidate-lot query above, so have the replay reviewed with the change
     record.

  4. **Run the fix script** in a reviewed, reversible script run by a person, never by the app: it deletes
     the other redemption row and gives the points back. If the customer has two account rows (two
     spellings), the earliest receives the sum and the others 0, because the migration then sums the rows.
     Edit the `give_back` values first: **the two lot ids and their points in the script are placeholders
     and must be replaced** with the result of step 3 (the script aborts otherwise: the lots do not
     exist). Run it with psql, e.g. `psql -v ON_ERROR_STOP=1 -v dup_id=<id of the row to remove> -v
     cust=<customer id> -v end_cmd=ROLLBACK -f fix.sql` to rehearse once, and again with `-v
     end_cmd=COMMIT` for the real run; the script ends with `:end_cmd;`, so it never commits unless told to,
     and without `-v end_cmd=...` psql sends a syntax error and nothing commits. Every step checks its row
     count, and the script aborts (and the transaction cannot commit) when a guarded statement changed
     fewer rows than expected, when the pairs do not add up to the removed points, or when the final check
     fails: `ON_ERROR_STOP` makes psql stop at the first error, and a transaction left open by it is
     rolled back when the session ends.

     The test seeds the example (accrual lots +20 and +10; a redemption -5 under each of two spellings
     with one reference, the first of them over lot 1 only and the removed one over both lots, 3 and 2;
     two account rows, 15 and 5), runs the script with `ROLLBACK` and then `COMMIT`, and checks that the
     balance and the ledger are 25, that the lots hold 25, and that 000008 then merges the accounts into
     one of 25. It also pins a pair list that does not add up, a lot past its `remaining` room, a lot
     of another customer, a forfeited lot, a pair of 0 or negative points (`CHECK (pts > 0)`), the same
     lot listed twice (`PRIMARY KEY` on `lot_id`) and a listed row that is not an accrual
     (`l.type = 'accrual'`, with the table's own constraints dropped in the test) (each aborts, nothing changed), a customer with no account row,
     a `sum(remaining)` that a side effect moved, a balance that is not the ledger sum, and an unset `end_cmd`.

     ```sql
     -- fix.sql: psql -v ON_ERROR_STOP=1 -v cust=<customer id> -v dup_id=<id of the redemption to remove>
     --                -v end_cmd=ROLLBACK|COMMIT -f fix.sql
     BEGIN;
     SET LOCAL lock_timeout = '5s';

     -- 0. The customer, and what sum(remaining) must be at the end: now, plus the removed points.
     CREATE TEMP TABLE fix_cust ON COMMIT DROP AS SELECT canonical_customer_id(:'cust') AS id;
     CREATE TEMP TABLE fix_before ON COMMIT DROP AS
       SELECT COALESCE(sum(remaining), 0) AS remaining FROM loyalty_transactions, fix_cust
       WHERE type = 'accrual' AND canonical_customer_id(customer_id) = fix_cust.id;

     -- 1. The redemption row to remove. Exactly one row, or the script aborts.
     CREATE TEMP TABLE fix_removed ON COMMIT DROP AS
       WITH d AS (DELETE FROM loyalty_transactions WHERE id = :'dup_id' AND type = 'redemption' AND points < 0
                  AND canonical_customer_id(customer_id) = (SELECT id FROM fix_cust) RETURNING id, points)
       SELECT * FROM d;
     DO $check$ BEGIN
       IF (SELECT count(*) FROM fix_removed) <> 1 THEN
         RAISE EXCEPTION 'expected to remove exactly 1 redemption, removed %', (SELECT count(*) FROM fix_removed);
       END IF;
     END $check$;

     -- 2. The lots it spent and how much of the redemption each took. EDIT THIS LIST: the two lot ids
     --    below are placeholders and must be replaced (the example is a redemption of 5 over two lots).
     --    The pairs must add up to the removed points.
     CREATE TEMP TABLE give_back (lot_id uuid PRIMARY KEY, pts bigint NOT NULL CHECK (pts > 0)) ON COMMIT DROP;
     INSERT INTO give_back VALUES ('11111111-1111-1111-1111-111111111111', 3), ('22222222-2222-2222-2222-222222222222', 2);
     CREATE TEMP TABLE fix_lots ON COMMIT DROP AS
       WITH u AS (UPDATE loyalty_transactions l SET remaining = l.remaining + g.pts
                  FROM give_back g, fix_cust
                  WHERE l.id = g.lot_id AND l.type = 'accrual' AND canonical_customer_id(l.customer_id) = fix_cust.id
                    AND l.remaining + g.pts <= l.points
                    AND NOT EXISTS (SELECT 1 FROM loyalty_transactions x WHERE x.type = 'expiry' AND x.order_id = l.order_id)
                  RETURNING l.id, g.pts)
       SELECT * FROM u;
     DO $check$ BEGIN
       IF (SELECT count(*) FROM fix_lots) <> (SELECT count(*) FROM give_back) THEN
         RAISE EXCEPTION 'gave back to % lot(s), expected %: a lot is missing, belongs to another customer, would exceed its points, or was already forfeited by an expiry row',
           (SELECT count(*) FROM fix_lots), (SELECT count(*) FROM give_back);
       END IF;
       IF (SELECT sum(pts) FROM fix_lots) <> -(SELECT points FROM fix_removed) THEN
         RAISE EXCEPTION 'the lots got % points back, the removed redemption was %',
           (SELECT sum(pts) FROM fix_lots), -(SELECT points FROM fix_removed);
       END IF;
     END $check$;

     -- 3. Recompute the balance from the ledger; never adjust it by hand. If the customer has two account
     --    rows (two spellings) the earliest gets the whole sum and the others 0, so that the merge of 000008
     --    (which sums them) ends at the ledger sum, not at twice of it. At least one account row must change.
     CREATE TEMP TABLE fix_accounts ON COMMIT DROP AS
       WITH total AS (SELECT COALESCE(sum(points), 0) AS points FROM loyalty_transactions, fix_cust WHERE canonical_customer_id(customer_id) = fix_cust.id),
            keep AS (SELECT a.id FROM loyalty_accounts a, fix_cust WHERE canonical_customer_id(a.customer_id) = fix_cust.id ORDER BY a.created_at, a.id LIMIT 1),
            u AS (UPDATE loyalty_accounts a
                  SET balance = CASE WHEN a.id = (SELECT id FROM keep) THEN (SELECT points FROM total) ELSE 0 END, updated_at = now()
                  FROM fix_cust WHERE canonical_customer_id(a.customer_id) = fix_cust.id RETURNING a.id)
       SELECT * FROM u;
     DO $check$ BEGIN
       IF (SELECT count(*) FROM fix_accounts) < 1 THEN
         RAISE EXCEPTION 'the customer has no loyalty account row to update';
       END IF;
     END $check$;

     -- 4. Verify before committing; a failure raises and the transaction cannot commit: balance = ledger sum
     --    and sum(remaining) = what it was plus the removed points. (Also run the group query above: empty.)
     DO $check$
     DECLARE bal bigint; led bigint; rem bigint; want bigint;
     BEGIN
       SELECT COALESCE(sum(balance), 0) INTO bal FROM loyalty_accounts, fix_cust WHERE canonical_customer_id(customer_id) = fix_cust.id;
       SELECT COALESCE(sum(points), 0) INTO led FROM loyalty_transactions, fix_cust WHERE canonical_customer_id(customer_id) = fix_cust.id;
       SELECT COALESCE(sum(remaining), 0) INTO rem FROM loyalty_transactions, fix_cust WHERE type = 'accrual' AND canonical_customer_id(customer_id) = fix_cust.id;
       SELECT fix_before.remaining - fix_removed.points INTO want FROM fix_before, fix_removed;
       IF bal <> led THEN RAISE EXCEPTION 'balance % <> ledger sum %', bal, led; END IF;
       IF rem <> want THEN RAISE EXCEPTION 'sum(remaining) % <> expected %', rem, want; END IF;
       RAISE NOTICE 'ok: balance = ledger = %, sum(remaining) = %', bal, rem;
     END $check$;

     -- 5. End the transaction as the caller chose: -v end_cmd=ROLLBACK for the rehearsal, -v end_cmd=COMMIT for
     --    the real run. Unset, psql sends the text ":end_cmd;", which is a syntax error, so nothing commits.
     :end_cmd;
     ```

  5. **Recovery step (required before the restart).** This service runs its migrations in the process at
     startup (`repository.Migrate`, golang-migrate `Up`), and the image has no `migrate` CLI, so clear the
     dirty mark with SQL, as the migration role, once the rows are fixed and `canonical_customer_id` is
     dropped or owned by the migration role. 000008 failed as a whole and rolled back, so the schema is at
     version 7. `SELECT version, dirty FROM schema_migrations;` must show `8 | t`; then run the block
     below, which rewinds the row to `7 | f` only when it is exactly `8 | t` and otherwise raises
     (nothing changes). Run on any other state (already `9 | f`, or a different version) it would rewind
     the version and 000008 would rerun or a later migration be skipped, which is why the `WHERE` matters.
     psql prints `DO` on success; a raise means the row was not `8 | t`: stop and look at it. The CLI
     equivalent is `migrate -path <dir> -database <dsn> force 7`. Do this only for a 000008 that failed and
     rolled back, never to get past a migration that is half applied.

     ```sql
     DO $recover$
     DECLARE n bigint;
     BEGIN
       UPDATE schema_migrations SET version = 7, dirty = false WHERE version = 8 AND dirty;
       GET DIAGNOSTICS n = ROW_COUNT;
       IF n <> 1 THEN
         RAISE EXCEPTION 'schema_migrations is not exactly version 8 dirty (% row(s) rewound); not changed', n;
       END IF;
     END $recover$;
     ```

  6. **Restart the pod.** It applies 000008 and 000009 and leaves `9 | f`. The test runs steps 1 to 6 for
     the role case (a migration role and a separate operator role that created the function): the first
     start fails with `must be owner of function canonical_customer_id (42501)`, `schema_migrations` shows
     `8 | t`, a second start without the recovery fails with `Dirty database version 8. Fix and force
     version.`, the recovery block refuses a database that is not at `8 | t`, and after the `DROP` and the
     block the next start reaches `9 | f` and a further start changes nothing.
* **The account merge is not audited.** `loyalty_accounts` rows that differ only in spelling are
  deleted and re-inserted as one with the audit trigger disabled, so `audit.logged_actions` has no row
  stating the merge itself (and none is written: an audit row per merged account would only copy the old
  ids again). The history of the surviving account id, and of each merged-away id, is kept, rewritten
  to the canonical customer id. To reconstruct a merge, look for audit rows of the same canonical customer
  with different `row_id`s; the earliest created account is the survivor, the balance is the sum.
* **Maintenance window and lock order.** The migration takes `SHARE ROW EXCLUSIVE` locks, held to the
  end of the transaction, on `communication_messages`, `loyalty_accounts`, `loyalty_accruals`,
  `loyalty_transactions` and `dead_lettered_completions`, in that order (disable the audit trigger, again
  when re-enabling it, then creating the safety-net triggers), with `lock_timeout = 5s`. The accrual
  transaction of the app touches `loyalty_accounts`, `loyalty_accruals` and `loyalty_transactions` in
  its own order, so a lock wait during a rolling deploy fails the migration (not a deadlock that
  never ends); like any failed 000008 it leaves `schema_migrations` dirty at version 8, so a restart does
  **not** retry it: do the recovery step of the failing-path notes above first. Before applying: stop the consumers of the order
  and bill events (scale the service to zero, or pause the queues `q.customer.engagement*`), apply in the
  agreed window, and afterwards check that the new pod started (`schema_migrations.version >= 8`, not
  dirty) and that the queues drain. If the pod keeps restarting with a lock timeout, find the holder
  (`pg_stat_activity`, `pg_locks`) before starting again.

## 9. Known limitations
* No chart (`gap-025-customer-engagement-chart`); the chart must set `AUTH_ISSUER_URL` and
  `AUTH_AUDIENCE` (the service does not start without them) and restrict traffic to the API.
* BFF and self-service view: `gap-025-customer-engagement-bff-ui`.
* A real channel and its at-most-once send protection: `gap-025-customer-engagement-real-channel`;
  the gateway/BFF route and operator UI for the resend are `gap-025-customer-engagement-resend-operator-ui`
  (the service route exists, section 5.1; `gap-025-customer-engagement-bff-ui` covers only the customer's reads).
* Redemption has no caller yet: the checkout flow is `real-loyalty-checkout-redemption` (on the
  board). That flow spends points as a discount with the point value and maximum share above; the
  B2C gross / B2B net rule is about what is earned, not what is spent.
* The B2C/B2B type is Customer Management's `partyType` copy; a customer whose party type changes
  in Party Management is not re-typed there (party type does not change in practice). A customer
  of unknown type is dead-lettered and needs an operator's replay (section 4.5); there is no automatic
  replay of the dead-letter queue, and the other dead letters (bills, other events) are only in it.
* The accruals made before the B2C/B2B rule were earned on net (their `customer_type` is NULL)
  and are not recomputed.
* Rating's charges and the payment of a cancelled order are not reversed here
  (`gap-025-product-order-cancel-followups`).
* Appointment notifications: `gap-025-customer-engagement-appointment-notifications`.

## 10. GDPR erasure (`real-gdpr-erasure-customer-engagement`)
Contract: `docs/architecture/PERSONAL_DATA.md` section 4; the inventory of this service is its 3.5;
event shapes `docs/interfaces/customer-erasure.json`. The service consumes `evt.customer.deleted` and
erases the customer's data with the shared kit `pkg/erasure`.

### 10.1 The consumer
`evt.customer.deleted` on `customer.events` is consumed from the service's own durable queue
`q.customer-engagement.customer.erasure` (its dead-letter exchange `.dlx` and queue `.dlq` and the
binding are in `scripts/rabbitmq/definitions.json`, pinned by `TestDefinitionsBindTheErasureQueue`). A
queue per service, so one service's failure never blocks another's erasure. `erasure.Handler` parses
the body: a body that is not `{"id": <string of 1-255 characters>}` is `rabbitmq.Permanent`
(dead-lettered without retries), a database failure is retried, and the message is acknowledged
only after the commit.

**The consumer is off by default.** It starts only while `CUSTOMER_ENGAGEMENT_ERASURE_QUEUE` names the
queue (the chart's `env.erasure.queue`; compose sets it). Apps declare their queues passively
(`RABBITMQ_PASSIVE_DECLARE=true`) and Flux rolls a new image out by itself, so a consumer for a queue
the broker does not have yet would stop the pod's other consumers too. With the variable unset the
service logs a warning and behaves as before. With it set the service loads the erasure keys
(`ERASURE_REF_KEY`, the same value in every service) and does not start without them unless
`APP_ENV` is `dev`, `development`, `test` or `local` (the public development key and a warning).
Enabling it in a cluster waits for the tmf-gitops items (`raise-gitops-customer-engagement-erasure-items`).

### 10.2 The erase (`repository.Eraser`, `usecase.EraseCustomer`)
One local transaction, as the system user `system.customer-engagement` (never the user of the event:
a self-service deletion carries the customer's own id), under the customer's advisory lock:

| Step | Effect |
|---|---|
| delete `loyalty_transactions`, `loyalty_accruals`, `loyalty_accounts`, `communication_messages` of the customer | D2 data with no legal duty: deleted, the unspent points are forfeited (PERSONAL_DATA.md 4.6) |
| `audit.redact_subject(customer, tombstone)` | the audit copies are redacted in place, after the data change (4.8). The actor pseudonymisation is on (migration `000011`, `PseudonymiseActor: true`, owner decision 2026-12-29): an audit `user_name` equal to the customer's id (their own self-service writes; `audituser.FromContext` records a uuid actor canonical) becomes the tombstone id |
| insert into `erased_customers` | the tombstone ledger (4.5): `customer_ref` is the HMAC of the canonical id, never the id |

The customer id is canonicalised (`domain.CanonicalCustomerID`) first, so an id in any spelling of a
uuid finds the rows migration `000008` and the trigger store in canonical form. A second delivery
deletes nothing and succeeds; an unknown customer is `nothing_found`.

**No outbox rows to scrub.** The service has no outbox (PERSONAL_DATA.md 3.5), so the scrub of 4.9 has
nothing to do. The confirmation `evt.privacy.customer.erased` (`privacy.events`) is published
**after the commit, and again on every redelivery** (4.10: the service has no outbox), with
`erasure.ConfirmationPublisher`, which strips the identity from the context. A failed publish returns the
error, so the message is redelivered and the idempotent erase confirms again. The counts are the rows
deleted per table and the audit rows redacted; the outcome is `erased` when data was deleted, otherwise
`nothing_found`.

`dead_lettered_completions` (3.5) is not deleted by this erase: it is the follow-up
`real-gdpr-erasure-customer-engagement-dead-letters` (which also owns the broker's
`q.customer.engagement.dlq`). Enabling the consumer in a cluster is gated on that task
(`raise-gitops-customer-engagement-erasure-items`).

### 10.3 Late writes (the tombstone ledger check)
A completed or created event can arrive after the erase (a redelivery, a dead-letter re-drive, the
checkout still running). With the consumer on, every write that could recreate the customer's data takes
the customer's advisory lock and reads the ledger inside its own transaction (`Repo.guardWrite`):
`CreateMessage`, `Accrue` and `SaveDeadLetter` return `domain.ErrCustomerErased`. The use case
(`droppedWhenErased`) turns it into a dropped event: nothing is stored or sent, the event is acknowledged
and the log line names the order or bill, never the customer. The advisory lock serialises the write with the erase, so a
write either commits first (and the erase removes it) or sees the ledger: `TestErase_RacesWithWritesWithoutLeavingTheCustomer`. An
order-completed event whose notification finds the customer erased is dropped before the customer lookup
(an erased customer is unknown to Customer Management, which would dead-letter the event and keep its
body). A replay of a dead letter whose customer was erased meanwhile answers `404`. `Reverse`, `Redeem`
and `Expire` write only on top of an existing account or lot, which the erase deleted, so they cannot
recreate data. The read APIs need no check: the rows are gone.

### 10.4 Migrations
`000010_erased_customers` (the ledger) and `000011_audit_redact` (the function, rendered from the kit
with the whitelist of each table: a redacted audit row keeps ids, state, points, amounts and times, never
the subject, the content, the redemption reference, the items or the detail of a dead letter;
`TestAuditWhitelistCoversTheNonPersonalColumns` fails when a column is added without a decision).
Both start with `SET LOCAL lock_timeout = '5s'` (MIGRATIONS.md s.3). The down of 000010 is lossy (marked
`-- LOSSY:`): it drops the ledger. The older image still works after the up (the tables and functions are
new and unused by it).
