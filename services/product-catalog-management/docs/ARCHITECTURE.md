# Architecture: Product Catalog Management (TMF620)

## Overview
This document defines the architecture for the Product Catalog Management service. Following the project's core architectural standards, this service is **100% Asynchronous** and uses a Message Broker (RabbitMQ) for all external interactions.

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
- **RPC error replies**: handlers reply `{"error": "<safe message>", "code": "<CODE>"}`. `code` is one of `INVALID_INPUT` (`ErrInvalidInput`), `NOT_FOUND` (`ErrNotFound`), `ALREADY_EXISTS` (`ErrAlreadyExists`), `CONFLICT` (`ErrSpecificationUsed`) or `INTERNAL` (anything else). Domain errors reply with the sentinel's message only, except `domain.ValidationError` (an `ErrInvalidInput` built by `domain.NewValidationError`), which also carries its domain-authored field-level detail, e.g. `invalid input: name is required` (`errors.Is(err, ErrInvalidInput)` still holds); `INTERNAL` replies carry the generic message `internal error`, and the detail is logged with the `correlation_id`. Raw DB/gorm text never reaches the reply. See `internal/adapter/handler/error_reply.go`. The BFF maps `code` to HTTP: `INVALID_INPUT` 422, `NOT_FOUND` 404, `ALREADY_EXISTS`/`CONFLICT` 409, `INTERNAL` 502, missing/unknown 422. `ALREADY_EXISTS` is unreachable today (IDs are server-generated UUIDs and the primary key is the only unique constraint); add a live test of it when a unique business key (e.g. catalog or specification name) is introduced.

### 1.3 Resilience & Consistency
- **Transactional Outbox**: To ensure data consistency between the database and the message broker, we implement the Transactional Outbox Pattern. Database changes and the corresponding events are persisted in the same transaction. A background worker then reliably publishes these events to RabbitMQ.
- **RabbitMQ**: Use `ConnectionManager` for automatic reconnection logic.
- **Graceful Shutdown**: Implement `Close()` methods and use `sync.WaitGroup` to ensure all active processing completes before exit.

### 1.4 Logging
- Use structured logging (`log/slog`) with relevant attributes.

## 2. Communication Pattern
We will use an **Event-Driven Architecture (EDA)** with the following patterns:

### 2.1 Command-Query Responsibility Segregation (CQRS)
*   **Commands (Write)**: Sent as messages to a command topic.
*   **Events (State Changes)**: Published to an event stream whenever the state changes.
*   **Queries (Read)**: Handled via an **Async Request-Reply** pattern over the message bus.

### 2.2 Message Topology
We categorize topics/subjects into three types:
*   `cmd.catalog.<entity>.<action>`: For requesting an action.
*   `evt.catalog.<entity>.<state>`: For broadcasting state changes.
*   `query.catalog.<entity>.<lookup>`: For retrieving data.

### 2.3 Transactional Outbox Pattern
To solve the "dual-write" problem (writing to DB and publishing to Broker atomically), we use an Outbox table:
1.  **Transaction Start**: Begin a database transaction.
2.  **Business Operation**: Create/Update/Delete the domain entity (e.g., `ProductOffering`).
3.  **Outbox Record**: Insert an event record into the `outbox_events` table within the **same** transaction.
4.  **Commit**: Commit the transaction. If this fails, neither the entity nor the event is persisted.
5.  **Async Publication**: A background `OutboxWorker` polls the `outbox_events` table for "PENDING" events, publishes them to RabbitMQ, and marks them as "PUBLISHED".
6.  **Headers and tokens (GAP-012)**: the row stores the acting user only (`headers` = `{"user": ...}`). The caller's `Authorization` bearer token is never persisted, and the worker would not replay a stored one. Migration `000008` strips `Authorization` from every existing row (all statuses). It is not reversible: the stripped tokens are gone. Copies of the table in backups or WAL archives still hold the tokens until those expire or are purged; the tokens themselves are short-lived. Verify the migration with: `SELECT count(*) FROM outbox_events WHERE headers ? 'Authorization' OR headers ? 'authorization';` (expect 0; `headers` is `jsonb`). Backups and WAL archives taken before the migration still contain the tokens: they expire with the tokens (short-lived access tokens), so purge older backups if their retention is long.
7.  **Retention**: Published rows are pruned: the relay never deletes what it published, so the shared `tmf/pkg/outbox.Pruner` (started by `run`, once an hour) deletes the `PUBLISHED` rows created more than `PRODUCT_CATALOG_MANAGEMENT_OUTBOX_RETENTION` ago (a Go duration parsed by `pkg/envconfig`, default `168h` (7 days), must be positive; an invalid value stops the service at start). `OutboxWorker.PruneOutbox` does the delete. Rows that are not `PUBLISHED` are never deleted, however old (`PENDING`, `FAILED`, `DEAD`: a `DEAD` row waits for an operator, see below). The age is the row's `created_at` (there is no published-at column; a row is relayed within a second of creation, so the difference is negligible). A failed pass is logged and retried on the next tick; shutdown waits for the pruner. The delete is served by the partial index `idx_outbox_published` on `created_at` `WHERE status = 'PUBLISHED'` (migration 9), so a pass reads only the rows it deletes and the index costs nothing for the unpublished ones.

