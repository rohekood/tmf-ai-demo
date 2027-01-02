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
| `cmd.customer.delete` | `CustomerDeleteEvent` | Erase the customer (GDPR): existence check, intent in the completion ledger, entry in the erasure journal, hard delete, `evt.customer.deleted`. See section 8. |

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
| `evt.party.deleted` | `{id}` | Erases every customer linked to the party through the same path as `cmd.customer.delete` (section 8): intent, journal entry, delete, `evt.customer.deleted`. It no longer only closes them. |
| `evt.privacy.customer.erased` | `erasure.Confirmation` | From `privacy.events`, queue `q.customer.management.erasure.confirmations`: one service finished the erase of one customer. Feeds the completion ledger (section 8). |
| `evt.party.deletion_initiated` | `{id}` | Answers with `cmd.party.cancel_deletion` when a customer of the party is active (any status except `Closed` and `Suspended`), else `cmd.party.finalize_deletion`, both published to the party command exchange `tmf.party`. party-management's pre-check applies the same rule; the single source is `testdata/customer-status/statuses.json`, read by a test in each service (customer-management's also fails when a `domain.CustomerStatus*` constant is missing from it). |
| `cmd.party.initiate_deletion` (published, not consumed) | `{id}` = the party id | Queued in the outbox, in the transaction of an erasure (`internal/privacy`), when the erased customer was the last active customer of its person (owner decision 2026-12-31): the transaction takes `pg_advisory_xact_lock` on the party id before the delete, deletes, and counts the other customers of the person that are still active (`SearchCustomers party_id`, kept by `domain.CustomerStatus.KeepsParty`: not `Closed`, not `Suspended`, the same rule as the `evt.party.deletion_initiated` check above); none left queues the command, so two customers of one person erased at once start exactly one party deletion. No user header (an erasure leaves none in the outbox). Not queued when the erasure is `requested_by = system` (caused by a party deletion: no loop) or the customer has no party. Reaches party-management through `customer.events` -> `tmf.party` -> `party.commands` (`scripts/rabbitmq/definitions.json`). |

### 3.4 Queries (Async Request-Reply)
To support retrieval without REST:
*   **Queue**: `query.customer.get`
*   **Pattern**: RPC (Remote Procedure Call) utilizing `reply_to` and `correlation_id` properties.
*   **Request**: `{"id": "cust-123"}`
*   **Response**: `Customer` object JSON (including the party reference: `engagedParty` and the flat `partyId`, `partyType`; see 3.5).
*   **Pricing summary** (`customer.events`, key `query.customer.get`, request `{"customerId"}`, read by Pricing, Recommendation and Customer Engagement): `{id, tier, segment, status, partyType}`. `partyType` (`Individual` or `Organization`, empty when the customer was onboarded without one; it is the `@referredType` of `engagedParty`, see 3.5) is the customer's B2C/B2B classification; Customer Engagement earns loyalty points on the gross amount for `Individual` and the net amount for `Organization` and refuses to guess for anything else.
*   **Contact (opt-in)**: the same request with `"contact": "email"` adds `email` to the summary reply: the address of a contact medium of type Email that is valid now (the preferred one first, else the earliest created), `""` when there is none. Customer Engagement's e-mail channel asks for it at send time and keeps it nowhere; a request without `contact` (Pricing, Recommendation, Assurance, the party type lookup) never gets personal data, and the handler logs the customer id only.
*   **Who may ask for the contact (trust model).** The broker has a single user with full rights and an RPC request carries no authenticated caller (`X-User-ID` is a header any publisher sets, so it proves nothing), so without a check any client on the broker could read any customer's e-mail address. A `contact` query is therefore answered only when it carries `"contactToken"` equal to this service's `CUSTOMER_CONTACT_QUERY_TOKEN` (constant-time compare; a Secret delivered through tmf-gitops/SOPS, shared with Customer Engagement only). The check runs before the customer is read: a request without the token, with a wrong one, or to a service with no token configured (**fail closed**: the address is never served until the secret is set) gets `{"error": "contact query not permitted", "code": "FORBIDDEN"}`, nothing of the customer (not even whether it exists), and a warning log naming the customer id (never the presented token). Queries without `contact` need no token. What this does and does not give: it keeps out a broker client that does not know the secret; it does not separate callers that hold it (one shared secret, no per-caller identity or revocation) and it does not stop a client with full broker rights from consuming the reply queue of a legitimate asker or reading the service's environment. The stronger design, a broker user per service whose permissions allow only its own queries (`scripts/rabbitmq/definitions.json`, the broker chart, tmf-gitops), is a follow-up (`gap-025-customer-contact-query-broker-users`). Tests: `TestRPCHandler_HandleGetCustomer_AnUnauthorisedAskerGetsNoAddress`, `TestRPCHandler_HandleGetCustomer_EmailOnlyWhenAskedFor`; asker side `TestEmail_PresentsTheContactTokenOnTheContactQueryOnly`, `TestEmail_AForbiddenReplyIsAFailedLookupThatDoesNotCarryTheToken`.

