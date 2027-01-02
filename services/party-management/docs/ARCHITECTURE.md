# Architecture: Asynchronous Party Management

## Overview
This document describes the architecture of the Party Management service, which communicates **100% asynchronously**. All business interactions (commands, queries, events) go through a message broker (RabbitMQ). The only HTTP endpoints are operational: `/health` and `/metrics` (`internal/transport/http`, wired in `cmd/server/main.go`).

## 1. Core Principles

### 1.1 Context Propagation
**Requirement**: Methods that do I/O or call into another layer (the `domain.Repository`, `domain.TransactionManager` and `domain.EventPublisher` interfaces, the handlers, the repositories, the publishers) accept `context.Context` as their first parameter. Pure helpers (for example the attachment validators in `internal/domain/attachment_url.go`) and lifecycle methods such as `ConnectionManager.Close()` and the publisher's `Close()` take no context.

**Rationale**:
- **Timeout Control**: Ensures that long-running database or message broker operations do not hang indefinitely.
- **Cancellation**: Allows the service to stop processing requests if the client disconnects or the system is shutting down.
- **Tracing**: Allows trace IDs to be carried through the call stack. `TracingMiddleware` (OpenTelemetry) exists in `internal/transport/rabbitmq/middleware.go` but is currently commented out of the chain in `listener.go`.

**Usage Guidelines**:
- The listener passes the context received from `Start` to the handlers, which pass it (as a transaction context) down to the repository.
- In `Infrastructure`, use `db.WithContext(ctx)` for GORM operations (via `GetTx`) and the caller's context for RabbitMQ (the `pkg/rabbitmq` publisher publishes with `PublishWithDeferredConfirmWithContext`, the listener's error replies with `PublishWithContext`).
- Use `context.Background()` only where no context is available, for example the detached 5 second context the outbox worker uses to mark an event published after shutdown has started.

### 1.2 Error Handling
- Domain-specific errors are defined in `internal/domain/errors.go`.
- The repository maps infrastructure errors (for example `gorm.ErrRecordNotFound`) to domain errors (`domain.ErrNotFound`).
- Errors are wrapped with `%w` to keep context while preserving the original error type for checks.
- Errors that reach a caller go through `classifyError` (`internal/transport/rabbitmq/error_reply.go`), which returns a caller-safe `{"error": <message>, "code": <code>}` body with code `INVALID_INPUT`, `NOT_FOUND`, `ALREADY_EXISTS`, `CONFLICT` or `INTERNAL`. The raw error (SQL, constraint names) is only logged. Exceptions without a `code`: the missing-Authorization rejection (`{"error": "missing Authorization header"}`, see 3.1) and the `cmd.party.purge` reply for a party that is not `Deleted` (see 3.1).

### 1.3 Resilience
- **RabbitMQ**: `ConnectionManager` (`internal/infrastructure/rabbitmq/connection.go`) reconnects automatically (the publisher from `pkg/rabbitmq` redials on its own connection), and `superviseListener` in `cmd/server/main.go` restarts the listener on the new connection.
- **Graceful Shutdown**: On SIGINT/SIGTERM the signal context is cancelled; `run` waits (bounded) for the outbox worker to stop and closes the HTTP server, publisher, RPC client and connection manager.
- **Transactional Outbox**: To keep the database and the message broker consistent, events are written to the `outbox_events` table in the same transaction as the state change. A background worker publishes them to RabbitMQ (see 2.3).

### 1.4 Logging
- Structured logging (`log/slog`, JSON handler) with relevant attributes (for example `party_id`, `correlation_id`).

## 2. Communication Pattern
The service uses an **Event-Driven Architecture (EDA)** with the following patterns:

### 2.1 Command-Query Responsibility Segregation (CQRS)
*   **Commands (Write)**: Sent as messages to the `tmf.party` topic exchange. The service consumes them from the `party.commands` queue, processes the logic, persists state and emits events.
*   **Events (State Changes)**: Published to the `tmf.events` topic exchange whenever the state changes.
*   **Queries (Read)**: Handled via an **Async Request-Reply** pattern over the message bus: the caller sets `reply_to` and `correlation_id` and the service publishes the answer to the reply queue.

### 2.2 Message Topology
Routing keys fall into three types:
*   `cmd.party.<action>`: requests an action (for example create, update). Bound to `party.commands` on `tmf.party`.
*   `evt.party.<state>`: broadcasts a state change on `tmf.events`.
*   `query.party.<lookup>`: retrieves data (for example `get`, `search`). Bound to `party.commands` on `tmf.party`.

Other topology: `party.dlq` is bound to the `tmf.dlx` fanout exchange, and `party.events` receives `evt.customer.created` from `tmf.events` (see 3.2; customer-management publishes to `customer.events`, which `definitions.json` forwards to `tmf.events` for `evt.customer.#`). When `AutoDeclareTopology` is off (the default), the exchanges and queues must already exist (provisioned out of band, for example from `scripts/rabbitmq/definitions.json`) and are only verified and bound.