#### Delivery guarantees

- **Confirmed publish**: the shared publisher (`pkg/rabbitmq`) uses publisher confirms. A row
  becomes `PUBLISHED` only after the broker acked it. A nack, a missing exchange or a missing
  confirm within 5s is a failed publish: the row becomes `FAILED` and is retried with
  exponential backoff (5s doubling to 5m), and after 8 failed attempts `DEAD`.
- **Claiming**: each poll claims its batch with `SELECT ... FOR UPDATE SKIP LOCKED` inside a
  transaction, so replicas take disjoint rows and do not publish the same event twice. If a
  replica dies mid-batch its transaction rolls back and another replica picks the rows up
  (at-least-once; consumers are idempotent).
- **Retry index**: migration `000007` adds a partial index on `next_attempt_at WHERE status = 'FAILED'`.
- **Events without a subscriber**: a topic exchange drops a message nobody is bound for, and most
  catalog events (catalog, category, specification) have no consumer. The outbox therefore does
  not publish mandatory, so such events are still marked `PUBLISHED`. A message that must have a
  receiver can opt in with `rabbitmq.WithMandatory(ctx)`; then an unroutable message fails with
  `ErrUnroutable` and is retried.

#### Operating the outbox (DEAD events)

The worker logs `level=ERROR msg="outbox has DEAD events" dead_count=N` at start-up and then every
minute while any row is `DEAD`; alert on that message. (The service has no metrics endpoint, so
the structured error log is the signal; a gauge can be derived from `dead_count`.)

Inspect:

```sql
SELECT id, routing_key, attempts, created_at, left(payload::text, 200) AS payload
FROM outbox_events WHERE status = 'DEAD' ORDER BY created_at;
```

Fix the cause first (missing exchange or binding, broker unreachable), then replay: resetting
to `PENDING` makes the worker publish them again on its next poll, oldest first.

```sql
UPDATE outbox_events
SET status = 'PENDING', attempts = 0, next_attempt_at = NULL, processed_at = NULL
WHERE status = 'DEAD';            -- add "AND id = '<uuid>'" to replay a single event
```

Delete events that must not be sent: `DELETE FROM outbox_events WHERE status = 'DEAD' AND id = '<uuid>';`

#### Create replies versus events

A create command's reply and its `{evt}` event are not the same snapshot, so consumers must not diff one against the other:

- The event is published from the entity the use case built, inside the transaction and before commit. It is not re-read from the database, so it carries the in-memory values: timestamps at nanosecond precision, a caller-supplied time with the offset the caller sent, and child-row timestamps that may be unset (the repository need not write them back to the entity).
- The reply is the row as read back from Postgres after the commit: timestamps truncated to microseconds and returned in UTC, child rows as stored. A redelivery of the create replies with the same stored row, so the first reply and a redelivery's reply have one shape.
- Decision (task `consumer-create-idempotency-followups-followups`): events keep the built entity. Publishing the stored row instead would need an extra read inside the transaction for every create, and the event shape that downstream consumers parse would change. The event is therefore not guaranteed to equal the stored row, and nothing should assume it does.
- Cost of the reply: one extra indexed read by primary key per create, run after the commit on the service's regular database handle, which is the primary. It is deliberately outside the transaction: a read failure there cannot roll back a create that already succeeded. The handler logs a warning (`create committed but read-back failed`, with the entity id and the error) and replies with the built entity, so in that case the reply has the event's shape instead of the stored one. A caller that sees a different timestamp precision on one reply is seeing that fallback; watch for the warning.

## 3. Interface Definition (AsyncAPI)

