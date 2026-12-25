# Design 01: Event-Driven Architecture & Topology

## 1. Overview
This document defines the **Global Event Topology** and **Communication Patterns** for the Fiber Internet platform. Adhering to the project's strict EDA guidelines, all backend services communicate exclusively via RabbitMQ. synchronous HTTP calls are forbidden between microservices.

## 2. Global Topic Topology
We use a structured topic hierarchy to ensure routing flexibility and observability.

### 2.1 Topic Structure
Pattern: `<type>.<domain>.<entity>.<action>`

*   **Type**:
    *   `cmd`: **Command**. A request to do something. Targeted at a specific service. (One-to-One).
    *   `evt`: **Event**. A fact that happened. Broadcast to anyone interested. (One-to-Many).
    *   `query`: **Query**. A request for data. (Async Request-Reply).
*   **Domain**: e.g., `catalog`, `party`, `ordering`, `inventory`.
*   **Entity**: e.g., `productOffering`, `customer`, `productOrder`.
*   **Action/State**: e.g., `create`, `created`, `updated`.

### 2.2 Domain Separation & Topic List

#### Market Domain
> Both Pricing Svc rows below (`evt.cart.session.updated` consumer, `cmd.cart.price.update` producer) are built in `services/pricing` (owner decision Q2, 2026-12-21; tasks `gap-023-pricing-service`, `gap-023-pricing-cart-reactive`): it prices the cart with customer-tier discounts and VAT. The cart waits for Pricing's answer when `CART_PRICING_SOURCE=pricing`, which is the docker-compose default; in code and in the chart the default stays `inline` (the cart prices items itself from the qualification session or its `product_prices` replica) until Pricing is deployed in the cluster. Removing the inline path is tracked in `gap-023-pricing-cart-inline-removal`. See design 03.

| Topic | Type | Payload | Producer | Consumer |
| :--- | :--- | :--- | :--- | :--- |
| `cmd.qual.eligibility.check` | Command | `CheckEligibilityCmd` | BFF | Qualification Svc |
| `evt.qual.checked` | Event | `EligibilityCheckedEvt` | Qualification Svc | BFF (via socket) |
| `cmd.cart.item.add` | Command | `AddItemCmd` | BFF | Cart Svc |
| `evt.cart.session.updated` | Event | `CartUpdatedEvt` | Cart Svc | Pricing Svc |
| `cmd.cart.price.update` | Command | `UpdateCartPriceCmd` | Pricing Svc | Cart Svc |