**Dead-lettering**: the route `party.commands` -> `tmf.dlx` -> `party.dlq` exists only if the `party.commands` queue carries `x-dead-letter-exchange=tmf.dlx`. The listener sets that argument only when it declares the queue itself (`AutoDeclareTopology` on). With auto-declare off, the argument comes from whoever provisioned the queue (`scripts/rabbitmq/definitions.json` does for `party.commands` and `party.events`); without it a nacked message is dropped. With auto-declare on, `party.events` gets the same argument as `party.commands`, so both queues dead-letter to `party.dlq`.

### 2.3 Transactional Outbox Pattern
To solve the "dual-write" problem (writing to the database and publishing to the broker atomically), the handlers publish through `OutboxPublisher` (`internal/infrastructure/postgres/outbox_publisher.go`), which writes to an outbox table:
1.  **Transaction Start**: `TransactionManager.Run` begins a database transaction.
2.  **Business Operation**: The handler creates/updates the domain entity.
3.  **Outbox Record**: `OutboxPublisher.Publish` inserts a `PENDING` row into `outbox_events` in the **same** transaction (storing the routing key, the JSON payload and the `user` header; the caller's `Authorization` bearer token is never stored, GAP-012, see below).
4.  **Commit**: If the commit fails, neither the entity nor the event is persisted.
4a. **Tokens (GAP-012)**: the stored `headers` hold the acting user only. Migration `000015` strips `Authorization` from every existing row (all statuses); it is not reversible, and copies of the table in backups or WAL archives still hold the tokens until they expire or are purged (see `RELEASE_NOTES.md`). The worker does not replay a stored `Authorization`.
5.  **Async Publication**: The `OutboxWorker` polls `outbox_events` every 500 ms (batches of 50, oldest first), publishes each event to `tmf.events` and marks it `PUBLISHED`. A failed publish leaves the row `PENDING`, so it is retried on the next poll. Publication is therefore at-least-once. Each batch is claimed in one transaction (`OutboxRepository.Relay`) with `SELECT ... FOR UPDATE SKIP LOCKED`, and the row locks are held until each published row is marked `PUBLISHED`, so several replicas take disjoint rows and never publish the same event at once. A failed publish leaves its row `PENDING`; if the transaction cannot commit, the whole batch is published again.
6.  **Retention**: Published rows are pruned: the relay never deletes what it published, so the shared `tmf/pkg/outbox.Pruner` (started by `run`, once an hour) deletes the `PUBLISHED` rows created more than `PARTY_MANAGEMENT_OUTBOX_RETENTION` ago (a Go duration parsed by `pkg/envconfig`, default `168h` (7 days), must be positive; an invalid value stops the service at start). `OutboxRepository.PruneOutbox` does the delete. Rows that are not `PUBLISHED` are never deleted, however old (`PENDING`, `FAILED`). The age is the row's `created_at` (there is no published-at column; a row is relayed within a second of creation, so the difference is negligible). A failed pass is logged and retried on the next tick; shutdown waits for the pruner. The delete is served by the partial index `idx_outbox_published` on `created_at` `WHERE status = 'PUBLISHED'` (migration 16), so a pass reads only the rows it deletes and the index costs nothing for the unpublished ones.

#### Create replies versus events

A create command's reply and its `{evt}` event are not the same snapshot, so consumers must not diff one against the other:

- The event is published from the entity the handler built (an Individual or an Organization), inside the transaction and before commit. It is not re-read from the database, so it carries the in-memory values: timestamps at nanosecond precision, a caller-supplied time with the offset the caller sent, and child-row timestamps that may be unset (the repository need not write them back to the entity).
- The reply is the row as read back from Postgres after the commit: timestamps truncated to microseconds and returned in UTC, child rows as stored. A redelivery of the create replies with the same stored row, so the first reply and a redelivery's reply have one shape.
- Decision (task `consumer-create-idempotency-followups-followups`): events keep the built entity. Publishing the stored row instead would need an extra read inside the transaction for every create, and the event shape that downstream consumers parse would change. The event is therefore not guaranteed to equal the stored row, and nothing should assume it does.
- Cost of the reply: one extra indexed read by primary key per create, run after the commit on the service's regular database handle, which is the primary. It is deliberately outside the transaction: a read failure there cannot roll back a create that already succeeded. The handler logs a warning (`create committed but read-back failed`, with the entity id and the error) and replies with the built entity, so in that case the reply has the event's shape instead of the stored one. A caller that sees a different timestamp precision on one reply is seeing that fallback; watch for the warning.

## 3. Interface Definition (AsyncAPI)

All commands and queries are consumed from `party.commands`. Payload field names are camelCase; "Individual / Organization JSON" below means the `domain.Individual` / `domain.Organization` object (a `Party` with `@type`, `id`, `href`, `status`, `createdAt`, `updatedAt` plus the name fields and the contact mediums, identifications, related parties, characteristics, external references, tax exemptions and attachments).

### 3.1 Commands (Inputs)
| Topic / Subject | Request payload | Description |
| :--- | :--- | :--- |
| `cmd.party.create` | Flat JSON with `@type` `Individual` (`givenName`, `familyName`, ...) or `Organization` (`tradingName`, `isLegalEntity`, ...), optional `id` (generated when empty) and the child collections | Registers a new individual or organization with status `Initialized`. Emits `evt.party.created`. Replies with the created Individual/Organization JSON. |
| `cmd.party.update` | Same shape as create, plus `id` and optional `status` | Replaces the attributes of an existing party. Emits `evt.party.updated`, and `evt.party.stateChange` when the status changed. Replies with the updated JSON. **Status guard** (`domain.CheckStatusTransition`): the status may be left out or unchanged (so the other fields of a `DeletionPending` party can still be changed); a different status must be a TMF632 status of the party type (individual: `initialized`, `validated`, `deceased`; organization: `initialized`, `validated`, `closed`; `deceased` for an organization or `closed` for an individual is invalid) or a project extension (`Active`, `DeletionPending`, `Deleted`); it is matched case-insensitively and stored capitalised (`Initialized`, `Validated`, `Deceased`, `Closed`), so reads, search filters and `evt.party.stateChange` stay consistent with the stored data; `Deceased` and `Closed` are not terminal (TMF632 defines the values, no transitions); anything else is `INVALID_INPUT`, 422 at the BFF, and `DeletionPending`/`Deleted` can be neither entered nor left this way (`CONFLICT`, 409 at the BFF, TMF630: the request conflicts with the state of the resource): they are reached only through `cmd.party.delete` and left only through `cmd.party.finalize_deletion` or `cmd.party.cancel_deletion`. A rejected command changes nothing and writes no event. |
| `cmd.party.patch` | `{"id", "givenName"?, "familyName"?, "status"?}` | Partial update: `givenName`/`familyName` apply to an Individual only, `status` to either type. The party type is read from the database. Emits `evt.party.updated`, and `evt.party.stateChange` when the status changed. Replies with the updated JSON. **Status guard** (`domain.CheckStatusTransition`): the status may be left out or unchanged (so the other fields of a `DeletionPending` party can still be changed); a different status must be a TMF632 status of the party type (individual: `initialized`, `validated`, `deceased`; organization: `initialized`, `validated`, `closed`; `deceased` for an organization or `closed` for an individual is invalid) or a project extension (`Active`, `DeletionPending`, `Deleted`); it is matched case-insensitively and stored capitalised (`Initialized`, `Validated`, `Deceased`, `Closed`), so reads, search filters and `evt.party.stateChange` stay consistent with the stored data; `Deceased` and `Closed` are not terminal (TMF632 defines the values, no transitions); anything else is `INVALID_INPUT`, 422 at the BFF, and `DeletionPending`/`Deleted` can be neither entered nor left this way (`CONFLICT`, 409 at the BFF, TMF630: the request conflicts with the state of the resource): they are reached only through `cmd.party.delete` and left only through `cmd.party.finalize_deletion` or `cmd.party.cancel_deletion`. A rejected command changes nothing and writes no event. |
| `cmd.party.delete` | `{"id"}` | Starts the deletion saga: sets the status to `DeletionPending` and emits `evt.party.deletion_initiated` and `evt.party.stateChange`. Replies `{"status": "deletion_initiated"}`. A no-op success when already pending. Before the saga starts, the optional customer pre-check (`CustomerCheckerRPC.HasCustomers`) sends `query.customer.search` `{"partyId"}` to customer-management with the caller's `Authorization` forwarded as an explicit header (customer-management's `JWTMiddleware` rejects the query without it). If it finds an active customer linked to the party ("active" is the saga's definition: any status except exactly `Closed` and `Suspended`, pinned in `testdata/customer-status/statuses.json`, which a test in each service asserts against, applied to the reply because `query.customer.search` only filters by equality; a party whose customers are all closed or suspended is not blocked) the handler replies `{"error", "code": "CONFLICT"}` and does not start the saga. **The pre-check fails closed**: a failed RPC (timeout, broker error), an error reply (for instance a rejected token) or a reply that is not a JSON array of customers refuses the delete with `{"error": "could not verify that the party has no linked customers; the party was not deleted, try again later", "code": "INTERNAL"}` (the BFF maps `INTERNAL` to 502); nothing is changed and the caller may retry. The pre-check is only an early rejection: a customer that becomes active after it passed is still caught by the saga, where customer-management answers `evt.party.deletion_initiated` with `cmd.party.cancel_deletion`. |
| `cmd.party.initiate_deletion` | `{"id"}` | Sent by customer-management through its outbox (`customer.events` -> `tmf.party`) when the customer it erased was the person's last active one (owner decision 2026-12-31). Starts the same saga step 1 as `cmd.party.delete` (`DeletionPending`, `evt.party.deletion_initiated`, `evt.party.stateChange`) **without the customer pre-check** (the command carries no token, so the RPC cannot run; the saga's own check in customer-management cancels the deletion when an active customer exists). A party already pending, already `Deleted` or already gone is a success and a no-op (an erased person is never revived). No reply. It carries no `Authorization` (`bearerRequired`) and no `user`: the audit user is `system.customer-management`. |
| `cmd.party.finalize_deletion` | `{"id"}` | Saga step 2: when the party is `DeletionPending` (or `Deleted` by an earlier release) **hard-erases the person** (section 8) and emits `evt.party.deleted` and `evt.party.stateChange` (not again for a party an earlier release had already marked `Deleted`). A party in any other state is skipped (logged); a party that is already gone but in the erasure ledger is confirmed again and the command succeeds; a party that never existed answers not found. No reply. |
| `cmd.party.cancel_deletion` | `{"id"}` | Compensation: when the party is `DeletionPending`, sets it back to `Active` and emits `evt.party.stateChange`. Any other state is a no-op. No reply. |
| `cmd.party.purge` | `{"id"}` | Operator command: permanently removes a party that is `Deleted`, through the same erase as the finalisation (section 8), so it is complete (audit, outbox, ledger, confirmation) and **idempotent**. Replies `{"status": "purged", "id"}`, also for an id that was already erased; `NOT_FOUND` for an id that never existed (no tombstone is written for it); `{"error": ...}` for a party in another state. Emits no `evt.party.*` event. |