### 3.1 Commands (Inputs)
| Topic / Subject | Payload Schema | Description |
| :--- | :--- | :--- |
| `cmd.catalog.catalog.create` | `CatalogCreateEvent` | Create a new catalog. |
| `cmd.catalog.catalog.update` | `CatalogUpdateEvent` | Update catalog details. |
| `cmd.catalog.catalog.delete` | `CatalogDeleteEvent` | Delete a catalog. |
| `cmd.catalog.category.create` | `CategoryCreateEvent` | Create a new category. |
| `cmd.catalog.category.update` | `CategoryUpdateEvent` | Update category details/hierarchy. |
| `cmd.catalog.category.delete` | `CategoryDeleteEvent` | Delete a category. |
| `cmd.catalog.specification.create` | `ProductSpecificationCreateEvent` | Create a technical specification. |
| `cmd.catalog.specification.update` | `ProductSpecificationUpdateEvent` | Update specification attributes. |
| `cmd.catalog.specification.delete` | `ProductSpecificationDeleteEvent` | Delete a specification. |
| `cmd.catalog.offering.create` | `ProductOfferingCreateEvent` | Create a commercial offering. |
| `cmd.catalog.offering.update` | `ProductOfferingUpdateEvent` | Update offering details/price. |
| `cmd.catalog.offering.delete` | `ProductOfferingDeleteEvent` | Delete/Retire an offering. |
| `cmd.catalog.offering.republish` | `{"usagePricesOnly": bool}` (optional) | Operator command: re-emit `evt.catalog.offering.updated` for every stored offering (or only those with a usage price) without changing them, to fill a replica that missed the events (see 3.5). Replies `{"republished": n}`. |

### 3.2 Events (Outputs)
| Topic / Subject | Payload Schema | Trigger |
| :--- | :--- | :--- |
| `evt.catalog.catalog.created` | `Catalog` | Catalog created. |
| `evt.catalog.catalog.updated` | `Catalog` | Catalog updated. |
| `evt.catalog.catalog.deleted` | `CatalogDeleteNotification` | Catalog deleted. |
| `evt.catalog.category.created` | `Category` | Category created. |
| `evt.catalog.category.updated` | `Category` | Category updated. |
| `evt.catalog.category.deleted` | `CategoryDeleteNotification` | Category deleted. |
| `evt.catalog.specification.created` | `ProductSpecification` | Specification created. |
| `evt.catalog.specification.updated` | `ProductSpecification` | Specification updated. |
| `evt.catalog.specification.deleted` | `ProductSpecificationDeleteNotification` | Specification deleted. |
| `evt.catalog.offering.created` | `ProductOffering` | Offering created; each `productOfferingPrice` may carry `tax: [{"taxCategory"}]` (TMF620), which Pricing maps to a rate. |
| `evt.catalog.offering.updated` | `ProductOffering` | Offering updated. |
| `evt.catalog.offering.deleted` | `ProductOfferingDeleteNotification` | Offering deleted. |

### 3.3 Queries (Async Request-Reply)
*   **Queue**: `query.catalog.offering.get`
*   **Queue**: `query.catalog.offering.list` (Filter/Search)
*   **Queue**: `query.catalog.specification.get`
*   **Queue**: `query.catalog.specification.list` (Filter/Search)
*   **Queue**: `query.catalog.catalog.list`
*   **Queue**: `query.catalog.category.list` (Browse Hierarchy)
*   **Pattern**: RPC (Remote Procedure Call).
*   **Request**: `{"id": "offering-123"}`
*   **Response**: `ProductOffering` object JSON.


### 3.4 Advanced Features (Implemented)
The following features are fully supported using standard commands and queries.

#### Attachments
Attachments are managed via the standard `cmd.catalog.offering.create` and `cmd.catalog.offering.update` commands.
- **Payload**: The `ProductOffering` object in the payload includes an `attachments` array.
    ```json
    "attachments": [
      {
        "id": "uuid",
        "name": "Manual",
        "url": "http://...",
        "type": "Document"
      }
    ]
    ```
- **Validation**: `url` must be empty or an absolute http(s) URL with a host, at most 2048
  characters, without whitespace or control characters (`domain.ValidateAttachmentURL`); anything
  else is a validation error (invalid input). Create validates every attachment. Update validates
  attachments only when the request replaces them (`attachments` present), and only the new or
  changed ones: an attachment byte-identical to a stored one (all fields equal) is an echo and is
  not re-validated, so a legacy stored unsafe url does not block an edit that sends it back
  unchanged. See [docs/interfaces/ATTACHMENTS.md](../../../docs/interfaces/ATTACHMENTS.md).

#### Advanced Filtering
Supported via `query.catalog.offering.list`.
- **Request Payload**:
    ```json
    {
      "category": "category-id",
      "minPrice": 10.0,
      "maxPrice": 100.0,
      "name": "optional-name"
    }
    ```

