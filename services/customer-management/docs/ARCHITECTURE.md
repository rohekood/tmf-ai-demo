# Architecture: Asynchronous Customer Management (TMF629)

## Overview
This document defines the architecture for the Customer Management service. Following the project's core architectural standards, this service is **100% Asynchronous** and uses a Message Broker (RabbitMQ) for all external interactions.

## 1. Core Principles

### 1.1 Context Propagation
**Requirement**: All methods across all layers (Domain, Infrastructure, Transport) MUST accept `context.Context` as their first parameter.

**Rationale**:
- **Timeout Control**: Ensures database and broker operations are bound by time.
- **Cancellation**: Allows the service to halt processing upon client disconnect or system shutdown.
- **Observability**: Carries trace IDs and other relevant metadata through the system.

### 1.2 Error Handling
- Use domain-specific errors defined in `internal/domain/errors.go`.
- Map infrastructure-specific errors (e.g., `gorm.ErrRecordNotFound`) to domain errors at the boundary.
- Always wrap errors with `%w` to preserve context and type.

### 1.3 Resilience & Consistency
- **RabbitMQ**: Use `ConnectionManager` for automatic reconnection logic.
- **Graceful Shutdown**: Implement `Close()` methods and use `sync.WaitGroup` to ensure all active processing completes before exit.
- **Transactional Outbox**: To ensure data consistency between the database and the message broker, we implement the Transactional Outbox Pattern. Database changes and the corresponding events are persisted in the same transaction. A background worker then reliably publishes these events to RabbitMQ.
- **Eventual Consistency**: Since this service depends on the Party Management service, it must handle scenarios where party data is not yet available or is being updated asynchronously.

### 1.4 Logging
- Use structured logging (`log/slog`) with relevant attributes (e.g., `customer_id`, `party_id`).

## 2. Communication Pattern
We will use an **Event-Driven Architecture (EDA)** with the following patterns:

### 2.1 Command-Query Responsibility Segregation (CQRS)
*   **Commands (Write)**: Sent as messages to a command topic. The service consumes them, processes the logic, persists state, and emits events.
*   **Events (State Changes)**: Published to an event stream whenever the state changes.
*   **Queries (Read)**: Handled via an **Async Request-Reply** pattern over the message bus.

### 2.2 Message Topology
We categorize topics/subjects into three types:
*   `cmd.customer.<action>`: For requesting an action (e.g., Create, Update, Suspend).
*   `evt.customer.<state>`: For broadcasting state changes (e.g., Created, StatusChanged).
*   `query.customer.<lookup>`: For retrieving data (e.g., GetById, Search).

### 2.3 Transactional Outbox Pattern
To solve the "dual-write" problem (writing to DB and publishing to Broker atomically), we use an Outbox table:
1.  **Transaction Start**: Begin a database transaction.
2.  **Business Operation**: Create/Update/Delete the domain entity.
3.  **Outbox Record**: Insert an event record into the `outbox_events` table within the **same** transaction.
4.  **Commit**: Commit the transaction. If this fails, neither the entity nor the event is persisted.
5.  **Async Publication**: A background `OutboxWorker` polls the `outbox_events` table for "PENDING" events, publishes them to RabbitMQ, and marks them as "PUBLISHED". Each batch (10 events, oldest first) is claimed in one transaction (`OutboxRepository.Relay`) with `SELECT ... FOR UPDATE SKIP LOCKED`, and the row locks are held until each published row is marked, so several replicas take disjoint rows and never publish the same event at once. A failed publish leaves its row "PENDING"; if the transaction cannot commit, the batch is published again (at-least-once).
6.  **Headers and tokens (GAP-012)**: the row stores the acting user only (`headers` = `{"user": ...}`). The caller's `Authorization` bearer token is never persisted, and the worker does not replay a stored one. Migration `000012` strips `Authorization` from every existing row (all statuses). It is not reversible: the stripped tokens are gone. Copies of the table in backups or WAL archives still hold the tokens until those expire or are purged. Consequence: the party event consumer (`evt.party.*`) does not pass `JWTMiddleware`, because those events no longer carry the originating user's token; it still passes `AuthMiddleware` (the `user` header). Commands (`cmd.*`, `query.*`) still require `Authorization`. Verify the migration with: `SELECT count(*) FROM outbox_events WHERE headers ? 'Authorization' OR headers ? 'authorization';` (expect 0; `headers` is `jsonb`). Backups and WAL archives taken before the migration still contain the tokens: they expire with the tokens (short-lived access tokens), so purge older backups if their retention is long.
7.  **Retention**: Published rows are pruned: the relay never deletes what it published, so the shared `tmf/pkg/outbox.Pruner` (started by `run`, once an hour) deletes the `PUBLISHED` rows created more than `CUSTOMER_MANAGEMENT_OUTBOX_RETENTION` ago (a Go duration parsed by `pkg/envconfig`, default `168h` (7 days), must be positive; an invalid value stops the service at start). `OutboxRepository.PruneOutbox` does the delete. Rows that are not `PUBLISHED` are never deleted, however old (`PENDING`, `FAILED`). The age is the row's `created_at` (there is no published-at column; a row is relayed within a second of creation, so the difference is negligible). A failed pass is logged and retried on the next tick; shutdown waits for the pruner. The delete is served by the partial index `idx_outbox_published` on `created_at` `WHERE status = 'PUBLISHED'` (migration 13), so a pass reads only the rows it deletes and the index costs nothing for the unpublished ones.

