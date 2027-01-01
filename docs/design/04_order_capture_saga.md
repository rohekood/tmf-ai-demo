# Design 04: Order Capture Saga (POCV Implementation)

## 1. Overview
The Checkout process is a **Distributed Transaction** spanning Inventory, Billing, and Ordering. We implement this using the **Saga Pattern** (Orchestration). The `pocv-service` acts as the Saga Orchestrator.

## 2. The Saga Flow
Order Management is a real service (`services/order-management`, task `gap-002-order-management-step`, see `docs/ANALYSIS.md` s.2.6), so the Order Mgmt participant below is delivered, not a mock. Inventory is provided by `services/resource-allocation` as a **checkout capacity check** (task `gap-025-checkout-capacity-hold`, section 2a): it holds nothing, and the real per-RFS allocation is not a saga step. `mock-inventory` no longer answers the saga; it only answers the qualification capacity query. Billing is the real `services/account-payment` (task `gap-025-account-payment-saga-payment-step`, section 4.2a); the stand-in `mock-billing` stays as an opt-in replacement (compose profile `mock-billing`). Real services are targets in the same table.

**Goal**: Create Order AND Reserve Port AND Charge Credit Card.

```mermaid
sequenceDiagram
    participant POCV as Saga Orchestrator
    participant Inv as Inventory Svc
    participant Bill as Billing Svc
    participant POM as Order Mgmt (services/order-management, TMF622)
    
    Note over POCV: 1. Start Saga
    POCV->>Inv: cmd.inventory.resource.reserve (Port)
    
    alt Reservation Success
        Inv-->>POCV: evt.inventory.resource.reserved
        POCV->>Bill: cmd.payment.transaction.authorize (CreditCard)
        
        alt Payment Success
            Bill-->>POCV: evt.payment.transaction.authorized
            POCV->>POM: cmd.order.management.create (cart + sagaId)
            POM-->>POCV: evt.order.management.created {sagaId, orderId}
            Note over POCV: Saga Complete
        else Payment Failed
            Bill-->>POCV: evt.payment.transaction.declined
            Note over POCV: Compensating Transaction
            POCV->>Inv: cmd.inventory.resource.release (Undo Reserve)
            Inv-->>POCV: evt.inventory.resource.released
            Note over POCV: Saga FAILED
        end
        
    else Reservation Failed
        Inv-->>POCV: evt.inventory.resource.failed
        Note over POCV: Saga Aborted
    end
```

### 2a. Resource allocation is fulfilment, not a saga step (decision, gap-025-resource-allocation-saga)
The ports, VLAN id and ONT of the order are allocated **after** the saga, by Service Ordering: when Order Decomposition's service order is stored, one `cmd.resource.order.create` per RFS item goes to Resource Allocation and its `evt.resource.order.completed|failed` completes or fails the service order (`services/service-ordering/docs/ARCHITECTURE.md` s.9). Why not `cmd.inventory.resource.reserve`: there is no RFS at checkout (the decomposition runs on the completed order), and an allocation that waits for a contended pool (up to 83.5s per delivery) would time the INVENTORY step out and need late-reply compensation. Consequences for this flow: the compensation of section 4.3 releases only the checkout hold, a payment failure never has anything allocated, and an allocation that fails after payment is a service order `failed` (fallout, not a saga compensation: the saga is `COMPLETED`).