*   **Middleware**: every command **and every query** passes `AuthMiddleware` (copies the `user` header into the context) and `JWTMiddleware` (rejects a delivery without an `Authorization` header; the token signature is not verified yet). The three saga commands `cmd.party.finalize_deletion`, `cmd.party.cancel_deletion` and `cmd.party.initiate_deletion` are the exception: customer-management sends the first two in reaction to `evt.party.deletion_initiated` and the third after the erasure of a person's last customer, and since the outbox no longer stores the originating user's token (GAP-012) they arrive with the `user` header only, so they pass `AuthMiddleware` but not `JWTMiddleware` (`bearerRequired` in `listener.go`). The rejection is reported like any handler failure (see Failure behaviour), but its reply body is `{"error": "missing Authorization header"}` with **no `code`**, unlike the `{"error", "code"}` shape of 1.2. Consumed events (`evt.customer.created`) do not pass the middleware.
*   **Trust model of the saga commands**: no token and no signature is checked on `cmd.party.finalize_deletion`, `cmd.party.cancel_deletion` and `cmd.party.initiate_deletion` (and `JWTMiddleware` only checks that an `Authorization` header is present for the other commands, not its content). Whether a message may trigger them therefore rests on broker access control alone: any publisher with write access to `tmf.party` can finalize (erase, irreversibly) or cancel the deletion of any party that is `DeletionPending`, exactly as before GAP-012, when any non-empty `Authorization` string was enough. The same holds for customer-management's `evt.party.*` consumer on `tmf.events`: any publisher on that exchange can drive it. Restrict who may publish with RabbitMQ users and permissions (vhost write permissions on `tmf.party` and `tmf.events`). Follow-up: gap-010-backend-scope-enforcement should authorise these saga messages by their origin (for example the broker user or `app-id`) rather than skip authorisation for them. Accepted risk until then (also in `services/customer-management/docs/PRODUCTION_GAP_ANALYSIS.md`); the system-to-system path for these three commands is tracked by `gap-010-party-saga-commands-system-path`, which depends on gap-010-backend-scope-enforcement.
*   **Acknowledgement**: deliveries are consumed with manual ack (`listener.go`, `handleCommand`). The listener acks after the handler succeeds, or after it has reported the failure to an RPC caller (see Failure behaviour). Processing is asynchronous from the caller's point of view, but the caller gets its answer from the reply, not from the ack.
*   **Failure behaviour**: when a handler (or middleware) returns an error, the failure is logged and classified. A permanent failure (`rabbitmq.IsPermanent`: a `rabbitmq.Permanent` mark, malformed JSON, or any error that maps to a code other than `INTERNAL`: validation, not found, already exists, conflict, missing Authorization) is final. A transient one (`INTERNAL`: a database or broker failure) is retried in-process under the shared `pkg/rabbitmq` policy (`rabbitmq.DefaultRetryPolicy`: 3 retries after 500ms, 1s, 2s; the delivery stays unacked meanwhile, and if the listener stops during the wait it is left for the broker to redeliver). If the delivery has no `ReplyTo`, a final failure (permanent, or transient after the retries) is nacked without requeue. It dead-letters to `party.dlq` via `tmf.dlx` only when `party.commands` has `x-dead-letter-exchange` set to `tmf.dlx`: the listener sets it only when `AutoDeclareTopology` is on (`RABBITMQ_AUTO_DECLARE=true`); when it is off, the queue is only verified (passive declare), so dead-lettering depends on how the queue was provisioned (`scripts/rabbitmq/definitions.json` sets it) and a queue without it drops the nacked message. If `ReplyTo` is set the request is attempted once and never retried (the caller waits under its own deadline, which the backoff would outlast; the `code` tells it whether to retry): the listener publishes the safe error body (`{"error", "code"}`, see 1.2; no `code` for the missing-Authorization rejection) to the reply queue with the same `correlation_id` and acks. An unknown routing key is nacked without requeue (and dead-lettered under the same condition). **No `evt.party.error` or other failure event is ever emitted**; failures are visible only in the reply, the DLQ (when the route above exists) and the logs.
*   **Outcome**: on success the handler's events are written to the outbox in the handler's transaction and published afterwards (see 2.3).