### 3.5 The party reference (TMF629 `engagedParty`)
Decision (owner, 2026-12-30, task `gap-025-customer-management-engaged-party-ref`): follow TMF. A Customer points to its person or company through `engagedParty`, a reference `{id, @referredType, href?}`, where `@referredType` is `Individual` or `Organization`. In Party Management (TMF632) an Individual and an Organization are separate resources with separate ids, so a party id never changes type. The type is therefore part of the reference, fixed for that party id, and not a second copy that can go stale. Customer Management does not re-read it from Party Management after onboarding.

*   **Storage**: unchanged. `customers.party_id` and `customers.party_type` are the two halves of the reference (no migration). The GDPR audit/erasure config keeps `party_type` in the kept columns of `customers` (migrations `000016`, `000018`): it is a classification, not personal data, and stays consistent with this model.
*   **Output**: every Customer JSON (reply of `cmd.customer.create`'s read-back, `query.customer.get`, search, and the `evt.customer.*` payloads) carries `engagedParty: {id, @referredType}` next to the flat `partyId` and `partyType`, which are kept so existing consumers (account-payment, customer-engagement, credit-check, pricing, the BFF) keep parsing unchanged. `engagedParty` is omitted when the customer has no party; `@referredType` is omitted when none was recorded. `href` is not emitted (the reference is optional in TMF and Party Management has no stable public URL here).
*   **Input** (`cmd.customer.create`, `cmd.customer.update`): `engagedParty: {id, @referredType}` or the flat `partyId` and `partyType`. Both spellings may be sent if they agree; a conflict is `INVALID_INPUT`. A `href` in the input is ignored.
*   **Validation**: a non-empty `@referredType` must be exactly `Individual` or `Organization`, else `INVALID_INPUT` (`engagedParty @referredType must be Individual or Organization`). When the party checker is configured, the party must exist and be usable, and a given type must equal the `@type` Party Management reports (`INVALID_INPUT`, `engagedParty @referredType does not match the type of the party`); a missing type is filled from Party Management. A create without a party id stores the (validated) type as given and emits no `engagedParty`.
*   **Re-pointing (decision)**: allowed through `cmd.customer.update`, because a sole trader who becomes a company is a new Organization party and the customer must follow it. The id and the type change together: sending `engagedParty` (or a flat `partyId`) with the new party stores `party_id` and `party_type` in one patch. The type alone cannot be patched (`INVALID_INPUT`), and re-sending the same party id with another type is rejected, because a party id never changes type. The new party is checked like at onboarding (exists, not deleted, not pending deletion), which the update did not do before. A flat `partyId` alone (what the self-service edit form sends) takes the type from Party Management.
*   **Effect on consumers of a re-point**: the update publishes `evt.customer.updated` with the full stored customer (the event this service already uses for every update), so `engagedParty`, `partyId` and `partyType` there are the new ones. `query.customer.get` and its summary `partyType` return the new type from the next read. Customer Engagement and Assurance read the type per request, so they follow at once. A consumer that cached `partyType` (for example from `evt.customer.created`) must refresh it from `evt.customer.updated`. The customer id, accounts and history stay; only the link to the party changes. The old party is no longer referenced by the customer: `evt.party.deletion_initiated` and `evt.party.deleted` for it no longer find this customer.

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

## 8. GDPR erasure (publisher side)

Contract: [`docs/architecture/PERSONAL_DATA.md`](../../../docs/architecture/PERSONAL_DATA.md) 4.8 to 4.11; runbook for operators:
[`docs/ERASURE_RUNBOOK.md`](../../../docs/ERASURE_RUNBOOK.md); event shapes: [`docs/interfaces/customer-erasure.json`](../../../docs/interfaces/customer-erasure.json).
The code is `internal/privacy` (the use case, on the shared kit `tmf/pkg/erasure`), `internal/infrastructure/postgres/erasure_store.go`
(the ledger and the audit/outbox statements), `internal/wiring` (assembly) and the commands `cmd/erasure-replay` and `cmd/erasure-void`.

**Request path** (`cmd.customer.delete`, or `evt.party.deleted` for each customer of the party). Authentication (the `Authorization`
header, `JWTMiddleware`) and authorisation (the BFF decides who may delete whom; this service trusts its validated command, as for every
other command) come first. Then:

1. **Existence check.** An unknown customer fails with `NOT_FOUND` and writes nothing, in particular no journal entry, unless its delete already committed (a `deleted` or `completed` request exists for its `customer_ref`): then the repeated command, for example a redelivery after a lost reply, answers `deleted` with that request. No other eligibility rule exists today; a rule that
   refuses an erasure belongs in `privacy.Service.Record`, before the intent.
2. **Intent**, one local transaction: a row in `erasure_requests` (state `committed`: request id, `customer_ref`, the id encrypted
   with the ledger key, the requester **kind** (`self`, `staff` or `system`, never an identifier: for a self-service erasure the acting user is the data subject), `expected_services`). A customer has at most one `committed` request (partial unique index), so a repeated command reuses it; the intent is recorded and the delete runs under one advisory lock per `customer_ref` (`ErasureStore.LockCustomer`) and the existence check is made under it, so two concurrent `cmd.customer.delete` of one customer leave one request, not an extra one voided afterwards; a `deleted` request is not reused, so a customer created again under the same id is erased by a new request. Every write of the erase path runs as `system.customer-management` (the audit `user_name` never names the data subject).
   Advisory locks: every advisory lock key is `hashtextextended` of a prefixed string (`customer-erasure-ref:<customer_ref>`, `customer-erasure-party:<party id>`; a new lock takes a new prefix), and the lock order is customer, then party, so a later lock cannot introduce an order inversion.
   There is no separate outbox retry row: the durable retry is a worker over the `committed` rows (below), which is the other option PERSONAL_DATA.md 4.11 item 2 allows.
3. **Journal entry** (`erasure.Writer.AppendRequest`, confirmed, idempotent key `requests/<ref>/<request id>`) **before** the delete. If the bucket cannot be written the
   request fails and the row stays `committed`, with `attempts` and `last_error` (no values, only causes).
4. **Delete**, one transaction through `erasure.GuardedDelete` (row lock, re-reads the state, does nothing for `voided` or `deleted`):
   `DeleteCustomer` (the children cascade), then `audit.redact_subject` (migrations 16 and 18), then `evt.customer.deleted`, then the removal of the `user` header from every outbox row that names the customer (the new row included), then the scrub of the customer's `evt.customer.created|updated|stateChange` outbox rows (`payload->>'id'`; the row becomes the never-relayed `DEAD`
   status, migrations 14 and 15), then state `deleted`. All or nothing.