#### Create replies versus events

A create command's reply and its `{evt}` event are not the same snapshot, so consumers must not diff one against the other:

- The event is published from the entity the handler built, inside the transaction and before commit. It is not re-read from the database, so it carries the in-memory values: timestamps at nanosecond precision, a caller-supplied time with the offset the caller sent, and child-row timestamps that may be unset (the repository need not write them back to the entity).
- The reply is the row as read back from Postgres after the commit: timestamps truncated to microseconds and returned in UTC, child rows as stored. A redelivery of the create replies with the same stored row, so the first reply and a redelivery's reply have one shape.
- Decision (task `consumer-create-idempotency-followups-followups`): events keep the built entity. Publishing the stored row instead would need an extra read inside the transaction for every create, and the event shape that downstream consumers parse would change. The event is therefore not guaranteed to equal the stored row, and nothing should assume it does.
- Cost of the reply: one extra indexed read by primary key per create, run after the commit on the service's regular database handle, which is the primary. It is deliberately outside the transaction: a read failure there cannot roll back a create that already succeeded. The handler logs a warning (`create committed but read-back failed`, with the entity id and the error) and replies with the built entity, so in that case the reply has the event's shape instead of the stored one. A caller that sees a different timestamp precision on one reply is seeing that fallback; watch for the warning.

## 3. Interface Definition (AsyncAPI)

### 3.1 Commands (Inputs)
| Topic / Subject | Payload Schema | Description |
| :--- | :--- | :--- |
| `cmd.customer.create` | `CustomerCreateEvent` | Request to onboard a new customer (linked to a Party). |
| `cmd.customer.update` | `CustomerUpdateEvent` | Request to update customer attributes or preferences. |
| `cmd.customer.delete` | `CustomerDeleteEvent` | Request to terminate/remove a customer record. |

*   **Behavior**: The service acknowledges receipt immediately (ACK), but processing is asynchronous.
*   **Outcome**: If successful, an event is emitted. If failed, a failure notification is published.

### 3.2 Events (Outputs)
Adhering to TMF629 Notification patterns. The outbox relay publishes them all to the topic exchange `customer.events` (`postgres.EventsExchange`); `scripts/rabbitmq/definitions.json` forwards `evt.customer.#` from it to `tmf.events` (exchange-to-exchange binding), so consumers may bind either exchange: account-payment binds `customer.events`, party-management and pricing bind `tmf.events`. A test (`outbox_topology_test.go`) pins that the three consumer queues are reached.
| Topic / Subject | Payload Schema | Trigger |
| :--- | :--- | :--- |
| `evt.customer.created` | `Customer` | Successfully onboarded a customer. |
| `evt.customer.updated` | `Customer` | Successfully updated a customer profile. |
| `evt.customer.deleted` | `CustomerDeleteNotification` | Successfully removed a customer. Means "erase from every service": contract in [`docs/architecture/PERSONAL_DATA.md`](../../../docs/architecture/PERSONAL_DATA.md) section 4. |
| `evt.customer.statusChanged` | `CustomerStatusChange` | Customer state changed (e.g., Active -> Suspended). |