### 3.2 Events (Outputs)
Events are published to `tmf.events` by the outbox worker. They loosely follow the TMF632 notification pattern, but the payloads are the plain JSON shapes below, not named schemas.
| Topic / Subject | Payload | Trigger |
| :--- | :--- | :--- |
| `evt.party.created` | Individual / Organization JSON | Successfully created a party (`cmd.party.create`). |
| `evt.party.updated` | Individual / Organization JSON | Successfully updated or patched a party (`cmd.party.update`, `cmd.party.patch`). |
| `evt.party.deletion_initiated` | `{"id", "type"}` | The deletion saga started (`cmd.party.delete`). |
| `evt.party.deleted` | `{"id"}` | Deletion finalized, the party is erased (`cmd.party.finalize_deletion`). |
| `evt.privacy.customer.erased` | the erasure confirmation of the kit (`customer_ref` HMAC, `service`, `outcome`, `counts`; never the id), to `privacy.events` | The person was erased or was already gone (`cmd.party.finalize_deletion`, `cmd.party.purge`); written to the outbox in the erase transaction (section 8). |
| `evt.party.stateChange` | `{"id", "oldState", "newState"}` | The party's status changed: through update or patch with a different status, and on the deletion transitions `Active`/other to `DeletionPending` (delete), `DeletionPending` to `Deleted` (finalize, after the erase), and `DeletionPending` to `Active` (cancel, or an `evt.customer.created` for a party pending deletion). |