#### Ordering Domain (POCV)
| Topic | Type | Payload | Producer | Consumer |
| :--- | :--- | :--- | :--- | :--- |
| `cmd.order.checkout.submit` | Command | `SubmitOrderCmd` | BFF | POCV Svc |
| `evt.order.management.created` | Event | `OrderCreatedEvt` `{sagaId, orderId}` | Order Mgmt Svc | POCV Svc |
| `evt.order.management.completed` | Event | `{sagaId, orderId, cartId, customerId, items}` (the order Order Management completed on the saga's `COMPLETED` status) | Order Mgmt Svc | Product Inventory Svc, Agreement Svc |
| `evt.order.saga.status.changed` | Event | `{sagaId, cartId, status, currentStep, orderId?}` (`status` `FAILED` / `TIMED_OUT` reports a failed checkout) | POCV Svc | BFF (`/ws/events`), Ops, Order Mgmt Svc (`COMPLETED` only) |
| `evt.cart.item.add_failed` | Event | `{eventType, cartId, offeringId, quantity, reason, message, failedAt}` | Cart Svc (outbox, from the add command consumer's dead-letter hook) | BFF (`/ws/events`, to the command's user only) |

#### Inventory Domain
| Topic | Type | Payload | Producer | Consumer |
| :--- | :--- | :--- | :--- | :--- |
| `query.inventory.resource.capacity` | Query | `PortCountQuery` | Qual Svc | Inv Svc |
| `cmd.inventory.resource.reserve` | Command | `ReserveResourceCmd` | POCV Svc | Inv Svc |
| `evt.inventory.resource.reserved` | Event | `ResourceReservedEvt` | Inv Svc | POCV Svc |

---

## 3. The Sync-to-Async Bridge (BFF Pattern)
Since the Frontend (React) speaks HTTP/REST and the Backend speaks RabbitMQ, the **BFF (Backend-For-Frontend)** acts as the protocol bridge.

### 3.1 Command Correlation Pattern
How the Frontend knows a Command is done.

1.  **Frontend**: Generates a UUID `correlation_id` (e.g., `req-123`).
2.  **Frontend**: Sends HTTP POST to BFF with header `X-Request-ID: req-123`.
3.  **BFF**: Publishes `cmd.qual.check` to RabbitMQ with `metadata.correlation_id = req-123`.
4.  **BFF**: Subscribes to `evt.qual.checked` (Ephemeral Reply Queue or filtered subscription).
5.  **BFF**: Holds the HTTP request open (Long Polling) OR upgrades to WebSocket.

### 3.2 WebSocket Strategy (Recommended)
For complex flows like "Checkout", a pure WebSocket connection is preferred to stream updates.

**Flow**:
1.  Client connects `ws://api/events`.
2.  Client sends `cmd.order.submit` (over HTTP or WS).
3.  Backend (POCV) emits multiple events: `evt.order.validating`, `evt.order.pricing`, `evt.order.created`.
4.  BFF streams these events to the Client via WS.
5.  Client UI updates the progress bar in real-time.

---

## 4. Message Envelopes (Raw JSON + Headers)
Validation against existing services (`product-catalog`, `customer-mgmt`) confirms **Raw JSON** payloads are used. We DO NOT use CloudEvents envelopes in the body. Context is passed via AMQP Headers.

### 4.1 Payload Structure
```json
// The Body is the pure Domain Logic
{
  "id": "PO_1",
  "status": "Active"
}
```

### 4.2 AMQP Headers (Context Propagation)
Middleware MUST inject these headers:
*   `X-Correlation-ID`: `req-123` (Traceability)
*   `user`: `user-uuid` (Identity)
*   `Authorization`: `Bearer eyJ...` (Security context for downstream)

**Outbox-relayed messages never carry `Authorization` (GAP-012).** A row in an `outbox_events` table
is stored at rest, so it must not hold a user's bearer token: anyone with database access could
replay it while it is valid. The `Authorization` header above is forwarded only on live,
request-time messages (BFF commands and queries, RPC calls) that are not stored. Outbox rows store
the acting identity and correlation instead, as a JSON object in `headers` with only these keys:
`user` (and, where the service has them, `X-User-ID` and `X-Correlation-ID`). The relay re-attaches
exactly those keys when it publishes, and ignores any other stored key, in particular
`Authorization`. The shared publisher and RPC client (`pkg/rabbitmq`, `injectContextHeaders`) copy an
`Authorization` into the headers only from the typed context key a handler sets from a live delivery;
relay contexts never hold it, and the plain-string `authorization` context key is no longer read. A consumer of an outbox-relayed event, and any command a service sends in reaction
to such an event, therefore must not require an `Authorization` header: it takes the user from
`user` and, once backends validate tokens (gap-010-backend-scope-enforcement), authorises
user-originated commands from the token they arrive with and saga-internal messages by the
originating service, not by a replayed user token. Until then these saga-internal messages rest on
broker access control alone: party-management's `cmd.party.finalize_deletion` and
`cmd.party.cancel_deletion` skip the `Authorization` check (`bearerRequired`), and
customer-management's `evt.party.*` consumer no longer has one, so any publisher allowed to write to
`tmf.party` or `tmf.events` can send them (as before, when any non-empty `Authorization` string was
accepted). gap-010-backend-scope-enforcement should authorise them by origin (broker user or
`app-id`) rather than skip them. The outbox row stores no claims or scopes either:
unsigned claims copied into a row would be trusted without being verifiable. New outbox writers
(pocv now does, see `services/pocv/docs/ARCHITECTURE.md` s.5.2; shopping-cart is to follow the same contract).

## 5. Error Handling in EDA
### 5.1 Dead Letter Queues (DLQ)
*   Every consumer queue MUST have a corresponding DLQ.
*   Config: `x-dead-letter-exchange` on RabbitMQ.
*   **Naming (`pkg/rabbitmq`)**: queue `q.cart.commands` dead-letters to the durable fanout exchange `q.cart.commands.dlx`, bound to the durable queue `q.cart.commands.dlq`. One DLX/DLQ pair per queue, so a poison message is never copied into another service's DLQ (a shared fanout exchange such as `tmf.dlx` would do that). `rabbitmq.WithDeadLetterExchange(name)` overrides the exchange name.
*   `pkg/rabbitmq` declares the DLX, DLQ, binding and the queue with its `x-dead-letter-exchange` argument. With `RABBITMQ_PASSIVE_DECLARE=true` (production, topology owned by tmf-gitops) it only checks the queue exists and declares nothing, so the gitops `Queue` objects must carry the same arguments (see `pkg/rabbitmq/README.md`).

### 5.2 Retry Policy
*   **Transient Errors** (DB timeout): Retry with Exponential Backoff (3 times).
*   **Permanent Errors** (Invalid JSON): Reject immediately (Sent to DLQ).
*   **Implementation (`pkg/rabbitmq` consumer)**: any handler error is transient unless it is wrapped with `rabbitmq.Permanent(err)` or is a `encoding/json` syntax/type error. A transient error is retried in-process after 500ms, 1s and 2s (4 attempts in total; `WithMaxRetries`, `WithRetryBackoff`); the delivery stays unacknowledged meanwhile, so a crash or shutdown redelivers it. When retries are exhausted, or immediately for a permanent error, the message is rejected without requeue and the broker routes it to the DLQ. Success acks.

---
