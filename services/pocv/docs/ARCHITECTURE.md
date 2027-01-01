# Architecture: Product Order Capture & Validation (POCV)

## Overview
The POCV Service is a **Stateful Orchestrator** implementing the **Saga Pattern**. It manages the distributed transaction of "Checkout" across asynchronous microservices. It is built to be resilient, idempotent, and auditable.

## 1. Core Principles

### 1.1 Saga Pattern (Orchestration)
We use **Orchestration** (Central Controller) rather than Choreography (Peer-to-Peer) for the Order process.
*   **Why?**: The Checkout flow is complex with strict ordering requirements (Inventory -> Payment -> Order). Centralized logic is easier to monitor, debug, and manage timeouts/compensations.

### 1.2 State Persistence & Durability
*   **Requirement**: Every state transition must be persisted to the database **before** emitting the next command.
*   **Pattern**: **Transactional Outbox**. Update Saga State + Insert Command into Outbox in one transaction.

### 1.3 Idempotency
*   **Inbound**: The `cartId` acts as the idempotency key. Only one active (non-terminal) Saga is allowed per Cart; a repeat checkout while one runs records its `sagaId` as an alias (`saga_aliases`) of the running saga, and once the saga is `COMPLETED`/`FAILED` a new checkout starts a new saga (see docs/design/04 s.3.0).
*   **Saga id**: The BFF issues the `sagaId` in the `cmd.order.checkout.submit` payload and POCV validates it as a UUID and adopts it as the saga primary key (generating one only if absent). `query.pocv.saga.get` looks the saga up by the same `sagaId` key.
*   **Outbound**: Commands sent to Inventory/Billing include the `sagaId`. Downstream services must use this to deduplicate processing.

## 2. Communication Pattern

### 2.1 Message Topology

#### Ingress (Triggers & Feedbacks)
| Topic / Subject | Payload Schema | Source | Description |
| :--- | :--- | :--- | :--- |
| `cmd.order.checkout.submit` | `SubmitOrderCmd` | BFF | Start the checkout process. |
| `evt.inventory.resource.reserved` | `InventoryReservedEvt` | Inventory | Stock successfully locked. |
| `evt.inventory.resource.failed` | `InventoryFailedEvt` | Inventory | Stock unavailable. |
| `evt.payment.transaction.authorized` | `PaymentAuthorizedEvt` | Billing | Payment captured. For a `TIMED_OUT` saga it queues `cmd.payment.void` instead (section 6.2). |
| `evt.payment.transaction.declined` | `PaymentDeclinedEvt` | Billing | Payment rejected. |
| `evt.inventory.resource.released` | `{"sagaId"}` | Inventory | Compensation confirmed: the reserved resource is free again. Ends the saga `FAILED`. |
| `evt.customer.deleted` | `{"id"}` | Customer Management | Erase the customer (section 5.3). Consumed on `q.pocv.customer.erasure` (exchange `customer.events`, dead-letter exchange and DLQ like the other consumers): a malformed body is dead-lettered without retries, a database failure is retried. |
| `evt.quote.accepted` | `AcceptedQuote` (docs/interfaces/quote.json) | Quote | Start the checkout saga from an accepted quote (section 2.2). |
| `evt.order.management.held` | `{"sagaId", "orderId", "customerId", "reasons"}` | ProductOrdering | The order of a referred checkout was stored held (section 2.3). The saga becomes `HELD` and records `orderId`. For a `TIMED_OUT` saga it queues `cmd.order.management.cancel` instead. |
| `evt.order.management.reviewed` | `{"sagaId", "orderId", "customerId", "decision", "result", "reason"?}` | ProductOrdering | The operator's decision on a held order (section 2.3): `approved` (`applied` / `already_applied`) resumes a `HELD` saga, `rejected` fails it (`CREDIT_REVIEW_EXPIRED` only when the saga carries the history mark `credit-review-expiry-requested` and `reason` is the monitor's `review expired (ref <ref>)` with the mark's ref; the reason text alone never makes an expiry); a `conflict` ends it `CREDIT_REVIEW_CONFLICT`. |
| `evt.order.management.created` | `{"sagaId", "orderId", "customerId"}` | ProductOrdering | Final order persisted. Completes the saga; `orderId` is stored on it (`saga_instances.order_id`) and returned by `query.pocv.saga.get`. For a `TIMED_OUT` saga it queues `cmd.order.management.cancel` instead (section 6.2). |

#### Egress (Commands to Domains)
| Topic / Subject | Payload Schema | Target | Description |
| :--- | :--- | :--- | :--- |
| `cmd.inventory.resource.reserve` | `ReserveStockCmd` | Inventory | Request to lock stock. |
| `cmd.inventory.resource.release` | `ReleaseStockCmd` | Inventory | **Compensation**: Undo lock. |
| `cmd.payment.transaction.authorize` | `AuthPaymentCmd` | Billing | Request to charge card. Not sent for a cart snapshot whose `totalPriceAmount` is absent, null, not a number or negative: the PAYMENT step fails in pocv and the saga compensates at once (`COMPENSATING`, `cmd.inventory.resource.release` with reason `PaymentDeclined`, then `FAILED`). A total of 0 is a legal free cart and is sent. |
| `cmd.order.management.create` | cart payload plus `sagaId` | ProductOrdering | Request to store final order; the reply must echo `sagaId`. |
| `cmd.order.management.hold` | cart payload plus `sagaId` and `creditReferral {reasons}` | ProductOrdering | First command of a referred checkout (section 2.3): store the order held; the reply must echo `sagaId`. Guarded like the other step commands (published only while the saga waits at `ORDER_HOLD`). |
| `cmd.order.management.cancel` | `{"sagaId", "orderId", "reason"}` | ProductOrdering | **Compensation** for a late `evt.order.management.created` or `.held` on a `TIMED_OUT` saga, and for the order of a saga resumed from a held order that later fails or times out (reasons `PaymentDeclined`, `InventoryFailed`, `SagaTimedOut`): cancel that order. Answered `evt.order.management.cancelled`, which pocv has no handler for (see section 6.2). |
| `cmd.payment.void` | `{"sagaId", "reason"}` | Billing | **Compensation** for a payment of a `TIMED_OUT` saga: queued with the timeout's release when it happened in `PAYMENT` or `ORDER_CREATION`, and again for a late `evt.payment.transaction.authorized`; voids the authorisation. Answered `evt.payment.voided`, which pocv has no handler for (see section 6.2). |
| `evt.saga.lifecycle.update` | `SagaStatus` | BFF/UI | WebSocket progress updates. |
| `evt.privacy.customer.erased` | confirmation (docs/interfaces/customer-erasure.json) | Customer Management | Queued in the erase transaction and relayed to `privacy.events` with a context that holds no identity (section 5.3). |