**Consumed event**: `evt.customer.created` (`{"id", "partyId"}`) arrives on `party.events`. A party in the erasure ledger is acked without a write (a late event cannot relink an erased person). If the party is `DeletionPending` the handler aborts the deletion by setting it back to `Active` and emitting `evt.party.stateChange`; any other party is left alone. A transient failure is retried under the same policy; a permanent one, or one that outlasts it, nacks the message without requeue (it is dead-lettered only if `party.events` has a dead-letter exchange, see 2.2).

### 3.3 Queries (Async Request-Reply)
Queries use RPC over `party.commands` with the `reply_to` and `correlation_id` properties. When `ReplyTo` is empty nothing is published.

| Routing key | Request | Response |
| :--- | :--- | :--- |
| `query.party.get` | `{"id": "123"}` | Individual or Organization JSON, depending on the party's type. An empty or unknown `id` gets the error body `{"error", "code"}` (`INVALID_INPUT` / `NOT_FOUND`). |
| `query.party.search` | Any of `search`, `name`, `givenName`, `familyName`, `tradingName`, `type`, `externalReference`, `email`, `status` (all optional strings) | JSON array of Individual/Organization objects (the base party object when the detail lookup fails). An empty request lists every party. |

How the filters apply (`PartyRepository.SearchParties`): `type` matches exactly; `status` matches exactly after its case is normalised to the stored spelling (`domain.CanonicalStatus`, so `deceased`, `Deceased` and `DECEASED` all find a stored `Deceased`; an unknown value is matched as sent and finds nothing); `search` matches the id exactly (`parties.id = ?`) or is a case-insensitive substring match (`ILIKE`) over type, given name, family name and trading name (and takes precedence over `name`); `name` is a substring match over given name, family name and trading name; `givenName`, `familyName` and `tradingName` match exactly; `externalReference` matches an external reference id; `email` matches a party with an email contact medium of that value.