5. **Confirmations** (`evt.privacy.customer.erased`) are stored per service; when every service in `expected_services` confirmed, the request is `completed`.

**Durable retry.** `privacy.Service.Worker` (started by `run`, every `ERASURE_RETRY_INTERVAL`, default 30 s) calls steps 3 and 4 for every `committed` row, so a caller that gives up, or a crash after the append, never leaves an orphan.
A failure that will not go away (the customer was deleted by another request after the intent) appends a signed **void entry** and marks the request `voided` (`erasure.GuardedVoid`); a database, bucket or broker failure is never voided, it stays pending and raises the alert.
The `erasure-void` command voids by hand (named reason, second approver, audited under the operator, refused once the delete committed). The second approver is an operational two-person rule, not an authenticated approval (decided on the follow-up task: the platform has no identity-backed operator flow; the approver is recorded in the ledger row (the signed journal entry names the operator), and the command refuses the same person whatever the case or spacing).

**Ledger retention.** `privacy.Service.LedgerPruner` (started by `run`, daily) deletes `completed` and `voided` rows whose `completed_at` or `voided_at` is older than `ERASURE_LEDGER_RETENTION` (PERSONAL_DATA.md 4.5 item 4: the backup retention plus 30 days, never under 90 days; a value under `2160h` stops the service). Unset (or an explicit `0`, the same), nothing is pruned and a warning is logged at start: the figure depends on the deployer's backup retention. `committed` and `deleted` rows are never pruned. The audit copies of the rows follow the platform audit period (`real-audit-log-retention`).