### 2.2 Accepted-quote handover (`evt.quote.accepted`)

**Decision: POCV consumes the event, and checkout-from-quote reuses the checkout saga.** Inventory,
payment, order creation, the timeout and the compensations are already one flow here; starting it
from a second place (Order Management creating the order directly) would skip the reservation and
the payment, or duplicate them. Order Management stays the provider of `cmd.order.management.create`.

*   **Queue**: `q.pocv.quote.accepted` on `ex.domain.sales`, binding key `evt.quote.accepted`, with
    `q.pocv.quote.accepted.dlx` / `.dlq` (all in `scripts/rabbitmq/definitions.json`, checked by the
    pocv topology test and `TestDefinitionsBindQuoteAcceptedToPOCV`). A queue of its own, not the `#`
    queue `q.pocv.saga`, because the event is on another exchange and needs its own dead-letter queue.
*   **Idempotency**: the saga id is the `quoteId`. `StartSagaFromQuote` first looks the id up (as an id
    or an alias), so the at-least-once outbox of the quote service, or a redelivery after the saga
    finished, starts nothing. Two concurrent deliveries race on the primary key; the loser fails and is
    redelivered, then finds the saga.
*   **Snapshot, not live cart**: the saga payload is the cart rendered from the event (`AcceptedQuote.CartSnapshot`,
    the same keys as the shopping cart's), so the reserve, authorize and order commands need no second
    shape and no `query.cart.session.get` RPC. The amount charged is `totals.gross`, the price the customer
    accepted; `quoteId` is carried in the order command's payload.
*   **One-time fee**: `items[].oneTime` and `totals.oneTime` of the event (absent without an install fee) are
    rendered into the snapshot the way the shopping cart serialises its fee: `cartTotalPrice[]` (recurring
    entry, then a `oneTime` entry) and `itemPrice[]` on every item (recurring entry, then a `oneTime` entry on the item that has a fee). They ride in the order
    create and hold commands, so the TMF622 productOrder shows `orderTotalPrice` and the item prices as for a
    cart checkout; a quote without a fee gets only the recurring `cartTotalPrice` entry and the recurring `itemPrice` entry per item (no `oneTime` entry), as a no-fee cart checkout does. Credit Check is asked about `totals.gross` only
    (the recurring commitment, as the BFF pre-check asks about the cart's `totalPriceAmount`), and payment
    still charges `totals.gross` only until `gap-008-onetime-fee-payment`.
*   **Recurring VAT rate**: `items[].taxRate` of the event (the rate Pricing answered per item, absent when the
    quote does not know it) becomes `taxRate` on the recurring `itemPrice` entry of the snapshot, as the
    shopping cart serialises it, so Rating (which adds the VAT to the recurring charge) rates a quote-started
    order like a cart-started one. The `oneTime` entry already carries its own `taxRate`, `netAmount` and
    `taxAmount`. An absent rate stays absent (a real 0% rate is carried as 0): POCV never invents one, and Rating
    dead-letters that order instead of rating it without VAT.
*   **Credit check**: the handover asks Credit Check (`cmd.credit.check.assess` on `ex.domain.sales`, the
    contract the BFF's checkout pre-check uses) for the quote's `customerId` and `totals.gross` in
    `totals.currency` before anything is reserved. The handover sends only those, no credit facts: Credit
    Check owns the credit history (`gap-025-credit-history-source`) and looks it up itself by
    `customerId`, so the quote is scored on the customer's real record (defaults, arrears, tenure), exactly
    as a cart checkout is, and a customer with no record is a clean one. It fails closed: no answer (10 s timeout, broker down, error envelope, unknown decision, no
    client configured) is an error, nothing is started and the event is retried. A quote without a
    `customerId` is dead-lettered. The quote's currency is sent to Credit Check as is (unset counts as EUR) and pocv has no currency policy of its own: Credit Check scores a currency it has thresholds for (`CREDIT_CURRENCY_LIMITS`) and answers `unsupported_currency` for any other, which pocv maps to the permanent `CREDIT_CURRENCY_UNSUPPORTED` refusal (a FAILED saga, no retry), as the BFF does.
*   **A referred customer is held, not refused** (section 2.3): the saga starts at `ORDER_HOLD` with the order held for review.
*   **Refusals are visible**: a declined customer, a currency Credit Check cannot score, a
    cart that was already checked out and a cart whose running saga is not the quote's end the handover
    in a saga under the quote id with status `FAILED`, step `INIT`, the reason in its `history`
    (`CREDIT_DECLINED`, `CREDIT_CURRENCY_UNSUPPORTED`, `CART_ALREADY_ORDERED`,
    `CART_SAGA_MISMATCH`, with the credit reason codes or the other saga's id) and an
    `evt.order.saga.status.changed` carrying `reason`. No reserve, no payment. A redelivery finds that
    saga and does nothing. The refusal does not hold the cart: a later quote for it can still start.
*   **A cart with a running saga**: the quote id is recorded as an alias of that saga (as for a repeated
    cart checkout) and no second saga starts, but only if that saga is the quote's order (same cart
    `version`, gross total and currency in its payload); any other running saga is `CART_SAGA_MISMATCH`.
*   **A cart already checked out**: a COMPLETED saga for the cart refuses the quote
    (`CART_ALREADY_ORDERED`); `GetActiveByCartID` alone ignores finished sagas. A cart whose earlier
    saga FAILED or TIMED_OUT may be ordered.
*   **Poison events** are dead-lettered (`Permanent`): not JSON, `quoteId` not a UUID, no `cartId`, no
    `customerId`, no items, a negative gross total. A failing database or Credit Check is retried, six
    times with a doubling backoff from 2 s (about two minutes) on this queue, then dead-lettered for an
    operator to replay (the handover is idempotent).
*   **User**: the saga's `X-User-ID` is the one the event carries, if any. The quote API has no
    authenticated identity today (`gap-025-quote-api-authentication`), so such a saga has none and the
    BFF does not route its status events; nothing is stuck.

### 2.3 Credit referral: the held order (`gap-025-credit-referral-review`)
A checkout whose credit check was `referred` starts the saga at step `ORDER_HOLD` (status `IN_PROGRESS`) instead of
`INVENTORY`. The referral comes from the BFF's pre-check as `creditReferral {reasons}` in `cmd.order.checkout.submit`
(handled by `StartReferredSaga`) or from pocv's own Credit Check call in the quote handover (`creditGate`). The first
command is `cmd.order.management.hold` (the cart snapshot plus `sagaId` and `creditReferral`, which the saga keeps in its
payload for the saga query); nothing is reserved or charged yet.

* `evt.order.management.held` -> status `HELD` (step stays `ORDER_HOLD`), `order_id` recorded, history entry
  `credit-review-held`, status event with `orderId`. `HELD` is not terminal (the cart's slot stays taken; a repeat checkout
  is aliased to the held saga), not pending and not in the monitor's statuses: the timeout never touches it, but the monitor applies the review SLA to it (below).
* `evt.order.management.reviewed` for a `HELD` saga on that order, `result` `applied` or `already_applied`:
  `approved` -> `IN_PROGRESS` at `INVENTORY` with `cmd.inventory.resource.reserve` (history `credit-review-approved`), and the
  saga then runs payment as usual; the authorisation completes it directly (the order exists, no `create`).
  `rejected` -> `FAILED` (history `credit-review-rejected`, status event `reason` `CREDIT_REVIEW_REJECTED`), no compensation.
  A `conflict` answer (the order is no longer held, e.g. cancelled meanwhile) for the `HELD` saga's own order also ends it
  `FAILED` (history `credit-review-conflict`, `reason` `CREDIT_REVIEW_CONFLICT`, no compensation), so it does not hold the
  cart's active slot forever. Any other combination (a saga that is no longer `HELD`, another order, an unknown decision or
  result) is logged and ignored.
* **Review SLA.** `TimeoutMonitor.ReviewTick` (`internal/usecase/review_sla.go`, called by the monitor's loop after `Tick`; enabled by
  `app.Config.ReviewSLA`, on by default) pages through the `HELD` sagas (`ListHeld`, keyset by id, partial index
  `idx_saga_instances_held`, migration 000013) and, under `GetForUpdate`, (1) logs one WARN `Credit referral: order held, review overdue`
  once `CREDIT_REVIEW_REMINDER_AFTER` (default `4h`) of working time (Mon-Fri 09:00-17:00 `CREDIT_REVIEW_TIMEZONE` default
  `Europe/Amsterdam`, `CREDIT_REVIEW_WORKDAY_START` / `_END`) has passed since the hold (history `credit-review-reminded`), and (2) once
  `CREDIT_REVIEW_EXPIRE_AFTER` (default `72h`, wall clock) has passed queues `cmd.order.management.review {orderId, decision: rejected,
  reason: "review expired (ref <ref>)"}` (history `credit-review-expiry-requested` with the random `ref`, no user header; a re-send repeats the ref). The saga stays `HELD` until Order Management's
  `evt.order.management.reviewed` answer: a rejection whose `reason` is `review expired (ref <ref>)` with the ref of the mark `credit-review-expiry-requested` ends it
  `FAILED` with history `credit-review-expired` and `reason` `CREDIT_REVIEW_EXPIRED` (an operator's rejection, even with the free text `review expired`, cannot carry the ref and is a plain
  `CREDIT_REVIEW_REJECTED`, with or without the mark; a mark without a ref, written before refs existed, matches nothing: migration 000014 removes it from HELD sagas so the monitor queues a fresh expiry with a ref. Mixed-version window: a pod older than #1016 that is still running after 000014 can write a ref-less mark again; its answer ends `CREDIT_REVIEW_REJECTED` and the saga still reaches `FAILED`. The migration runs at the start of the new image, so old pods are already draining; let the rollout finish, and if an old pod is known to have run after it, run the idempotent statement in RELEASE_NOTES.md, "Re-running the cleanup"); a saga still `HELD` an hour after the command gets it again, three times at
  most, then one ERROR log `Credit referral: expiry rejection unanswered, saga stuck HELD` (recovery: the design doc); any other answer is handled as before, which is how a person's decision that races the expiry is
  settled (Order Management's row lock decides; the loser is `already_applied` or `conflict` and the saga ignores it). Each action is
  marked in the history inside its transaction, so two replicas act once. The time zone data is embedded in the binary
  (`time/tzdata`, the image is distroless). Design: `docs/design/04_order_capture_saga.md` section 7.
* A resumed saga that fails (inventory failed, payment declined) or times out also queues `cmd.order.management.cancel` for its order.
* **Operator notification.** When a saga becomes `HELD`, pocv writes one WARN log record with the message
  `Credit referral: order held, operator review needed` (`domain.OperatorReviewLogMessage`) and the attributes `sagaId`,
  `orderId`, `customerId` and `reasons`. An alert or a log search matches that message; the `orderId` is what
  `scripts/review-held-order.sh` takes.
* **Failure reason.** `query.pocv.saga.get` returns `failureReason` for a `FAILED` saga: the reason of the newest history entry
  that has one (`CREDIT_REVIEW_REJECTED`, `CREDIT_REVIEW_EXPIRED`, `CREDIT_REVIEW_CONFLICT`, `INVENTORY_UNAVAILABLE` from history `inventory-failed`, `PAYMENT_FAILED` (a decline) or `PAYMENT_NOT_ATTEMPTED` (an unusable cart total, nothing sent) from history `payment-failed`, a refused quote handover's reason; a timed-out saga is `TIMED_OUT` and has none). It is derived on
  read (`SagaInstance.MarshalJSON`), not stored, and omitted for any other status or when no entry names a reason.
* **Payment method token.** `cmd.order.checkout.submit` carries `paymentMethodToken` (the provider's token, see `docs/interfaces/external/payment-gateway.md` s.9). The handler validates a present one (`tmf/pkg/paymenttoken`) and dead-letters a malformed one; `StartSaga` stores it in `saga_instances.payment_method_token` (migration 000012), outside the cart payload and never in the saga's JSON. The PAYMENT step sends it as the payment command's `paymentMethodToken` for every amount above 0, then clears it; a missing or malformed one fails the step `PAYMENT_NOT_ATTEMPTED` with `declineReason` `PaymentMethodMissing` or `PaymentMethodInvalid` (compensation releases the inventory). The column is cleared on compensation and by the repository whenever the saga is terminal, and the audit trigger leaves it out. A quote handover has none. Logs show it masked (`paymenttoken.Mask`).
* **Decline reason.** `HandlePaymentDeclined` reads `reason` of `evt.payment.transaction.declined` (`domain.NormalizeDeclineReason`: a
  code of letters and digits, at most 64; anything else is dropped) and stores it as `declineReason` in the `payment-failed` history entry,
  next to `reason: PAYMENT_FAILED`, which stays the coarse failure code. `query.pocv.saga.get` returns it as `declineReason` for a `FAILED` saga
  (derived on read like `failureReason`; an older saga has none) and the `FAILED` status event as `detail.declineReason`. The order status page words it (design 04 s.7).

Full design, sequence and idempotency rules: `docs/design/04_order_capture_saga.md` s.7.

## 3. State Machine (The Workflow)

The Saga transitions through these states:

```mermaid
stateDiagram-v2
    [*] --> PENDING: cmd.order.checkout.submit
    PENDING --> RESERVING_STOCK: Start
    
    RESERVING_STOCK --> AUTHORIZING_PAYMENT: evt.inventory.resource.reserved
    RESERVING_STOCK --> FAILED: evt.inventory.resource.failed
    
    AUTHORIZING_PAYMENT --> CREATING_ORDER: evt.payment.transaction.authorized
    AUTHORIZING_PAYMENT --> COMPENSATING_STOCK: evt.payment.transaction.declined
    
    COMPENSATING_STOCK --> FAILED: evt.inventory.resource.released (reply to cmd.inventory.resource.release)
    
    CREATING_ORDER --> COMPLETED: evt.order.management.created
    CREATING_ORDER --> COMPENSATING_PAYMENT: evt.order.management.failed
    
    COMPLETED --> [*]
    FAILED --> [*]
```

## 4. Internal Architecture (Hexagonal)

```text
internal/
├── core/
│   ├── domain/             # Entities
│   │   ├── saga.go         # SagaInstance Struct & State Constants (no gorm tags; persistence models live in adapter/repository: dao.go, outbox_model.go)
│   │   └── steps.go        # Logic for each step (Payload generation)
│   └── ports/              # Interfaces
│       ├── repository.go   # SagaRepository
│       ├── publisher.go    # CommandPublisher
│       └── usecases.go     # Primary Ports
│
├── usecase/                # Application Logic
│   ├── start_saga.go       # Handle cmd.order.submit
│   ├── handle_inventory.go # Handle evt.inv.*
│   ├── handle_payment.go   # Handle evt.payment.*
│   └── timeout_monitor.go  # Background job
│
└── adapter/
    ├── handler/            # RabbitMQ Consumers
    ├── repository/         # Postgres Implementation (GORM)
    ├── worker/             # Outbox Worker
    └── rpc/                # CartClient (to fetch Cart details)
```

## 5. Data Model (PostgreSQL)

### 5.1 `saga_instances` Table
| Column | Type | Notes |
| :--- | :--- | :--- |
| `id` | UUID | PK (Saga ID) |
| `cart_id` | UUID | Unique Index (Idempotency) |
| `customer_id` | TEXT | Usually empty: the checkout keeps the customer on the cart snapshot (`payload.customerId`). Text since migration 000015, so an anonymised row can hold a tombstone id (`erased-<uuid>`) |
| `current_step` | VARCHAR | e.g., "RESERVING_STOCK" |
| `status` | VARCHAR | PENDING, IN_PROGRESS, COMPENSATING, COMPLETED, FAILED, TIMED_OUT |
| `payload` | JSONB | Deep copy of the Cart |
| `history` | JSONB | Audit log of events |
| `created_at` | TIMESTAMP | |
| `updated_at` | TIMESTAMP | |

The table also has `user_id` (migration 000007): the authenticated user the order originated from,
stamped as `X-User-ID` on every event the saga emits so the BFF can route
`evt.order.saga.status.changed` to that user's `/ws/events` stream.

**Sagas created before migration 000007 (in flight at deploy time) have `user_id = ''`.** Their
events carry no `X-User-ID`, so the BFF drops them (it has no user to route to) and the order status
page of such an order gets no live updates: it keeps working through its status polling
(`useSagaStatus`), which stays on as the fallback. Nothing is lost or stuck; the page is just
polling-paced until the saga completes. There is deliberately no backfill (an order's owner is not
reliably derivable from the cart), and new sagas are unaffected.

### 5.2 `outbox_events` Table
Standard Outbox table for reliable messaging.

**Stored headers.** Each row's `headers` (jsonb) follows the GAP-012 contract (`docs/design/01_architecture_eda.md` s.4.2): identity and correlation only, never `Authorization` (a row is stored at rest). `newOutboxEvent` (`internal/usecase/saga_lifecycle.go`) writes:
*   `user` and `X-User-ID`: the saga's originating user, taken from the request context at start and from the saga row on later reply-driven steps. Both keys hold the same value because consumers read different ones: the shared consumer (`pkg/rabbitmq`, `consumer.go`) copies only `X-User-ID` into the typed `ContextKeyUserID`, which the BFF event hub (`routingIDs`), `pkg/audituser`, shopping-cart and qualification (`outboxHeaders` in `check_eligibility.go`) read (the hub and `pkg/audituser` fall back to the raw `user` key when `X-User-ID` is absent); party-management and customer-management read the raw `user` header (their middleware and handlers). Dropping either key would blind one family of consumers, so the two stay until the consumers converge on one key.
*   `X-Correlation-ID`: the correlation id of the message being handled, when it has one (see "Correlation id" below).

No claims or scopes are stored. The relay (`relayedHeaders` in `outbox_worker.go`) re-attaches exactly those three keys to the publish context and ignores any other stored key, so a token in a row written by older code is never replayed. No pocv consumer (inventory, payment and order-management mocks, the saga reply handlers) or the BFF reads an `Authorization` header from pocv messages, so nothing was relaxed here (unlike the party saga, which needed its presence checks dropped). `gap-010-backend-scope-enforcement` must authorise saga-internal messages by origin and `user`, not by a token.

**Correlation id.** A row carries the correlation id of the message whose handler wrote it: a command row written at saga start carries the request's id; a row written by a reply handler (inventory, payment or order replies) carries the id of that reply, not of the originating request; the timeout monitor has no message and writes none. Decision: this is kept as is, the originating request's id is not persisted on the saga. Reason: no consumer acts on it. The BFF hub deliberately does not route on it (a client controls `X-Correlation-ID` on its own requests, so routing on it would let one user inject events into another's stream; see `services/self-service/bff/internal/events/hub.go`), and nothing acts or routes on it. pocv only stores it (`newOutboxEvent`, `saga_lifecycle.go`) and the relay forwards it on publish; the saga handlers never branch on it. `mock-billing` forwards it unchanged on its replies (its handlers publish with the consumer context, so `injectContextHeaders` in `pkg/rabbitmq/context.go` re-attaches the header), whereas `mock-inventory` echoes only the AMQP `correlation_id` of the capacity RPC and its reserve/release replies carry none. Keeping the original id would need a new saga column, a migration and a change in every handler for traceability only; the saga id, which is in every payload and log line, already ties the messages of one order together. Revisit when distributed tracing needs a request-to-saga link.

**Outbox claim and retry.** The `OutboxWorker` claims each batch (10 `PENDING` rows, oldest first) in one transaction with `SELECT ... FOR UPDATE SKIP LOCKED` and saves each result in that transaction, so several replicas take disjoint rows and never publish the same event at once; if the transaction cannot commit, the batch is published again (at-least-once). On shutdown (context cancelled) the batch stops before the next event and commits what it already saved; the unpublished rows keep their status and are claimed by the next worker run (a publish cut short by the cancel is not counted as a failure). A failed publish is saved as `FAILED` with `attempts + 1` and a `next_attempt_at` from an exponential backoff (5s, 10s, 20s ... capped at 5m); the worker polls `PENDING` rows and `FAILED` rows whose `next_attempt_at` has passed (migration 000010 adds the two columns and a partial index on the `FAILED` set), so a broker outage delays events instead of losing them, and a failing row neither blocks the rows behind it nor is polled in a loop. After 8 failed attempts the row becomes `DEAD`, which is terminal: the worker logs `level=ERROR msg="POCV: outbox has DEAD events" dead_count=N` at start-up and every minute while any exist (alert on it).

**Retention.** Published rows are pruned: the relay never deletes what it published, so the shared `tmf/pkg/outbox.Pruner` (started by `run`, once an hour) deletes the `PUBLISHED` rows created more than `POCV_OUTBOX_RETENTION` ago (a Go duration parsed by `pkg/envconfig`, default `168h` (7 days), must be positive; an invalid value stops the service at start). `OutboxWorker.PruneOutbox` does the delete. Rows that are not `PUBLISHED` are never deleted, however old (`PENDING`, `FAILED`, `DEAD`, and `SKIPPED_STALE`, which an operator inspects). The age is the row's `created_at` (there is no published-at column; a row is relayed within a second of creation, so the difference is negligible). A failed pass is logged and retried on the next tick; shutdown waits for the pruner. `app.Config.OutboxRetention` carries it; zero means the default, never "delete at once". The delete is served by the partial index `idx_outbox_published` on `created_at` `WHERE status = 'PUBLISHED'` (migration 11), so a pass reads only the rows it deletes and the index costs nothing for the unpublished ones.

**Replay of older rows.** Rows that were `FAILED` before migration 000010 (never retried then) are retried once on the first poll after it, subject to the stale-command guard below.

**Stale-command guard.** The retry backoff (up to about 10 minutes over 8 attempts), a broker outage or a worker restart can outlast `SAGA_TIMEOUT` (5 minutes), and a saga that timed out is compensated by `cmd.inventory.resource.release` at the timeout, and a late success reply for it is compensated only when the reply arrives (section 6.2): a reserve, authorize or order-create command published after its saga moved on would still leak its side effect, possibly even after the release. Before publishing a row, in the same claim transaction (no second connection), `skipIfStale` (`internal/adapter/worker/outbox_worker.go`) looks at rows whose topic is a step command (`cmd.inventory.resource.reserve` issued in step `INVENTORY`, `cmd.payment.transaction.authorize` in `PAYMENT`, `cmd.order.management.create` in `ORDER_CREATION`) and reads the saga named by the payload's `sagaId`. If the saga is not `PENDING`/`IN_PROGRESS` in that step (`COMPLETED`, `FAILED`, `TIMED_OUT`, `COMPENSATING`, or another `current_step`) the row is saved with the terminal status `SKIPPED_STALE`, a `WARN` "outbox saga command skipped, its saga moved on" is logged (event id, topic, sagaId, saga status and step) and nothing is published. The guard covers every attempt, first ones included (a `PENDING` row can be as old after an outage or restart), and replayed rows (pre-migration `FAILED`, replayed `DEAD`). Never guarded: events (`evt.*`, including `evt.order.saga.status.changed`) and the compensation commands, which always go out: `cmd.inventory.resource.release`, `cmd.order.management.cancel` and `cmd.payment.void` are listed in `compensationCommands` (`outbox_worker.go`), checked before the guard's `issuingStep` map. They are issued precisely for a saga that is `TIMED_OUT` (or `COMPENSATING`), so skipping one as stale would leave the order or payment in place; `TestOutboxWorker_CompensationCommandsNeverSkipped` publishes each of them for every saga status and step, and a test pins that the two sets are disjoint; and a row whose saga is not found or whose payload has no parsable `sagaId` is published (the guard skips only on positive evidence). The saga is read without a lock, so a transition committed between the read and the publish is not seen; that window is the same single publish that exists without retries, and the guard closes the long (minutes) window. `SKIPPED_STALE` is never polled again; count them with `SELECT count(*) FROM outbox_events WHERE status = 'SKIPPED_STALE'`. The migration 000010 down folds `DEAD` and `SKIPPED_STALE` into `FAILED`, which the previous worker never polls.

**Ordering after a retry.** A row that failed is republished after later rows of the same saga were published (a retried row is parked for its backoff while the rows behind it go out), so the relay does not preserve per-saga order. In particular a retried `evt.order.saga.status.changed` can reach the BFF after a newer status event of the same saga, and the BFF may briefly show the older status until the next event (the saga row stays the source of truth). Saga steps are reply-driven, so commands do not depend on that order; stale commands are removed by the guard above. Consumers must not assume status events arrive in order.

To replay `DEAD` rows after fixing the cause: `UPDATE outbox_events SET status = 'PENDING', attempts = 0, next_attempt_at = NULL, processed_at = NULL WHERE status = 'DEAD';`. The guard applies to replayed rows too: a `DEAD` step command whose saga has since timed out or ended is not published but ends `SKIPPED_STALE`, so the recipe is safe to run without checking the sagas. Delivery stays at-least-once; consumers must be idempotent.

### 5.3 Erasing a customer (`real-gdpr-erasure-pocv`)

Contract: `docs/architecture/PERSONAL_DATA.md` section 4 (and 3.10 for the rows). `evt.customer.deleted` is
consumed with `erasure.Handler` from `pkg/erasure`; `repository.Eraser.EraseCustomer` does the whole erase in
one transaction whose first statement sets the audit user to `system.pocv`:

1. The customer's advisory lock, then the customer's sagas (by `customer_id` or `payload->>'customerId'`)
   locked `FOR UPDATE`. A reply that is committing as the erase runs finishes first.
2. **Finished sagas** (`COMPLETED`, `FAILED`, `TIMED_OUT`) are anonymised in place by `domain.AnonymisePayload`
   and `domain.AnonymiseHistory` (whitelists: a new cart field is dropped, never copied through): customer link
   to one tombstone id per run, `user_id` emptied, token null.
3. **Running sagas finish first** (PERSONAL_DATA.md 4.5). Only their payment token is cleared; the PAYMENT step
   then fails for the missing token and compensates (no erased customer is charged). When such a saga reaches a
   terminal state, `SagaRepository.Update` sees the customer in the tombstone ledger and anonymises the row as it
   saves it (`lateErase`), scrubs the saga's outbox rows that name the customer, removes the user from its rows'
   headers and redacts its audit copies. The saga row lock makes this race-free: the erase and the reply wait for
   each other and one sees the other's commit.
4. **Late checkouts**: `SagaRepository.Create` checks the ledger (customer's advisory lock held) and stores
   nothing, no saga and no command, for an erased customer (a checkout command or a quote handover that arrives
   after the erase).
5. **Outbox**: rows that name the customer and belong to a finished saga are scrubbed (kit statement, plus a
   `SKIPPED_STALE` one); the user is removed from the headers of a finished saga's rows. The relay keeps sending
   the compensation commands, which name no customer.
6. **Audit**: `audit.redact_subject` (migration 000017, user_name pseudonymised) for the customer id and each
   finished saga id.
7. The tombstone ledger (`erased_customers`, migration 000016, keyed by `ERASURE_REF_KEY`) and the confirmation
   row (`evt.privacy.customer.erased`, outcome `erased` or `nothing_found`, counts per table, no headers).

The relay publishes that row to `privacy.events` with a context that holds no values. `ERASURE_REF_KEY` is
required (the service does not start without it unless `APP_ENV` is `dev`, `development`, `test` or `local`).

## 6. Error Handling & Recovery

### 6.1 Retry Strategy
*   **Transient Errors** (DB timeout, Broker down): The RabbitMQ Consumer (`pkg/rabbitmq`) retries in-process with exponential backoff (3 retries) and then dead-letters the message to `<queue>.dlq`; permanent errors (`rabbitmq.Permanent`, invalid JSON) are dead-lettered at once. The Saga state remains unchanged until the message is successfully processed.
*   **Domain Errors** (Stock Out, Insufficient Funds): These result in explicit "Failed" events (`evt.inv.failed`) which trigger the **Compensation Logic**.
*   **Broker connection loss**: The saga consumer (`q.pocv.saga`) and the RPC consumer (`q.pocv.rpc`) run under `rabbitmq.Supervise` on one named connection (`tmf-pocv`): when the broker drops it they are rebuilt on a fresh connection with exponential backoff, so the process never stays up without consumers. The publisher (`tmf-pocv-publisher`) and the cart RPC client redial on their own. `mock-billing` is supervised the same way. `TestRun_ResumesConsumingAndPublishingAfterBrokerConnectionLoss` (app and mock-billing) proves it against a broker that is told to `close_all_connections`.

### 6.2 The "Stuck Saga" Problem
If a downstream service accepts a command but crashes before sending a reply, the Saga hangs.
*   **Solution**: `TimeoutMonitor` (`internal/usecase/timeout_monitor.go`), a background loop started and stopped with `app.Run` (it ticks until the app context is cancelled and `Run` waits for it).
*   **Logic**: every tick it finds sagas in `PENDING`, `IN_PROGRESS` (or `COMPENSATING`, below) whose `updated_at` is older than the timeout (`SAGA_TIMEOUT`, default `5m`; tick interval `SAGA_TIMEOUT_INTERVAL`, default `30s`; both are Go durations read with `pkg/envconfig`: unset or empty is the default, anything that is not a positive duration stops the service at startup with `invalid <NAME> ...`; the clock is injected). Each one is re-read under `SELECT ... FOR UPDATE` and, if still pending and stale, set to the terminal status `TIMED_OUT` in the same transaction that queues `cmd.inventory.resource.release` (reason `SagaTimedOut`), for a saga whose `current_step` is `PAYMENT` or `ORDER_CREATION` also `cmd.payment.void` `{sagaId, reason: "SagaTimedOut"}` (same payload and `X-User-ID` as the late-authorisation void, queued between the release and the status event) and `evt.order.saga.status.changed` (so the BFF/UI see it; `query.pocv.saga.get` returns the status).
*   **Payment provider** (`gap-025-account-payment-saga-payment-step`): the PAYMENT step is answered by `services/account-payment` over the same commands and replies (design 04, section 4.2a). pocv's changes are the optional `customerId` of `cmd.payment.transaction.authorize` (the cart snapshot's customer, else the saga's column) and the amount sent in whole cents; the saga id is the provider's idempotency key; the decline reason is not read (the reply handler takes only `sagaId`), it is for operators. Account Payment declines an authorisation processed after the saga's void, so the overtake described below cannot leave money captured with it (with `mock-billing` it still can).
*   **Payment void at the timeout**: a saga that times out in `ORDER_CREATION` holds an authorisation (Billing's reply was handled when it entered the step), and if Order Management never answers no late reply exists to trigger a void, so the monitor voids it with the release. A timeout in `PAYMENT` is voided too: the authorize command was issued but its reply is missing (lost, dead-lettered, or still to come), so an authorisation may exist that nothing else would ever void. The void does no harm when there is nothing to void, but it is not self-sufficient: if Billing did authorise, the void answers `voided`; if Billing has not processed the authorize yet it answers `not_authorized` (a no-op, mock-billing keeps no tombstone) and the authorisation that lands afterwards is voided only if its late reply reaches pocv, so if that reply is lost the payment stays authorised (no worse than before the timeout void existed). The overtake needs an authorize claimed by another outbox replica before the timeout committed and published after the void was claimed (about one publish wide; a single worker, or an authorize claimed after the commit, is ordered or skipped by the stale guard). `INIT` and `INVENTORY` timeouts queue no void (no authorize was issued). The saga stays `TIMED_OUT`. A late `evt.payment.transaction.authorized` after this timeout queues a second `cmd.payment.void`, which Billing answers `already_voided` (idempotent, nothing changes; mock-billing and the e2e test `Test8` pin this). The void is never skipped by the outbox stale guard (`compensationCommands`).
*   **Idempotent and replica-safe**: a second tick, or a second pocv replica, blocks on the row lock, then sees `TIMED_OUT` and does nothing, so compensation is queued once.
*   **Late replies**: any reply for a `TIMED_OUT` saga is handled in `inLockedTx` under the row lock and cannot revive the saga (`TIMED_OUT` is terminal, so it frees the cart's active slot, migration 000008). The saga row is never changed and no status event is queued. What happens depends on whether the reply left a side effect behind:
    *   **Late `evt.order.management.created`** (an order exists that the saga does not record): `cmd.order.management.cancel` `{sagaId, orderId, reason: "SagaTimedOut"}` is queued in the same transaction (the `orderId` comes from the reply; the saga never stores it). Order Management cancels the order idempotently and answers `evt.order.management.cancelled`.
    *   **Late `evt.payment.transaction.authorized`** (an authorised payment the saga does not account for): `cmd.payment.void` `{sagaId, reason: "SagaTimedOut"}` is queued in the same transaction. Billing keys the authorisation by `sagaId`, voids it idempotently and answers `evt.payment.voided`.
    *   Each is logged at Info ("Late reply for timed-out saga; queueing compensation", with `sagaId`, `replyKind`, `currentStep`, `compensation`, and `orderId` for an order). If storing the command fails the reply handler fails and the reply is retried (then dead-lettered), so a late success is not silently forgotten. Both commands carry the saga's `X-User-ID`, are never skipped by the outbox stale guard (section 5.2) and are retried like any outbox row. A redelivered late reply queues the command again; the providers' idempotency makes that harmless (contracts in `docs/interfaces/billing.json` and `docs/interfaces/order-management.json`). pocv has no handler for `evt.order.management.cancelled` / `evt.payment.voided` (the saga is finished): they reach `q.pocv.saga` through its `#` binding and are acked and discarded (Debug log), and exist for audit and for the e2e test.
    *   **Late replies that leave nothing behind need no compensation** and are only logged at Warn: `evt.inventory.resource.failed` and `evt.payment.transaction.declined` (nothing was reserved or authorised), and `evt.inventory.resource.released`. A late `evt.inventory.resource.reserved` is covered too: the timeout queued `cmd.inventory.resource.release` whatever the step, which reaches the provider after the reserve command that the reply answers (and a reserve still unpublished at the timeout is removed by the stale guard, section 5.2), so the reservation is already released; the reply itself queues no payment command (it is ignored under the lock).
*   **COMPENSATING sagas**: a saga in `COMPENSATING` (payment declined, `cmd.inventory.resource.release` sent) whose `evt.inventory.resource.released` never arrives is covered by the same tick (the partial index `idx_saga_instances_pending_updated` includes `COMPENSATING`, migration 000009). Under the same row lock the monitor re-sends the release (reason `CompensationRetry`, the provider's release is idempotent), increments `saga_instances.compensation_attempts` and bumps `updated_at` in one transaction, so the next attempt waits a full `SAGA_TIMEOUT` again. When `compensation_attempts` has reached `SAGA_COMPENSATION_MAX_ATTEMPTS` (default `3`, a positive integer) the saga is set to `FAILED` (logged at Error with reason `CompensationTimedOut`, for an operator, since the inventory release is unconfirmed) and `evt.order.saga.status.changed` is queued, which frees the cart's active slot and updates the UI. The first release send is not counted, so a lost reply ends `FAILED` after the initial send plus 3 re-sends, about `4 x SAGA_TIMEOUT` (20 minutes by default) after entering `COMPENSATING`. Two ticks or two replicas re-send once per saga per timeout (tested against real PostgreSQL). A late `released` reply is idempotent: while still `COMPENSATING` it completes the saga as `FAILED`; after `FAILED` (or `TIMED_OUT`) it is ignored.
*   **Not covered**: a `FAILED` saga reached through `CompensationTimedOut` may leave the inventory reserved: the release was sent 1+3 times and never confirmed. Its status is identical to a clean `FAILED`, so only the Error log (reason `CompensationTimedOut`, with `sagaId`, `cartId`, `userId`) tells them apart. An operator must release the reservation by `sagaId` in Inventory by hand. Release idempotency (repeated `cmd.inventory.resource.release` for one `sagaId` is a no-op that re-confirms) is a requirement on the inventory provider.
*   **Order Management consumes the cancel**: `cmd.order.management.cancel` is routed to Order Management's queue `q.order.management` (binding in `scripts/rabbitmq/definitions.json`, so in docker compose the queue exists, and holds the command, from broker start even while the service is down; in the cluster only once the tmf-gitops topology has the queue and binding, tracked on `gap-002-order-management-chart`) and answered with `evt.order.management.cancelled {sagaId, orderId, result}` (`cancelled` / `already_cancelled` / `not_found`, the contract in `docs/interfaces/order-management.json`; the service's own behaviour is in `services/order-management/docs/ARCHITECTURE.md`). pocv still receives that command and the answers through its own `#` binding on `q.pocv.saga` and discards them in `RabbitMQHandler.HandleSagaEvent` (Debug log `POCV: ignoring message with unhandled routing key`, field `routing_key`): it has no handler for them, they are for audit and for the e2e test (Test8). A cancel for an order whose creation Order Management has not yet processed cannot happen: the command is only queued after `evt.order.management.created`. `cmd.payment.void` is consumed by `services/account-payment` (queue `q.account.payment.saga`, bindings in `scripts/rabbitmq/definitions.json`), which voids the stored payment and remembers the voided saga id; the opt-in stand-in `mock-billing` (compose profile `mock-billing`, with account-payment's `SAGA_PAYMENT_CONSUMER=false`) keeps its authorisations in memory (a void for an authorisation made before a restart is answered `not_authorized`).

## 7. Technology Stack
*   **Language**: Go 1.24+
*   **Database**: PostgreSQL 16+ (GORM for queries; schema owned by golang-migrate)
    *   The SQL in `internal/infrastructure/postgres/migrations/` is embedded in the binary (`go:embed`) and applied at startup by `app.Run` (`DATABASE_URL` must be a `postgres://` URL). `gorm.AutoMigrate` is not used.
    *   Existing databases created by the former AutoMigrate are adopted automatically: migrations 000001, 000003 and 000004 are idempotent over the tables AutoMigrate made, 000002 adds the audit schema and trigger.
    *   Down migrations are best-effort and explicit: a down file exists for every version, reversible ones (000002 trigger, 000004 column types, 000005 foreign key) undo the change, and the destructive ones (000001 would drop the tables, 000003 cannot restore per-cart uniqueness once a cart has several sagas) raise `irreversible` and change nothing. Restore from a backup instead. The service only ever runs Up.
    *   000005 adds the `saga_aliases.saga_id` foreign key that only fresh databases had, deleting orphan aliases (their saga is gone, so they already resolved to nothing). Remaining known difference between fresh and adopted databases: `varchar(50)`/SQL timestamp defaults vs gorm `text`; constraints and indexes are identical (tested).
    *   Migration 000009 recreates `idx_saga_instances_pending_updated` with `DROP INDEX` / `CREATE INDEX` in one golang-migrate run. `CREATE INDEX CONCURRENTLY` cannot run inside the implicit multi-statement transaction, so the build holds a write lock on `saga_instances`. This is acceptable at the current table size; for a large table, split the drop and a `CONCURRENTLY` create into separate migration files.
    *   Dirty state: if a migration fails half-way, `schema_migrations.dirty` is set and the service refuses to start (`Dirty database version N`). Repair the schema by hand, then `migrate force N-1` (or `UPDATE schema_migrations SET dirty=false, version=N-1`) and restart.
    *   Dirty state after a refused (irreversible) down: golang-migrate records the target version as dirty *before* it runs a down file, so `migrate down`/`steps -1` past an irreversible migration N fails with `irreversible` and leaves `schema_migrations` at version N-1 `dirty=true` (e.g. refusing 000003 leaves `2`/dirty) while the schema and data are untouched (still at N). This cannot be avoided: the dirty flag is set by golang-migrate, not by the down file, and making the down a no-op would silently claim a rollback that did not happen. The failed-up guidance above (`force N-1`) does not apply here; the correct recovery is `migrate force N` (e.g. `force 3`), the version actually applied, which restores a clean state; then restart. Pinned by `TestMigrate_IrreversibleDownRecovery`.
*   **Broker**: RabbitMQ (AMQP 0.9.1)
*   **Serialization**: JSON