## 4. Technology Stack
*   **Message Broker**: **RabbitMQ**.
*   **Marshalling**: **JSON**.
*   **AMQP library**: `github.com/rabbitmq/amqp091-go`.
*   **Persistence**: PostgreSQL through **GORM** with the pgx driver (`gorm.io/gorm`, `github.com/jackc/pgx/v5`); schema migrations live in `internal/infrastructure/postgres/migrations`.
*   **Observability**: `log/slog`, OpenTelemetry (`internal/infrastructure/telemetry`) and a `/metrics` endpoint.

## 5. Internal Component Structure
The service consists of:
1.  **RabbitMQ Adapter** (`internal/infrastructure/rabbitmq`): `ConnectionManager` (the listener's connection and reconnect) and `CustomerCheckerRPC`, the customer checker used by the delete pre-check (it forwards the caller's `Authorization`, taken from the handler's `domain.AuthContextKey`, as an explicit header through `RequestWithHeaders`: the token is deliberately not put under the context key `pkg/rabbitmq` injects from, so no other publish made with the same context can carry it). The **publisher** is not in this package: `cmd/server/main.go` wires `NewNamedPublisher` from the shared `pkg/rabbitmq` (publisher confirms, on its own connection that it redials after a loss) both for the outbox events (via `OutboxWorker`) and for the RPC replies sent by the handlers. The package has no publisher of its own. Error replies to RPC callers are sent by the listener itself on its channel.
2.  **Listener / Dispatcher** (`internal/transport/rabbitmq`): `Listener` declares or verifies the topology, consumes the command and event queues, and `GetHandler` routes each routing key to a handler, wrapped in the middleware chain.
3.  **Handlers** (`internal/transport/rabbitmq/handlers.go`): command and query handling, validation and the TMF rules (status lifecycle, saga), running each state-changing command in a transaction. There is no separate service layer.
4.  **Domain** (`internal/domain`): entities, domain errors and the `Repository`, `TransactionManager` and `EventPublisher` ports.
5.  **Repository Layer** (`internal/infrastructure/postgres`): PostgreSQL access through GORM (pgx driver), plus the `GormTransactionManager`.
6.  **Outbox Worker** (`internal/infrastructure/postgres`): `OutboxRepository`, `OutboxPublisher` and `OutboxWorker`, the background publisher of 2.3.
7.  **HTTP** (`internal/transport/http`): `/health` and `/metrics` only.

## 6. Deployment Diagram
```mermaid
graph LR
    Client["Client / Other Service"] -- "Command: cmd.party.create" --> Broker(("Message Broker"))
    Broker -- "Command: cmd.party.create" --> Consumer["Party Mgmt Service"]
    Consumer -- Persist --> DB[("Postgres")]
    Consumer -- "Outbox: evt.party.created" --> DB
    DB -- "Outbox worker" --> Consumer
    Consumer -- "Publish: evt.party.created" --> Broker
    Broker -- "evt.party.created" --> Subs["Subscribers"]
    
    Client2["Client"] -- "Query: query.party.get" --> Broker
    Broker -- "query.party.get" --> Consumer
    Consumer -- "Reply: Individual/Organization JSON" --> Broker
    Broker -- "Reply: Individual/Organization JSON" --> Client2
```

## 7. Security & Best Practices

### 7.1 Database Security (Anti-Injection)
When implementing dynamic search or filtering, string interpolation is prohibited for SQL identifiers (column names, table names).

**The "Safe Dynamic Query" Pattern**:
To prevent **Identifier Injection**, `SearchParties` checks each known criteria key explicitly and maps it to a hardcoded SQL fragment.

```go
// SAFE PATTERN: Explicit Key Lookup
// Check known keys explicitly.
// Unknown keys in the input map are simply ignored.
if val, ok := criteria["type"]; ok {
    query = query.Where("parties.type = ?", val)
}
```

`SearchParties` has no `id` criterion: `HandleSearchParty` never sets one and `query.party.search` has no id field, so a party id is matched only through the `search` filter (`parties.id = ?` inside its `OR` group, see section 3.3). An `id` key in the map is ignored like any unknown key.

**Rationale**:
- Standard SQL parameterization (`?`) only protects **values**.
- Using `fmt.Sprintf("%s = ?", key)` is dangerous even with an allow-list, as it still allows dynamic construction of the query structure.
- Hardcoded strings in explicit key checks ensure only developer-vetted identifiers can ever reach the database.

### 7.2 Audit Logging
All database modifications are traceable to a user identity.
- **Identity Propagation**: User identity is extracted from the RabbitMQ `user` header (`AuthMiddleware`, `extractUser`) and injected into the Go `context`; the outbox carries it to the published event headers.
- **Session Attribution**: The Repository layer uses `set_config('app.current_user', userID, true)` within the transaction to propagate the identity to the PostgreSQL session for audit triggers (`unknown` when the command carries no user).

## 8. Erasure of a person (GDPR)

The party is the person (PERSONAL_DATA.md 3.2, 4.2); a customer deletion does **not** erase it, so this
service consumes no `evt.customer.deleted` and has **no erasure queue or DLX of its own**. The erase is
triggered by the party deletion flow: `cmd.party.finalize_deletion`, and the operator command
`cmd.party.purge`. Both call `PartyRepository.ErasePerson` (`internal/infrastructure/postgres/erase.go`),
which in **one transaction**:

1. takes the advisory lock of the person (`pg_advisory_xact_lock` on the HMAC ref of the canonical party id),
   locks the party row and re-checks the status (finalize: `DeletionPending` or `Deleted`; purge:
   `Deleted`; else `ErrNotErasable`, nothing changes). A party that is gone but in the ledger is confirmed
   again (`nothing_found`); one that never existed returns `ErrNotFound` and writes no tombstone;
2. deletes, per table and counted, the rows of `party_attachments` and `attachment_contents` (the bytes),
   `party_tax_exemptions`, `external_references`, `party_characteristics`, `related_parties`,
   `identifications`, `party_contact_mediums` (frees the unique e-mail index), `organizations`,
   `individuals` and `parties`: no soft-deleted personal data is left;
3. turns other parties' `related_parties` rows that point at the person into the tombstone id with an empty
   name;
4. redacts the audit rows (`audit.redact_subject`, migration `000021`, whitelist and actor
   pseudonymisation: the person's own writes, `user_name` equal to the party id, become the tombstone; the
   staff's names stay; the erase itself runs as `system.party-management`, never as the command's user);
5. scrubs the `outbox_events` payloads that name the person (`id` or a `relatedParties[].relatedPartyId`),
   PENDING and FAILED rows become `DEAD` so they are never relayed; PUBLISHED rows inside the retention
   window are scrubbed, older ones are the pruner's; the saga's own `evt.party.deleted` and
   `evt.party.stateChange` (the id only) are kept;
6. writes the ledger entry (`erased_customers`, migration `000017`) and inserts the confirmation
   `evt.privacy.customer.erased` as a PENDING outbox row (headers `{}`, no id, no user). The relay sends it to
   `privacy.events` (not `tmf.events`) **mandatory**: with nothing bound it stays PENDING and is retried.
   Customer-management's confirmation queue acks and logs a ref it does not know.

`evt.party.deleted` and `evt.party.stateChange` are written after the erase in the finalize handler's
transaction, so the scrub does not touch them.

**Late writes.** Every create and update of an Individual or Organization (including patch, deletion
initiation, cancel and the `evt.customer.created` consumer, which go through the update path) takes the
same advisory lock and checks the ledger: after the erase the write fails with `ErrPartyErased` (CONFLICT,
not retried). The `evt.customer.created` consumer checks the ledger first and acks without a write.

**Canonical ids.** A party id is stored in the canonical form (trimmed, a uuid in lower case hyphenated:
`internal/partyid`, which agrees with the SQL function `canonical_party_id`). Migration `000018` rewrites
existing rows, the child tables, the references, the outbox payloads and the audit copies, and installs
BEFORE INSERT OR UPDATE OF triggers on `parties.id` and `related_parties.related_party_id` (the functions pin
their `search_path`, the SQL canonical function is IMMUTABLE), so no writer can store another form. The other
id columns are foreign keys to the canonical parent.

**Start-up sweep.** At start the service erases the parties earlier releases soft-deleted
(`EraseDeletedParties`, keyset pages of 100, each party its own transaction; a failure is counted and
logged, never fatal); a restart retries the rest.

**Attachments of `ref_type` S3** are a reference only (a URL, an `s3://` URI or a key); the bytes are in an
external object store. The erase transaction queues each such object in `attachment_deletions` (migration
`000022`: `customer_ref`, `ref_type`, `ref_id`, `attempts`, `next_attempt_at`, `deleted_at`; not audited, like
`outbox_events`, because an audit copy would keep the reference the queue exists to delete) instead of logging it.
The worker `AttachmentDeletionWorker` (a database poller, on by default; 20 rows every 30 seconds, `FOR UPDATE SKIP
LOCKED`) calls the port `domain.AttachmentStore.Delete` for each row and records the answer in the same transaction:
success sets `deleted_at` and nulls `ref_id`; a failure adds an attempt and reschedules with backoff (1 minute,
doubling, at most 1 hour), forever: a deletion is never dropped. The confirmation of the erase is **held**: `eraseRows`
writes it only when no queued object of the person is left; otherwise the worker writes it (outcome `erased`,
`external_attachments_deleted`, `external_attachments_left` 0) under the person's advisory lock, in its own
transaction after the batch committed (so replicas that each deleted part of the objects still see the whole),
and removes the person's queue rows. A rerun of the erase while objects are pending does not confirm. Until the
confirmation the completion ledger of Customer Management is pending and its 72 hour alert fires.
Adapters (`internal/infrastructure/attachmentstore`): the mock (logs the type of the object, deletes nothing) and a
store that refuses every deletion. Only a development `APP_ENV` (`dev`, `development`, `test`, `local`) selects the mock; an unset, `prod`, `production` or `staging` value selects the refusing store unless
`PARTY_MANAGEMENT_ATTACHMENT_STORE_ALLOW_MOCK=true`, so no erasure is confirmed on the mock's word.
No real adapter exists yet. Contract: `docs/interfaces/external/attachment-storage.md`;
operator steps: `docs/ERASURE_RUNBOOK.md` section 8.3.

**Audited tables.** `parties`, `individuals`, `organizations` (migration `000004`) and, since migration
`000021`, the child tables `party_contact_mediums`, `identifications`, `related_parties`,
`party_characteristics`, `external_references`, `party_tax_exemptions` and `party_attachments`
(POSTGRES_STANDARDS.md s.5: every public table but the outbox). The same migration re-renders
`audit.redact_subject` with their whitelists (the id columns `party_id`, `owner_id` and
`related_party_id`, plus non-personal columns such as types, roles and validity dates; contact values,
addresses, identification numbers, characteristic names and values, related party names, certificate
numbers, attachment names and references are dropped), so an erase redacts them like the audit rows of
`parties`. **Not audited, on purpose**: `attachment_contents` (its rows are the file bytes: an audit copy
would duplicate every file into `audit.logged_actions`; the metadata row in `party_attachments` is
audited), `outbox_events` and `erased_customers`. A test pins the whitelist against the columns of every
audited table, so a column added later must be decided. Compatibility (MIGRATIONS.md s.1): the triggers
only add audit rows and `audit.redact_subject` keeps its signature, so an older image keeps working after
the up; the down file is not LOSSY (it drops the triggers, the audit rows already written stay).

**Redelivery after a lost confirmation.** The confirmation of the first delivery is queued in the erase
transaction (outbox), so it cannot be lost after the commit; a redelivery finds the party gone and
confirms `nothing_found`, as in every service (PERSONAL_DATA.md 4.10, decided 2026-12-31: the outcome of a
rerun is `nothing_found`, not derived from the ledger).

**Sweep on several replicas.** Each replica lists the `Deleted` parties and runs the sweep. In the party's
own transaction the sweep first takes the person's lock by reading the ledger (`IsErased`) and skips the
party when the entry exists: a replica that lost the race does not confirm the erase a second time.

**Configuration.** `ERASURE_REF_KEY` (hex, at least 32 bytes, the same in every service, a Secret delivered
through gitops) is required unless `APP_ENV` is `dev`, `development`, `test` or `local`; the service stops
before it dials the database without it. Chart 0.5.0.

## 9. Resolving a collision before migration 000018

Migration `000018` stops with `canonical party ids: N pair(s) of parties differ only in the form of their id`
when two rows are one uuid in two forms (for example upper and lower case). It names no id. To find them:

```sql
SELECT canonical_party_id_candidate FROM (
  SELECT lower(regexp_replace(btrim(id), '[{}()-]|^urn:uuid:', '', 'gi')) AS canonical_party_id_candidate
  FROM parties) x GROUP BY 1 HAVING count(*) > 1;
```

Decide with the owner which of the two records is the person's (compare the contact data), copy anything the
kept row lacks, delete the other with `DELETE FROM parties WHERE id = '<id>'` (the children cascade), and
restart the service. Take the backup of the maintenance window first.

## Attachment validation

Attachments on `cmd.party.create` and `cmd.party.update` only are validated by
`domain.ValidateAttachmentURL` and `domain.ValidateAttachmentRef` before persistence: `url` must
be empty or an absolute http(s) URL; `refType` must be empty, `Internal` or `S3`; `refId` is at
most 2048 characters (column `party_attachments.ref_id`, migration 000014), without whitespace or
control characters, and a schemed value must be a safe http(s) URL or an `s3://` reference. On
update, attachments identical to the stored ones are not re-validated. `validateAttachments`
(`internal/transport/rabbitmq/handlers.go`) also rejects, as `INVALID_INPUT`, a new attachment with
no url, no content and no refId (`ErrAttachmentSourceRequired`) and a url on an attachment whose
`id` is already stored (`ErrAttachmentURLOnStored`). Details and rejected inputs:
[RELEASE_NOTES.md](RELEASE_NOTES.md) and [docs/interfaces/ATTACHMENTS.md](../../../docs/interfaces/ATTACHMENTS.md).