**Audit redaction (migrations 16 and 18).** Generated from `erasure.AuditRedactMigration` (a test fails if the committed SQL drifts from the kit). Per table it keeps only non-personal keys (state, type, timestamps; no name, contact,
address, token, free text, score or child id) and replaces the customer id by an `erased-<uuid>` tombstone; the tables dropped since (`tax_exemptions`, with its certificate number, and `applied_billing_rates`) are covered too. The function
grants `EXECUTE` to `CURRENT_USER`, the role that runs the migrations and that the service connects as (a literal role name would break a database whose login is not that role, such as the local compose database).
Migration 18 re-creates it with the kit's `PseudonymiseActor` opt-in (owner decision 2026-12-29): an `audit.logged_actions.user_name` equal to the customer's id (exact, case-sensitive match) becomes the tombstone id, so the customer's own self-service writes made before the erase no longer name them; staff and system names stay (a test with a case-different actor pins the exact match). Its down restores the body of migration 16.

**Audit redaction lookup indexes (migrations 19 to 24).** Without an index `audit.redact_subject` read all of `audit.logged_actions` in the erase transaction (4 to 6 s over a million rows, under the per-customer advisory lock). Migrations 19 to 23 are the kit's `erasure.AuditRedactIndexMigrations` (one single-statement `CREATE INDEX CONCURRENTLY IF NOT EXISTS` file each, no transaction, no `lock_timeout`): expression indexes on `original_data ->> 'customer_id'`, `new_data ->> 'customer_id'`, the same for `id` (the `customers` table), and `user_name`. Migration 24 re-renders the function with `IndexedLookup` (13 to 24 ms). A test pins every file to the kit's rendering and, on a database with audit rows, that an erase redacts the same rows before the indexes, with them, and with the function. Rolling back past migration 24 needs nothing: the older function is correct with the indexes present (it only does not use them), and the down files of 19 to 23 drop an index only. A failed build leaves an INVALID index that `IF NOT EXISTS` would skip: drop it by hand (`DROP INDEX CONCURRENTLY audit.<name>`) and rerun.

**Observability.** Gauges `customer_erasures_pending` and `customer_erasures_overdue` (open requests older than 72 hours) are read from the ledger at scrape time on `/metrics`; the alert is `customer_erasures_overdue > 0`.

**Backup and restore.** The ledger is in the database a restore rolls back; the journal is not. A customer created again with the same id after the request (its `created_at` is later than the request's `requested_at`) is left alone by the replay, which logs an error for the operator. `erasure-replay` (separate read-only credential) re-erases every journaled, unvoided customer that reappeared, restores the ledger row, republishes
`evt.customer.deleted` and exits when every expected service confirmed (BACKUP_RESTORE.md s.5 step 6).

**Configuration (fail closed).** `APP_ENV` (the dev keys only for `dev`, `development`, `test`, `local`), `ERASURE_REF_KEY`, `ERASURE_LEDGER_KEY` (+ `_VERSION`, `_KEYS_PREVIOUS`), `ERASURE_JOURNAL_*` (append-only credential),
`ERASURE_EXPECTED_SERVICES` (required: comma-separated service names, as they appear in the confirmations), `ERASURE_RETRY_INTERVAL` and `ERASURE_LEDGER_RETENTION` (optional). See `docs/PRODUCTION_SECRETS.md`. The service does not start without them.

**Customer ids.** The id is chosen by the caller on `cmd.customer.onboard` (an id-less create derives a UUID from the message's correlation id; the BFF's self-provisioning sends a random UUID). The ledger, journal and confirmations never hold the clear id (HMAC `customer_ref` and an encrypted id), because a caller could embed a direct identifier in it. The rule, which this service cannot enforce beyond the 1 to 255 length check: **an id must be opaque (a UUID or random token), never an e-mail address, name, phone or national id, or anything derived from them.** Callers (BFF, integrations) own it; the identity-provider claim that carries the id is `real-auth0-customer-id-claim` and must carry the opaque id. See `docs/ERASURE_RUNBOOK.md` section 7.

**Not here.** There is no tombstone ledger (`erased_customers`) in this service: it consumes no customer replica event, and an `onboard` of an id that was erased is a new customer. Provider-side deletion (identity provider, payment
vault, notification provider, credit bureau) is a port operation of `real-gdpr-erasure-external-systems`; this service holds no vaulted token of its own beyond `payment_methods.token`, which the delete removes.
The refund of leftover account credit (on request or at erasure) is the payout task's.