**The checkout answer is a capacity check, not a hold (decision, `gap-025-checkout-capacity-hold`).** `services/resource-allocation` consumes `cmd.inventory.resource.reserve` and `.release` from `q.resource.checkout` (bound to `ex.domain.order`) and answers on `ex.domain.order`: `evt.inventory.resource.reserved` when the pools of an access service (`RS_PORT`, `RS_VLAN`, `RS_ONT`) each have a free resource, `evt.inventory.resource.failed` (`reason` `InsufficientCapacity`, `resourceSpecifications` naming the empty pools) when one has none, so a checkout against an exhausted pool is refused at the INVENTORY step, before any payment is asked for (the saga ends `FAILED`, `INVENTORY_UNAVAILABLE`, nothing to release). Consequences for this flow:
*   **The answer never waits on a contended pool.** The check is one unlocked read of the pool counts (MVCC: a concurrent allocation's uncommitted lock is not waited for), so the 83.5s per-delivery worst case of the allocation path (`services/resource-allocation/docs/ARCHITECTURE.md` section 3) does not apply: the INVENTORY step is answered in milliseconds and cannot hit `SAGA_TIMEOUT` because of a contended pool.
*   **Timeout and late reply (section 4.4).** If the provider is down or backlogged past `SAGA_TIMEOUT`, the timeout queues `cmd.inventory.resource.release` as for any provider; a late `evt.inventory.resource.reserved` is covered by that release (a no-op confirmed, nothing was held) and queues no payment command, a late `.failed` leaves nothing behind. No new compensation exists, because nothing is held.
*   **Idempotency by `sagaId`.** The verdict is a pure function of the pools and the reply carries the `sagaId`: a redelivered reserve is answered again and the saga ignores a reply it no longer waits for (section 5), a repeated or unknown `release` is confirmed every time (section 4.3). A reply that cannot be published is retried (3 re-attempts, then `q.resource.checkout.dlq`), and the saga timeout covers a command never answered.
*   **Overbooking is accepted and bounded.** Nothing is held between the check and the allocation (payment, order, decomposition, service order), so two checkouts can both pass for the last resource; the second one's service order fails at allocation (fallout, section 2a), exactly as before, and the pools' guarantees (no double allocation) are untouched. The cart names offerings, not RFS, so the check asks for one free resource of each pool of the plan whatever the cart holds. **Rejected: a soft hold** (a held state keyed by `sagaId`, consumed by the later allocation and released on timeout or on `cmd.inventory.resource.release`): the allocation is keyed by `<service order id>:<item id>`, and no id links a saga to its service order's RFS items without changing pocv, order management, decomposition and service ordering; the number of resources to hold is unknown at checkout (the RFS are derived later from the catalog); and a hold has to expire, so the window it closes reopens whenever payment and fulfilment take longer than the hold. It stays the follow-up if the owner finds overbooking unacceptable.

## 3. POCV State Machine (Persistent)
The Saga State must be persisted to DB to survive crashes.

**Table: `saga_instances`**
| ID | CurrentStep | State | Payload | UpdatedAt |
| :--- | :--- | :--- | :--- | :--- |
| `SAGA_1` | `INVENTORY` | `PENDING` | `{cartId: "123"}` | 10:00:01 |

### 3.0 Saga Identity
The **BFF owns the saga id**. `POST /api/orders/checkout` generates a UUID, returns it immediately (202, before POCV has processed anything) and publishes it as `sagaId` in `cmd.order.checkout.submit`. POCV validates it as a UUID (a malformed id is logged and the command dropped, not retried) and adopts it as `saga_instances.id` (it only generates one itself when the command carries none). The status query `query.pocv.saga.get` takes `{"sagaId": "<id>"}`, the same key and value, so `GET /api/orders/saga/{sagaId}` resolves the saga that was started. An unknown id is answered `{"error":"saga not found"}`, which the BFF maps to HTTP 404 (the UI retries 404s for a while, because the first poll can race the command).

**One active saga per cart.** The cart id is the idempotency key among *non-terminal* sagas (`PENDING`, `IN_PROGRESS`, `COMPENSATING`; `COMPLETED`, `FAILED` and `TIMED_OUT` are terminal); this is enforced by a partial unique index on `saga_instances(cart_id) WHERE status NOT IN ('COMPLETED','FAILED','TIMED_OUT')`.
- *Repeat checkout while a saga is active* (double click, second Place Order): no new saga is started. POCV records the incoming `sagaId` in `saga_aliases (alias_id -> saga_id)`, and `query.pocv.saga.get` resolves an alias to the running saga, so every id the BFF returned polls the same saga. The same applies if two commands race and the loser hits the unique index.
- *Repeat checkout after the saga is terminal* (`COMPLETED` or `FAILED`): the finished saga no longer holds the cart, so a new saga starts under the new id; the old id keeps resolving to the old saga.
- *Redelivery* of a command whose `sagaId` already exists is a no-op.

### 3.1 Step Transitions
1.  **Event Received**: `evt.inventory.resource.reserved`.
2.  **Load Saga**: Find `SAGA_1` where `state=PENDING`.
3.  **Update State**: Set `CurrentStep=PAYMENT`.
4.  **Emit Command**: Publish `cmd.payment.transaction.authorize`.
5.  **Save**: Commit DB.

## 4. Topics & Payloads

### 4.1 Inventory Reservation (the checkout capacity check)
**Command**: `cmd.inventory.resource.reserve` (answered by `services/resource-allocation`, section 2a; replies `evt.inventory.resource.reserved` `{"orderId": "SAGA_1"}` or `evt.inventory.resource.failed` `{"orderId": "SAGA_1", "reason": "InsufficientCapacity", "resourceSpecifications": ["RS_ONT"]}`, `docs/interfaces/inventory.json`)
```json
{
  "sagaId": "SAGA_1",
  "items": [{"offeringId": "OFF_1", "quantity": 1}]
}
```

### 4.2 Payment Auth
**Command**: `cmd.payment.transaction.authorize`
```json
{
  "sagaId": "SAGA_1",
  "amount": {"value": 100.00, "currency": "EUR"},
  "paymentMethodToken": "tok_mock_visa_4242_1a2b3c4d",
  "description": "Checkout of cart CART_1",
  "customerId": "CUST_1"
}
```
`paymentMethodToken` is the provider token of the customer's payment method: the checkout page's hosted capture issues it (the mock capture issues `tok_mock_*` test tokens), the BFF validates it and sends it in `cmd.order.checkout.submit`, and the saga keeps it beside (not in) the cart snapshot until it builds this command. It is sent for every amount above 0; a free cart sends none. There is no placeholder: a checkout with no usable token fails the PAYMENT step as `PAYMENT_NOT_ATTEMPTED` with `declineReason` `PaymentMethodMissing` or `PaymentMethodInvalid`, nothing is captured and the inventory is released. A quote handover (section 4.2b) has no token: a quote with something to pay now fails this way too (follow-up `real-payment-method-tokenization-followups`). `customerId` is the customer of the cart snapshot (the saga's own customer column when the snapshot has none; omitted when neither is known). `amount.value` is sent in whole cents.

### 4.2a The payment provider: Account Payment (decision, gap-025-account-payment-saga-payment-step)
The PAYMENT step is answered by `services/account-payment` instead of `mock-billing`. **The saga's contract does not change** apart from the optional `customerId` field above: the same `cmd.payment.transaction.authorize` / `cmd.payment.void` commands on `ex.domain.order` and the same `evt.payment.transaction.authorized` / `.declined` / `evt.payment.voided` replies (`docs/interfaces/billing.json`).

*   **How the saga reaches it: a RabbitMQ adapter in account-payment, not a REST call from pocv.** Account Payment consumes the two commands from its own queue `q.account.payment.saga` (bound to `ex.domain.order`) and publishes the replies to the same exchange. Rejected: *a REST call from pocv's outbox worker* (it would need an HTTP client, a second delivery path next to the outbox's publish, a retry/timeout policy of its own, and a new reply path: the saga is driven by reply events, so the worker would have to turn the HTTP answer into an event; it also couples pocv to a service URL and to the API's lack of authentication); *replacing the commands by REST in the saga's contract* (a contract change for every provider, and the late-reply compensation of section 4.4 depends on the command/reply pair). The adapter keeps pocv's asynchronous, outbox-driven style unchanged: pocv code changes only by the `customerId` field and cent rounding.
*   **The saga id is the idempotency key.** The adapter captures with `Idempotency-Key = sagaId` against the customer's billing account, so a redelivered or republished command gets the stored answer and the gateway is asked once. There is no outbox in Account Payment: the payment is stored before the reply is published, a reply that fails to publish makes the command retry, and the retry answers again from the stored payment.
*   **Decline.** A refusal is a stored result and an `evt.payment.transaction.declined` with a reason (the gateway's, or `InvalidAmount`, `InvalidRequest`, `BillingAccountNotFound`, `BillingAccountNotActive`, `SagaVoided`, `IdempotencyKeyReused`; list in `billing.json`). The saga takes its existing decline path (section 2: release the inventory, `FAILED`) and records the reason as the saga's `declineReason` (section 7, "Why a payment was declined"); the failure code stays `PAYMENT_FAILED`. **A customer without a billing account is declined `BillingAccountNotFound`**: accounts are created from `evt.customer.created` (with a backfill of existing customers, `gap-025-account-payment-customer-created-consumer`), so this means the customer predates the service and the backfill, or the event is lost.
*   **Void compensation maps to a void of the captured payment.** `cmd.payment.void` (section 4.4) voids the payment stored under the saga id (`done` -> `voided`; the mock gateway gives the money back) and is answered `voided`, `already_voided` or `not_authorized`, as `billing.json` already required. Account Payment also *remembers* every voided saga id and runs void and authorisation of one saga under one lock: **an authorisation processed after the void is declined `SagaVoided` and captures nothing**, so a void that overtakes its authorise (the case section 4.4 had to leave to the late reply reaching pocv) cannot leave money captured, in either order and across replicas. There is no REST void: the API is unauthenticated.
*   **Timeout and late reply** keep their documented behaviour (sections 4.4 and 6): the commands and the saga's handling of replies are untouched; if Account Payment is down the command waits in its queue (the queue is provisioned with the broker) and the saga times out as before; the void queued with the timeout is behind the authorise in the same queue, so it is handled in that order.
*   **Amount.** Unchanged: the recurring gross only. The one-time fee is not added; whether it joins the first payment or is a payment of its own is the open question of `gap-008-onetime-fee-payment`. Either answer fits: it is one more command carrying its own amount (the saga id would then be combined with a payment kind for the key), or a larger `amount.value` in this one. Credit-exempt customers in a currency without limits are an owner question unrelated to payment and are not touched here.
*   **Zero.** A free cart (`amount.value` 0) is authorised without a capture or a billing account (transactionId `free-<sagaId>`), as `mock-billing` authorised it; a missing or negative amount is declined `InvalidAmount`.
*   **mock-billing** is kept (its code, tests, chart and the e2e tests) but is no longer part of the default compose stack: it runs under the profile `mock-billing`, with `SAGA_PAYMENT_CONSUMER=false` on account-payment so only one provider answers. Its bindings were removed from `scripts/rabbitmq/definitions.json` (it binds its own keys when it starts); the cluster (tmf-gitops, on hold) still runs the mock chart and needs the new queue `q.account.payment.saga` and its bindings in its RabbitMQ topology before account-payment's saga consumer is enabled there.

**One-time fee** (`gap-008-onetime-fee-order`). The cart POCV loads (`query.cart.session.get`) may carry an install fee as a `oneTime` entry of `cartTotalPrice` and of an item's `itemPrice` (`docs/interfaces/shopping-cart.json`; VAT applies, no tier discount or campaigns). POCV keeps the cart as the saga's payload and forwards it unchanged: the items (with `itemPrice`) in `cmd.inventory.resource.reserve`, the whole cart in `cmd.order.management.create` / `.hold`, where Order Management stores it and serves it as the TMF622 `orderTotalPrice` and item `itemPrice`. The payment command above is **unchanged**: `amount` is still the cart's recurring gross (`totalPriceAmount`), the fee is not included; charging it once with the first bill is `gap-008-onetime-fee-payment`. A quote handover does not carry the fee yet (`gap-008-onetime-fee-quote-pocv-handover`).

### 4.3 Compensation (Undo)
If Payment fails, we must undo the Inventory reservation.
**Command**: `cmd.inventory.resource.release`
```json
{
  "sagaId": "SAGA_1",
  "reason": "PaymentDeclined"
}
```
The saga stays `COMPENSATING` until Inventory confirms with **`evt.inventory.resource.released`** (`{"sagaId": "SAGA_1"}`); POCV then sets it `FAILED`. A confirmation for a saga that is not `COMPENSATING` (redelivery, unknown id) is ignored.

**Reservation key**: the release command names no resource. The Inventory provider keys every reservation by `sagaId` (the reserve command carries the same `sagaId`), so `sagaId` alone identifies what to release. A provider that needs its own reservation id must add it to `evt.inventory.resource.reserved` and `cmd.inventory.resource.release` (a contract change) before it is integrated.

**Provider requirement (release idempotency)**: the release must be idempotent. A repeated `cmd.inventory.resource.release` for the same `sagaId` (a monitor re-send, see section 6, or a redelivery) must be a no-op that still re-confirms with `evt.inventory.resource.released`; a release for a `sagaId` with no reservation is also confirmed. A provider that rejects or silently drops a repeat leaves the saga to end `FAILED` via `CompensationTimedOut` with the inventory possibly still held. Also stated in `docs/interfaces/inventory.json`.

**Failure visibility**: every saga status change, including a saga that ends `FAILED` (inventory failed, or compensation confirmed, or the compensation limit reached), `TIMED_OUT` and `COMPLETED`, queues `evt.order.saga.status.changed` in the same transaction as the state change (payload `sagaId`, `cartId`, `status`, `currentStep`, and `orderId` once known). No dedicated saga-failed event exists: the status event carries the `FAILED` status, the BFF forwards it to the user's `/ws/events` stream and the UI refetches the saga on an event for its `sagaId`. Polling the saga status (`GET` saga by id, which reads the persisted `status`) stays as the fallback and the only mechanism for anonymous users.

### 4.4 Compensation of a late success (after TIMED_OUT)
A provider can still succeed after the saga gave up. The timeout releases the inventory and, for a saga in `PAYMENT` or `ORDER_CREATION`, voids the payment; a late order creation would still leave an order behind, and a late payment authorisation a payment, so pocv compensates each when the reply arrives (the saga stays `TIMED_OUT`):

```mermaid
sequenceDiagram
    participant POCV as Saga Orchestrator (TIMED_OUT saga)
    participant POM as Order Mgmt
    participant Bill as Billing
    POM-->>POCV: evt.order.management.created {sagaId, orderId}
    POCV->>POM: cmd.order.management.cancel {sagaId, orderId, reason: SagaTimedOut}
    POM-->>POCV: evt.order.management.cancelled {sagaId, orderId, customerId, result} (no pocv handler; discarded)
    Bill-->>POCV: evt.payment.transaction.authorized {sagaId}
    POCV->>Bill: cmd.payment.void {sagaId, reason: SagaTimedOut}
    Bill-->>POCV: evt.payment.voided {sagaId, result} (no pocv handler; discarded)
```

The command is queued through the outbox in the same transaction (under the saga's row lock) as the ignored reply; it carries the saga's `X-User-ID` and is never skipped by the outbox stale-command guard (the guard covers only the forward step commands; the compensation commands are a separate, never-guarded set). Contracts and provider idempotency requirements: `docs/interfaces/order-management.json` and `docs/interfaces/billing.json`.
*   **Order cancel idempotency**: cancelling an order that is already cancelled, or an unknown `orderId`, is a no-op that is still answered (`evt.order.management.cancelled` with `result` `already_cancelled` / `not_found`). The unknown id is not remembered: the command is only queued after the creation reply, so it cannot overtake the creation.
*   **Payment void idempotency**: a repeated void, or a void for a `sagaId` that has no authorisation (never authorised, declined), is a no-op that is still answered (`evt.payment.voided` with `result` `already_voided` / `not_authorized`). The authorisation is keyed by `sagaId`, so the command carries no other reference. Account Payment additionally declines (`SagaVoided`) an authorisation that is processed after the void (section 4.2a).
*   **Redelivery**: a redelivered late reply queues the command again; the provider-side idempotency makes that harmless.
*   **No compensation needed**: a late `evt.inventory.resource.failed`, `evt.payment.transaction.declined` or `released` leaves nothing behind. A late `evt.inventory.resource.reserved` is covered by the release queued at the timeout (whatever the step) and by the outbox stale guard for a reserve that was never published; it queues no payment command.
*   **Timeout void**: the timeout itself also queues `cmd.payment.void` (same payload) with the inventory release, in the same transaction, when the saga timed out in `PAYMENT` or `ORDER_CREATION`, so a payment authorised before Order Management went silent is not left behind. A void processed before the authorize landed is answered `not_authorized` (a no-op) and the authorisation that lands afterwards is voided only if its late `evt.payment.transaction.authorized` reply reaches pocv (if that reply is lost it stays authorised, no worse than before the timeout void existed; the overtake needs an authorize claimed by another outbox replica before the timeout committed and published after the void, about one publish wide); a late authorisation after a successful timeout void is voided again and answered `already_voided`.
*   **Delivery**: Order Management (`services/order-management`) consumes `cmd.order.management.cancel` from the same queue as the create, `q.order.management`, bound in `scripts/rabbitmq/definitions.json`. The queue is provisioned with the broker, not by the service, so a cancel queued while the service is down is held until it starts (no reconciliation of `TIMED_OUT` sagas is needed). This holds for docker compose; in the cluster only once the tmf-gitops RabbitMQ topology carries `q.order.management` and its cancel binding (tracked on `gap-002-order-management-chart`), until then pocv's `#` queue is the only consumer and discards the cancel. pocv also receives the cancel and the `evt.*` confirmations through `q.pocv.saga`'s `#` binding and discards them (Debug log, no `WithMandatory`).

## 5. Idempotency
Because RabbitMQ guarantees "At Least Once" delivery, the Orchestrator might receive `evt.inventory.resource.reserved` twice.
*   **Requirement**: All Saga event handlers must be idempotent.
*   **Implementation**: "If Saga is already in step `PAYMENT`, ignore the duplicate `evt.inventory.resource.reserved`."
*   **Guards**: every forward reply is applied only while the saga is waiting for it: pending (`PENDING`/`IN_PROGRESS`) and at the step that sent the command (`evt.inventory.resource.reserved` and `.failed` at `INVENTORY`, `evt.payment.transaction.authorized` and `.declined` at `PAYMENT`, `evt.order.management.created` at `ORDER_CREATION`). A redelivery, or a reply that arrives after the saga was failed, completed or moved to `COMPENSATING`, is ignored under the lock: nothing is written, no command or status event is queued (so a late `reserved` or `authorized` after `FAILED` cannot queue a payment or order command, and a late `declined` after `FAILED` or while `COMPENSATING` cannot move the saga back or queue a second `cmd.inventory.resource.release`). An ignored `reserved`, `declined` or `failed` reply is logged at Warn; an ignored `created` reply is Warn for an already `COMPLETED` saga (it consumed both replies to get there, so this is an at-least-once redelivery) and Error for every other saga (`FAILED`, `COMPENSATING`, or still pending but not at `ORDER_CREATION`, e.g. at `PAYMENT`): an order exists that the saga does not account for; an ignored `authorized` reply is Warn for a `COMPLETED` saga and for a still pending saga (a redelivery that already moved on), and Error for a `FAILED` or `COMPENSATING` saga (a payment is held that the saga does not account for). Those Errors are for an operator: nothing is compensated for them. A reply for a `TIMED_OUT` saga is filtered before these guards and, for a late `authorized` or `created`, compensated (section 4.4, section 6). `evt.inventory.resource.released` is guarded by status `COMPENSATING` (section 4). A lost `released` confirmation is covered by the monitor's release re-send (section 6), not by redelivery of `declined`.
*   **Concurrency**: replies are consumed concurrently, so every handler runs in one transaction that reads the saga with `SELECT ... FOR UPDATE`, writes the new state and its outbox events, then commits. A concurrent duplicate waits for the lock and then takes the idempotent branch above.

## 6. Timeouts
If a Saga stays pending (`PENDING` or `IN_PROGRESS`, i.e. waiting for a reply) for > 5 minutes (`SAGA_TIMEOUT`, e.g., Inventory never replies), a **Saga Monitor** background job will:
1.  Mark Saga as `TIMED_OUT`.
2.  Queue the compensating command (Release Inventory; the reservation outcome is unknown while the reply is missing, so it is sent whatever the step) and emit `evt.order.saga.status.changed`.
3.  Notify the user via the WebSocket (the status-changed event); email is not implemented.

A `COMPENSATING` saga (payment declined, release sent) whose `evt.inventory.resource.released` does not arrive within `SAGA_TIMEOUT` is handled by the same monitor under the same row lock:
1.  While `compensation_attempts` < `SAGA_COMPENSATION_MAX_ATTEMPTS` (default `3`), re-send `cmd.inventory.resource.release` (reason `CompensationRetry`), increment `compensation_attempts` and bump `updated_at` in one transaction, so the next attempt waits a full timeout. The first send is not counted.
2.  At the limit, set the saga `FAILED` and queue `evt.order.saga.status.changed` (frees the cart slot, updates the UI). This is logged at Error with reason `CompensationTimedOut` and the saga, cart and user ids: the inventory release is unconfirmed, so **inventory may still be held**, and the saga status alone does not distinguish it from a clean `FAILED`. An operator releases by `sagaId`.

**Late replies**: `TIMED_OUT` is terminal, so any reply for a `TIMED_OUT` saga is handled under the lock and cannot revive it (the saga row is not changed). A late `evt.order.management.created` queues `cmd.order.management.cancel` and a late payment authorisation queues `cmd.payment.void`, in the same transaction (section 4.4), each logged at Info; other late replies leave nothing behind and are logged at Warn. A late `released` reply is ignored after `FAILED` or `TIMED_OUT`, and completes a still-`COMPENSATING` saga as `FAILED`.

## 7. Credit referral: the held order (gap-025-credit-referral-review)
Owner decision (2026-12-24, the TMF622 way): a checkout whose credit check is **referred** is neither refused nor
decided by the saga. Its order is created in TMF622 state `held`, and an operator's review resumes it (the order goes
`inProgress` and the saga carries on) or rejects it (the order is `rejected`, the saga `FAILED`). Declined checkouts
are still refused with 422 before any saga exists; approved ones run the saga above unchanged.

**Where the referral is decided.** By whoever calls Credit Check, which keeps the pre-check out of the saga for a cart
checkout: the BFF's pre-check (`credit_precheck.go`) answers a referral by *not* refusing: it adds
`creditReferral: {reasons: [...]}` to `cmd.order.checkout.submit` (a client-supplied one is dropped, so only Credit
Check can cause a hold, and a hold can never be removed by a message) and returns 202. POCV's accepted-quote handover
calls Credit Check itself and starts the same held saga for a referred customer instead of the `CREDIT_REFERRED`
refusal it used to record. A held order must exist, so the referral has to reach order creation; stopping at the BFF
422 could not do that.

**The held-order saga.** Nothing is reserved or charged before a person has reviewed the customer, so a referred saga
starts with the order, not the inventory:

```mermaid
sequenceDiagram
    participant POCV as Saga Orchestrator
    participant POM as Order Mgmt (TMF622)
    participant Op as Operator (scripts/review-held-order.sh)
    participant Inv as Inventory Svc
    participant Bill as Billing Svc

    Note over POCV: start: IN_PROGRESS at ORDER_HOLD
    POCV->>POM: cmd.order.management.hold (cart + sagaId + creditReferral)
    POM-->>POCV: evt.order.management.held {sagaId, orderId, customerId, reasons}  (order: acknowledged -> held)
    Note over POCV: HELD (waits for a person: reminder after ~4 working hours, rejected as expired after ~3 days)
    Op->>POM: cmd.order.management.review {orderId, decision}
    POM-->>POCV: evt.order.management.reviewed {sagaId, orderId, customerId, decision, result}
    alt approved
        Note over POM: held -> inProgress
        Note over POCV: IN_PROGRESS at INVENTORY (resume)
        POCV->>Inv: cmd.inventory.resource.reserve
        Inv-->>POCV: evt.inventory.resource.reserved
        POCV->>Bill: cmd.payment.transaction.authorize
        Bill-->>POCV: evt.payment.transaction.authorized
        Note over POCV: COMPLETED (the order exists: no create). Order Mgmt completes it (inProgress -> completed)
    else rejected
        Note over POM: held -> rejected (terminal)
        Note over POCV: FAILED, reason CREDIT_REVIEW_REJECTED, or CREDIT_REVIEW_EXPIRED when the monitor rejected it (nothing to compensate)
    end
```

*   **States.** Saga: new step `ORDER_HOLD` and new status `HELD`. `HELD` is not terminal (the cart's single active slot stays
    taken, so a repeat checkout folds into the held saga as an alias and the customer sees the same held order), not
    pending and not monitored: it waits for a person, so the saga monitor (section 6) never times it out as it does a pending saga; its own review SLA applies instead ("Review SLA" below). Order:
    `acknowledged -> held` when stored (one transaction; the row is stored `held`), `held -> inProgress` on approval,
    `held -> rejected` on rejection, `inProgress -> completed` when the saga completes, `cancelled` by the compensation
    commands below. `held`, `inProgress` and `rejected` are new in `docs/interfaces/order-management.json`.
*   **Resuming without re-running completed steps.** The only step done before the hold is the order. The approval
    moves the saga out of `HELD` only (a repeated or late answer finds it elsewhere and is ignored), to `INVENTORY`;
    because the saga already records the order (`orderId`, set by the held reply), `evt.payment.transaction.authorized`
    completes it directly instead of sending `cmd.order.management.create`. No order is created twice and the order id the
    customer saw while it was held is the one that completes.
*   **Compensation after the resume.** The order is `inProgress` while the later steps run, so a payment decline, an
    inventory failure or a timeout of a resumed saga also queues `cmd.order.management.cancel` for it (reasons
    `PaymentDeclined`, `InventoryFailed`, `SagaTimedOut`), next to the existing inventory release and payment void. An
    ordinary saga records its order only when it completes, so it never queues this.
*   **Idempotency.** `cmd.order.management.hold` is idempotent per `sagaId` like `create` (a redelivery repeats the reply with
    the first order's id) and is covered by the stale-command guard (published only while its saga waits at
    `ORDER_HOLD`). The review is idempotent in Order Management under the order's row lock: the first decision moves the
    order (`result: applied`), the same decision again changes nothing and is answered `already_applied` (so a lost answer
    is recovered by repeating the command), and the opposite decision, or one for an order that was never held, is a
    `conflict` that changes nothing. POCV acts on `applied`, `already_applied` and `conflict`, and only for a saga that is
    `HELD` on that very order, so concurrent or repeated reviews cannot move a saga twice. A `conflict` means the order is no
    longer held and no review can resume the saga, so it ends `FAILED` with reason `CREDIT_REVIEW_CONFLICT` (no
    compensation: the order is settled in Order Management), which frees the cart's active slot. A late `held` reply for a `TIMED_OUT`
    saga (the hold step is pending and subject to the 5-minute timeout) cancels the late order, like a late `created`.
*   **Events.** The saga keeps `evt.order.saga.status.changed` (status `HELD` with `orderId`; `FAILED` with `reason`
    `CREDIT_REVIEW_REJECTED`, `CREDIT_REVIEW_EXPIRED` or `CREDIT_REVIEW_CONFLICT`): the BFF forwards it over `/ws/events` and the checkout page follows it. Order Management
    emits `evt.order.management.held` and `evt.order.management.reviewed` (it has no state-change event of its own; the
    existing per-transition names are kept: `created`, `cancelled`, `completed`). Fulfilment after the saga is separate: the service order's state is recorded on the order (`fulfilment`, `evt.order.management.fulfilment.changed`) and never changes the order's own `completed`, which triggers the decomposition (`services/order-management/docs/ARCHITECTURE.md` s.1.4).
*   **Who decides, and how.** An operator, with `scripts/review-held-order.sh <orderId> approve|reject [--reason]`, which
    publishes `cmd.order.management.review` through the broker's management API (broker access is the operator's
    credential, like the psql access of `scripts/seed/seed-credit-history.sh`). There is deliberately no HTTP endpoint:
    the backends do not validate the caller's JWT yet (`gap-010-backend-scope-enforcement`), so an approval endpoint could not
    tell an operator from a customer. The authenticated endpoint is the follow-up `gap-025-credit-referral-review-api`.
*   **What the customer sees.** The checkout is accepted (202) and the order status page shows the saga as `HELD`:
    "Your order is under review", the reasons in plain words and the held order's id, refreshed by the saga's status events
    over `/ws/events` (polling is the fallback). On approval it continues like any order to the confirmation page; on
    rejection it says the order was not approved after review.
*   **Telling the operator.** When the saga becomes `HELD`, POCV writes a WARN log record with the message
    `Credit referral: order held, operator review needed` and the attributes `sagaId`, `orderId`, `customerId` and `reasons`
    (the credit reason codes). That line is the notification: match it in the log stack to alert. Without any alerting an
    operator finds held orders without the saga id in two ways: the log line above carries the `orderId`, and Order Management's
    list (`GET /tmf-api/productOrderingManagement/v4/productOrder`, paged; there is no `state` filter yet, so pick
    the entries with `state: held`; each carries a `note` with the reasons). Either way the operator decides
    with `scripts/review-held-order.sh <orderId> approve|reject`, or by resolving the order's Assurance credit review ticket with `resolutionCode` `approved` or `rejected` (Order Management applies the same review from `evt.troubleticket.resolved`, `services/order-management/docs/ARCHITECTURE.md` s.1.3.1). No notification event is published: nothing consumes one
    yet, and a log line costs no contract. The reminder and the expiry (Review SLA below) use the same channel.
*   **Review SLA (gap-025-credit-referral-review-sla).** A held order must not wait for a person forever: it holds the cart's single
    active slot and the customer's order. Owner policy (2026-12-26): remind the operator after about 4 working hours; reject
    automatically after about 3 days with the reason "review expired". The saga monitor (section 6, `TimeoutMonitor.ReviewTick`, same
    loop and interval) applies it to `HELD` sagas:
    *   **Clock.** Both thresholds count from the hold (the time of the `credit-review-held` history entry). *Working hours* are
        Monday to Friday, 09:00 to 17:00 in `Europe/Amsterdam`; public holidays are not known. The reminder is due once
        `CREDIT_REVIEW_REMINDER_AFTER` (default `4h`) of working time has passed (a hold on Friday 16:00 is due Monday 12:00; one on
        a Saturday counts from Monday 09:00). The expiry is plain wall-clock time, `CREDIT_REVIEW_EXPIRE_AFTER` (default `72h`),
        weekends included: "3 days" is a promise to the customer, not an operator workload. The hours and zone are
        `CREDIT_REVIEW_TIMEZONE`, `CREDIT_REVIEW_WORKDAY_START` and `CREDIT_REVIEW_WORKDAY_END` (`HH:MM`); an invalid value stops the
        service at startup.
    *   **Reminder.** One WARN log record, message `Credit referral: order held, review overdue` (`domain.OperatorReminderLogMessage`),
        with `sagaId`, `orderId`, `customerId`, `reasons`, `heldSince` and `expiresAt`: the same channel as the hold notification
        above. No event is published: nothing consumes one, and the RabbitMQ topology (`scripts/rabbitmq/definitions.json`) is shared
        and unchanged. It is marked once by the history entry `credit-review-reminded`, written in the transaction that logs it.
    *   **Expiry.** The monitor queues `cmd.order.management.review {orderId, decision: "rejected", reason: "review expired (ref <ref>)"}` through
        the outbox, the same command a person's rejection is, so Order Management rejects the order (held -> rejected), answers
        `evt.order.management.reviewed` and the saga ends exactly as for a person's rejection (cart slot freed, customer
        notified by customer-engagement), except that the answer carries the reason `review expired (ref <ref>)`, which POCV turns into history
        `credit-review-expired` and failure reason `CREDIT_REVIEW_EXPIRED` instead of `CREDIT_REVIEW_REJECTED`. The command carries no
        user header: Order Management audits it as the system, not as the customer. Order Management needs no change. The monitor
        itself does not move the saga: it stays `HELD` until the answer, so the one place that settles a decision is Order Management's
        row lock. The request is marked once by the history entry `credit-review-expiry-requested`.
        *Reserved reason.* The reason text alone does not make an answer the monitor's: the command carries `reason`
        `review expired (ref <ref>)`, where `<ref>` is a random value the monitor stores in the mark
        `credit-review-expiry-requested` (a re-send repeats it). POCV turns an answer into `credit-review-expired` /
        `CREDIT_REVIEW_EXPIRED` only when the saga carries the mark and the reason equals that text. An operator's own rejection,
        including `review-held-order.sh <orderId> reject --reason "review expired"`, cannot know the ref and ends the saga
        `CREDIT_REVIEW_REJECTED`, also when it races the monitor's command after the mark was written (TMF622: an operator's
        rejection and a system expiry are distinct state-change reasons). A mark without a ref (written before refs existed) matches nothing; migration `000014` removes such marks from HELD sagas so the monitor re-queues the expiry with a ref. Mixed-version window: a pod older than #1016 still running after `000014` can write a ref-less mark again; its answer ends `CREDIT_REVIEW_REJECTED` and the saga still reaches `FAILED`. The migration runs at the start of the new image, so the old pods are already draining; finish the rollout, and run the idempotent statement in `services/pocv/docs/RELEASE_NOTES.md` ("Re-running the cleanup") if an old pod is known to have written after it.
    *   **Idempotency, two replicas.** Each saga is re-read under `SELECT ... FOR UPDATE` and acted on only if still `HELD` and not
        yet marked; the mark is written in the same transaction as the log or the command. A second replica (or the next tick) waits
        for the lock, finds the mark and does nothing: one reminder, one rejection command, tested against real PostgreSQL with two
        monitors running concurrently.
    *   **No answer to the expiry.** The outbox delivers the command at least once and Order Management's review is idempotent, so a
        saga that is still `HELD` one hour (`DefaultExpiryResendAfter`) after the mark gets the command again (history
        `credit-review-expiry-resent`, WARN log `Credit referral: no answer to the expiry rejection, sending it again`), at most three
        times (`DefaultExpiryMaxResends`), each one hour after the last. When those got no answer either, the monitor writes one ERROR
        log `Credit referral: expiry rejection unanswered, saga stuck HELD` (`domain.OperatorExpiryStuckLogMessage`, history
        `credit-review-expiry-stuck`) and stops: alert on that message. The usual cause is a command Order Management dead-letters
        (an `orderId` it does not know). Manual recovery: find the saga by the log's `sagaId`/`orderId`; if the order exists in
        Order Management, decide it with `scripts/review-held-order.sh <orderId> approve|reject` (the answer resumes or fails the saga);
        if the order does not exist, fix the saga's `order_id` or fail the saga in the database after checking nothing was reserved or
        charged (a `HELD` saga has done neither), and free the cart's slot that way.
    *   **A person's decision racing the expiry.** Order Management applies whichever review reaches the order's row lock first; the
        other is answered `already_applied` (same decision) or `conflict` (opposite) and changes nothing. A person who approves before
        the expiry resumes the saga: the monitor then finds it no longer `HELD` and does nothing, and the expiry's `conflict` answer is
        ignored by the saga (it is not `HELD`). A person who rejects first fails the saga with `CREDIT_REVIEW_REJECTED`; the expiry's
        later `already_applied` answer is ignored. A person who approves after the expiry rejected the order gets a `conflict`
        answer (the saga is already `FAILED`, the order `rejected`): the customer must check out again.
    *   **Existing held orders.** The first tick after a deploy applies the policy to sagas that are already `HELD`: one held for more
        than 3 days is rejected at once. Tune the thresholds before deploying if that is not wanted.
