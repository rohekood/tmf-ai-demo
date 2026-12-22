# Design 04: Order Capture Saga (POCV Implementation)

## 1. Overview
The Checkout process is a **Distributed Transaction** spanning Inventory, Billing, and Ordering. We implement this using the **Saga Pattern** (Orchestration). The `pocv-service` acts as the Saga Orchestrator.

## 2. The Saga Flow
**Goal**: Create Order AND Reserve Port AND Charge Credit Card.

```mermaid
sequenceDiagram
    participant POCV as Saga Orchestrator
    participant Inv as Inventory Svc
    participant Bill as Billing Svc
    participant POM as Order Mgmt
    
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

### 4.1 Inventory Reservation
**Command**: `cmd.inventory.resource.reserve`
```json
{
  "sagaId": "SAGA_1",
  "resources": [{"type": "OLT_PORT", "location": "BERLIN"}]
}
```

### 4.2 Payment Auth
**Command**: `cmd.payment.transaction.authorize`
```json
{
  "sagaId": "SAGA_1",
  "amount": 100.00,
  "token": "tok_visa_123"
}
```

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

## 5. Idempotency
Because RabbitMQ guarantees "At Least Once" delivery, the Orchestrator might receive `evt.inventory.resource.reserved` twice.
*   **Requirement**: All Saga event handlers must be idempotent.
*   **Implementation**: "If Saga is already in step `PAYMENT`, ignore the duplicate `evt.inventory.resource.reserved`."
*   **Guards**: every forward reply is applied only while the saga is waiting for it: pending (`PENDING`/`IN_PROGRESS`) and at the step that sent the command (`evt.inventory.resource.reserved` and `.failed` at `INVENTORY`, `evt.payment.transaction.authorized` and `.declined` at `PAYMENT`, `evt.order.management.created` at `ORDER_CREATION`). A redelivery, or a reply that arrives after the saga was failed, completed or moved to `COMPENSATING`, is ignored under the lock: nothing is written, no command or status event is queued (so a late `reserved` or `authorized` after `FAILED` cannot queue a payment or order command, and a late `declined` after `FAILED` or while `COMPENSATING` cannot move the saga back or queue a second `cmd.inventory.resource.release`). An ignored `reserved`, `declined` or `failed` reply is logged at Warn; an ignored `created` reply is Warn for an already `COMPLETED` saga and Error otherwise (an order exists that the saga does not account for, as for a `TIMED_OUT` saga); an ignored `authorized` reply is Error when the saga is no longer pending (an authorised payment the saga does not account for) and Warn for a redelivery to a still pending saga that already moved on. A reply for a `TIMED_OUT` saga is filtered before these guards and logged the same way (late `authorized` and `created` at Error). `evt.inventory.resource.released` is guarded by status `COMPENSATING` (section 4). A lost `released` confirmation is covered by the monitor's release re-send (section 6), not by redelivery of `declined`.
*   **Concurrency**: replies are consumed concurrently, so every handler runs in one transaction that reads the saga with `SELECT ... FOR UPDATE`, writes the new state and its outbox events, then commits. A concurrent duplicate waits for the lock and then takes the idempotent branch above.

## 6. Timeouts
If a Saga stays pending (`PENDING` or `IN_PROGRESS`, i.e. waiting for a reply) for > 5 minutes (`SAGA_TIMEOUT`, e.g., Inventory never replies), a **Saga Monitor** background job will:
1.  Mark Saga as `TIMED_OUT`.
2.  Queue the compensating command (Release Inventory; the reservation outcome is unknown while the reply is missing, so it is sent whatever the step) and emit `evt.order.saga.status.changed`.
3.  Notify the user via the WebSocket (the status-changed event); email is not implemented.

A `COMPENSATING` saga (payment declined, release sent) whose `evt.inventory.resource.released` does not arrive within `SAGA_TIMEOUT` is handled by the same monitor under the same row lock:
1.  While `compensation_attempts` < `SAGA_COMPENSATION_MAX_ATTEMPTS` (default `3`), re-send `cmd.inventory.resource.release` (reason `CompensationRetry`), increment `compensation_attempts` and bump `updated_at` in one transaction, so the next attempt waits a full timeout. The first send is not counted.
2.  At the limit, set the saga `FAILED` and queue `evt.order.saga.status.changed` (frees the cart slot, updates the UI). This is logged at Error with reason `CompensationTimedOut` and the saga, cart and user ids: the inventory release is unconfirmed, so **inventory may still be held**, and the saga status alone does not distinguish it from a clean `FAILED`. An operator releases by `sagaId`.

**Late replies**: `TIMED_OUT` is terminal, so any reply for a `TIMED_OUT` saga is ignored under the lock and cannot revive it. A late `evt.order.management.created` or payment authorisation is logged at Error (an order or authorised payment that the timeout compensation does not undo; see task `gap-005-late-success-compensation`), other late replies at Warn. A late `released` reply is ignored after `FAILED` or `TIMED_OUT`, and completes a still-`COMPENSATING` saga as `FAILED`.