#### Enriched Retrieval
Supported via `query.catalog.offering.get`.
- **Request Payload**:
    ```json
    {
      "id": "offering-id",
      "enrich": true
    }
    ```
- **Response**: The `ProductOffering` JSON includes fully populated `productSpecification` and `categories` objects.

### 3.5 Republishing offerings (`cmd.catalog.offering.republish`)
A consumer that is deployed after the offerings were saved (Pricing's usage price replica, migration 000008
of `services/pricing`) only sees the events published from then on. TM Forum's notification model (TMF630
guidelines, the TMF620 event hub) has a subscriber resynchronise from the source's events, so the catalog
can re-emit them: the command writes one `evt.catalog.offering.updated` per offering to the transactional
outbox, each in its own transaction. A replica keeps an event only when its `lastUpdate` is newer than the
row it holds, so every republished offering is stamped with a fresh `lastUpdate` (as an update that changes
nothing would be); nothing else of the offering changes and the stored data is not validated again, so an
offering that was valid when saved still reaches the replicas. `usagePricesOnly` limits the run to the
offerings that have a `usage` price (what Pricing needs). An offering deleted while the run is going is
skipped. A failure stops the run and replies the error envelope (the offerings done before it stay
republished); running it again is harmless, replicas apply the latest event per offering.

The command is routed by the existing `cmd.catalog.offering.*` binding of `catalog_commands`, so no broker
change is needed. An operator sends it with `scripts/republish-offerings.sh [--usage-prices-only]` (the
RabbitMQ management API, prints `{"republished": n}`), the same technique as the catalog seed. Only a
principal allowed to publish on `catalog_events` can send it, like every other catalog command.

## 4. Technology Stack Selection
*   **Message Broker**: RabbitMQ.
*   **Database**: PostgreSQL with GORM.
*   **Language**: Go 1.23+.

## 5. Internal Architecture (Clean Architecture)
To ensure maintainability and testability, we strictly follow **Clean Architecture**. The application core is independent of frameworks (HTTP, RabbitMQ, GORM).

### 5.1 Directory Structure
We group code by **Domain Topic** and then by **Layer**. Use cases are explicitly defined, not hidden in "Service" classes.

```text
internal/
├── core/                   # The Inner Ring (Pure Domain)
│   ├── domain/             # Entities & Value Objects (No dependencies)
│   │   ├── catalog.go
│   │   ├── offering.go
│   │   └── ...
│   └── ports/              # Interfaces (Input/Output Ports)
│       ├── repositories.go # Secondary ports
│       └── usecases.go     # Primary ports
│       └── transaction.go  # Transaction Management Port
│
├── usecase/                # Application Business Rules (Grouped by Topic)
│   ├── catalog/            # Topic: Catalog
│   │   ├── create_catalog.go  # Distinct Use Case struct
│   │   ├── list_catalogs.go
│   │   └── ...
│   ├── category/           # Topic: Category
│   │   ├── create_category.go
│   │   └── ...
│   ├── offering/           # Topic: Product Offering
│   │   ├── create_offering.go
│   │   └── ...
│   ├── specification/      # Topic: Product Specification
│   │   └── ...
│
└── adapter/                # The Outer Ring (Implementation)
    ├── handler/            # Driving Adapters (RabbitMQ Consumers)
    ├── repository/         # Driven Adapters (Postgres/GORM)
    └── worker/             # Background Workers (Outbox Processor)
```

### 5.2 Use Case Definition
Every user intention (e.g., "Create Catalog") MUST map to a dedicated Use Case struct/function in the `usecase` package.
*   **Isolation**: Business logic depends ONLY on the Domain and Ports (Interfaces), never on `adapter`.
*   **Granularity**: Avoid monolithic "CatalogService". Prefer `catalog.NewCreateUseCase(...)`.

## 6. Deployment Diagram
```mermaid
graph LR
    Client["Client"] -- "Command" --> Broker(("RabbitMQ"))
    Broker -- "Command" --> CatalogSvc["Product Catalog Svc"]
    CatalogSvc -- Persist --> DB[("Postgres")]
    CatalogSvc -- "Event" --> Broker
```

## 7. Security & Best Practices
### 5.1 Database Security (Anti-Injection)
When implementing dynamic search or filtering, we strictly prohibit string interpolation for SQL identifiers. Use the "Safe Dynamic Query" pattern with explicit switch cases.

### 5.2 Audit Logging
All database modifications MUST be traceable to a user identity via propagated context.