*   **Why a saga FAILED.** `query.pocv.saga.get` (BFF `GET /api/orders/saga/{id}`) carries `failureReason` for a `FAILED`
    saga (`CREDIT_REVIEW_REJECTED`, `CREDIT_REVIEW_EXPIRED`, `CREDIT_REVIEW_CONFLICT`, `INVENTORY_UNAVAILABLE`, `PAYMENT_FAILED`, `PAYMENT_NOT_ATTEMPTED`, or the refusal reason
    of a quote handover), derived from the newest history entry that has a reason. `INVENTORY_UNAVAILABLE` is recorded when
    the provider reports the reservation failed; `PAYMENT_FAILED` when the payment was declined and `PAYMENT_NOT_ATTEMPTED` when
    it could not be attempted (an unusable cart total; no payment was sent), both recorded when the compensation starts. The
    `FAILED` event carries the reason both when the release is confirmed and when the compensation times out (the
    COMPENSATING event does not).
    These are stable codes only: any internal error text stays in the logs and the broker reply, never in the saga's
    customer-facing outcome. A `TIMED_OUT` saga carries no reason: its status already says so. The order
    status page reads the code (not the history) to say "not approved", "no longer under review", "an item is not
    available", "your payment could not be completed" or (no payment attempted) "we could not process your order"; any other failure keeps the generic message. The BFF answers
    only the customer the saga was started for (the caller's customer, resolved from the verified token, must equal
    `payload.customerId` of the saga's cart snapshot); another customer's saga, a saga whose snapshot names no customer and a caller
    with no customer yet all get 404, like an unknown id, so a saga id is not a capability to learn a credit outcome.
*   **Why a payment was declined.** `failureReason` stays the coarse stable `PAYMENT_FAILED` (a decline); the provider's
    decline code is a *separate* field, `declineReason`, so consumers of `failureReason` do not change and a new provider
    code never invents a new failure code. pocv reads `reason` of `evt.payment.transaction.declined`, keeps it in the
    history entry `payment-failed` (`{reason: PAYMENT_FAILED, declineReason}`) and the query returns it as `declineReason`
    for a `FAILED` saga (derived from the newest history entry that has one, like `failureReason`); the `FAILED` status
    event carries it as `detail.declineReason`. Only a code-shaped value (letters and digits, at most 64) is kept: a missing,
    empty or free-text reason leaves the saga `PAYMENT_FAILED` with no `declineReason`, and a saga that failed before this
    field existed reads the same. Codes of account-payment and mock-billing: `AmountAboveThreshold`, `PaymentMethodDeclined`,
    `InvalidAmount`, `InvalidRequest`, `BillingAccountNotFound`, `BillingAccountNotActive`, `SagaVoided`,
    `IdempotencyKeyReused` (docs/interfaces/billing.json). The order status page words the ones a customer can act on
    (above-limit order, method declined, no billing account, inactive account, invalid amount, order already cancelled) and
    gives the generic "payment could not be completed" text for `InvalidRequest`, `IdempotencyKeyReused` and any code it
    does not know. The text is neutral and shows only what the code says: never an account id, a threshold or a service
    name. The wording is a product call that the owner may adjust (the `DECLINE_TEXT` table in `OrderStatusPage.tsx`).
    The page polls every 3 s, so the BFF reuses the caller's resolved customer id for 30 s (in memory, at most 1024 entries,
    keyed by token subject plus verified email, never the raw token; only a found customer is cached). That cuts a poll from
    three RPCs (party search, customer lookup, saga query) to one; a customer that changes for a subject is picked up within
    the TTL, and a new subject, a changed email or an expired token (the middleware rejects it before the handler) never
    reuses another caller's entry. The token issuer is not in the key; that is safe because the uncached lookup uses the
    verified email alone (party search by email), so the cached value is a function of the email; if the lookup ever uses the
    subject, the issuer must join the key. A customer link that changed or was revoked is still honoured for up to 30 s on
    the status poll; the saga's own customer is compared on every poll, so a stale entry can only show a saga to the customer
    it was started for.
*   **Reaching the held order again.** The checkout page URL carries the saga id, but the customer does not need it: the
    cart is kept while the saga is `HELD` and holds the cart's single active slot, so "Proceed to Checkout" on the cart
    again folds into the held saga (an alias) and lands on the same status page showing `HELD` and the held order's id. No
    "my orders" list exists in the BFF (only `GET /api/me/orders/{id}` and `POST /api/me/orders/{id}/cancel`), and building one is a separate feature.
*   **Known limits.** No review expiry or SLA (a held order waits until decided: the business policy is an open question on
    `gap-025-credit-referral-review-sla`), no reviewer identity beyond the broker user.