### 3.3 Events (Inputs)
customer-management also consumes party events from the `tmf.events` exchange, through queue `customer.events` (bindings in `internal/transport/rabbitmq/listener.go`, dispatch in `HandlePartyEvent`):
| Topic / Subject | Payload Schema | Behavior |
| :--- | :--- | :--- |
| `evt.party.updated` | `{id, type, ...}` | Refreshes the name of every customer linked to the party. |
| `evt.party.deleted` | `{id}` | Closes every customer linked to the party (`status_reason` "Linked party was deleted"). |
| `evt.party.deletion_initiated` | `{id}` | Answers with `cmd.party.cancel_deletion` when a customer of the party is active (any status except `Closed` and `Suspended`), else `cmd.party.finalize_deletion`, both published to the party command exchange `tmf.party`. party-management's pre-check applies the same rule; the single source is `testdata/customer-status/statuses.json`, read by a test in each service (customer-management's also fails when a `domain.CustomerStatus*` constant is missing from it). |

### 3.4 Queries (Async Request-Reply)
To support retrieval without REST:
*   **Queue**: `query.customer.get`
*   **Pattern**: RPC (Remote Procedure Call) utilizing `reply_to` and `correlation_id` properties.
*   **Request**: `{"id": "cust-123"}`
*   **Response**: `Customer` object JSON (including Party reference details).
*   **Pricing summary** (`customer.events`, key `query.customer.get`, request `{"customerId"}`, read by Pricing, Recommendation and Customer Engagement): `{id, tier, segment, status, partyType}`. `partyType` (`Individual` or `Organization`, empty when the customer was onboarded without one) is the customer's B2C/B2B classification; Customer Engagement earns loyalty points on the gross amount for `Individual` and the net amount for `Organization` and refuses to guess for anything else.

## 4. Technology Stack Selection
To implement this efficiently in Go:
*   **Message Broker**: **RabbitMQ**.
*   **Marshalling**: **JSON**.
*   **Library**: `github.com/rabbitmq/amqp091-go`.
*   **Database**: **PostgreSQL** with **GORM**.

## 5. Internal Component Structure
The service will consist of:
1.  **RabbitMQ Adapter**: Manages connection and channels.
2.  **Party Client**: An internal RabbitMQ RPC client to fetch identity data from the Party service.
3.  **Service Layer**: Business logic (Integration rules, validation).
4.  **Repository Layer**: PostgreSQL access with Transaction Management support.
5.  **Outbox Worker**: Background worker for publishing events.

## 6. Deployment Diagram
```mermaid
graph LR
    Client["Client / Other Service"] -- "Command" --> Broker(("Message Broker"))
    Broker -- "Command" --> CustomerSvc["Customer Svc"]
    CustomerSvc -- "RPC Query: query.party.get" --> Broker
    Broker -- "query.party.get" --> PartySvc["Party Svc"]
    PartySvc -- "Reply" --> Broker
    Broker -- "Reply" --> CustomerSvc
    CustomerSvc -- Persist --> DB[("Postgres")]
    CustomerSvc -- "Publish Event" --> Broker
    Broker -- "evt.customer.created" --> Subs["Subscribers"]
```
## 7. Security & Best Practices

### 7.1 Database Security (Anti-Injection)
When implementing dynamic search or filtering, we strictly prohibit string interpolation for SQL identifiers (column names, table names).

**The "Safe Dynamic Query" Pattern**:
To prevent **Identifier Injection**, we use an explicit `switch` statement that maps input keys to hardcoded SQL strings.

```go
// SAFE PATTERN
for key, value := range criteria {
    switch key {
    case "id":
        query = query.Where("id = ?", value)
    case "status":
        query = query.Where("status = ?", value)
    default:
        return nil, fmt.Errorf("invalid criteria: %s", key)
    }
}
```

**Rationale**:
- Standard SQL parameterization (`?`) only protects **values**.
- Using `fmt.Sprintf("%s = ?", key)` is dangerous even with an allow-list, as it still allows dynamic construction of the query structure.
- Hardcoded strings in `switch` cases ensure only developer-vetted identifiers can ever reach the database.

### 7.2 Audit Logging
All database modifications MUST be traceable to a user identity.
- **Identity Propagation**: User identity is extracted from RabbitMQ headers (`user` field) and injected into the Go `context`.
- **Session Attribution**: The Repository layer MUST use `set_config('app.current_user', userID, true)` within the transaction to propagate the identity to the PostgreSQL session for audit triggers.
