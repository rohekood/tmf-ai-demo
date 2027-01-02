# Architecture: Qualification Service (TMF679)

## Overview
The Qualification Service is a stateless, reactive orchestration engine designed to determine the technical and commercial feasibility of a product offering at a specific location. Unlike CRUD-based services, it implements a **Scatter-Gather** pattern to parallelize queries to backend systems (GIS, Inventory, Catalog) to ensure low-latency responses for sales channels.

## 1. Core Principles
To maintain consistency with the wider system, strict adherence to these principles is required.

### 1.1 Context Propagation
**Requirement**: All methods across all layers (Domain, Infrastructure, Transport) MUST accept `context.Context` as their first parameter.

**Rationale**:
- **Timeout Control**: Critical for the Scatter-Gather pattern. If backend checks (e.g., Inventory) are too slow, the context deadline ensures the request fails fast rather than hanging the client.
- **Cancellation**: Allows the service to halt processing upon system shutdown.
- **Observability**: Carries trace IDs and other relevant metadata.

### 1.2 Error Handling
- Use domain-specific errors defined in `internal/core/domain/errors.go`.
- Map infrastructure-specific errors (e.g., RabbitMQ timeout, RPC failure) to domain errors at the boundary.
- Always wrap errors with `%w` to preserve context and type.

### 1.3 Resilience
- **Graceful Shutdown**: Implement `Close()` methods and use `sync.WaitGroup` to ensure all active processing completes before exit.
- **Timeouts**: Every external RPC call (GIS, Inventory) MUST have a strict timeout derived from the parent context.
- **Partial Failures**: The service must decide whether to fail the whole request or return "Unknown" if a non-critical backend fails (Configurable).
- **Broker connection loss**: The command (`q.qual.command`) and RPC (`q.qual.rpc`) consumers run under `rabbitmq.Supervise` on one named connection (`tmf-qualification`): when the broker drops it they are rebuilt on a fresh connection with exponential backoff, so the process never stays up without consumers. The publisher (`tmf-qualification-publisher`) and the RPC clients redial on their own. `TestRun_ResumesConsumingAndPublishingAfterBrokerConnectionLoss` proves it against a broker that is told to `close_all_connections`.
- **Capacity provider**: qualification's `query.inventory.resource.capacity` (always `CABINET_BERLIN_05` / `OLT_PORT`) is answered by `services/resource-allocation` from the `RS_PORT` pool (`gap-025-resource-inventory-followups`; `mock-inventory` is retired). The pools have no location, so the free count is that of the whole pool whatever the cabinet (`services/resource-allocation/docs/ARCHITECTURE.md` s.11); an empty pool answers `free: 0`, so the check is not feasible. Run `resource-allocation` (and its database) next to qualification, or the capacity RPC times out.
- **Mock** (`mock-gis`): they keep one connection and do not rebuild their topology; when the broker drops it they exit non-zero and the container's `restart: unless-stopped` policy starts a fresh process that declares everything again.
- **GIS provider**: qualification sends `query.gis.geography.check` and does not care who answers. `services/geo-address` answers it by default (compose); `mock-gis` answers the same query and runs under `--profile mock-gis` (stop `geo-address` first, never run both: `geo-address` refuses to start next to the mock and exits if it appears). See `services/geo-address/docs/ARCHITECTURE.md` s.3.

### 1.4 Logging
- Use structured logging (`log/slog`) with relevant attributes (`qualificationId`, `correlationId`).
- An address is personal data: no log line carries the street or house number (the check command, the eligibility check and the GIS cache hit log the city only). Tests: `TestCheckEligibilityUseCase_Check` ("never logged"), `TestRabbitMQHandler_HandleCheckCommand`, `TestCachedGISClient_HitLogsNoStreetOrNumber`. The GIS cache *key* (Valkey) is `<prefix>gis:polygon:v2:<hex SHA-256 of the normalized address>` (each of zip, city, street, number trimmed, and only the city lower-cased: exactly the normalization geo-address applies, so the cache never merges addresses a provider answers differently; `MockGISClient` and `cmd/mock-gis` compare the city the same way; every field is length-prefixed before hashing, so no character inside a field can move a boundary), so no key carries personal data; tests `TestCachedGISClient_KeyIsHashedNormalizedAddress`, `TestCachedGISClient_KeyFieldBoundaries`, `TestCachedGISClient_KeyMergesOnlyWhatProviderMerges`. The hash is plain SHA-256, not an HMAC: the value is one bit plus, when outside the footprint, the provider's reason (`1`, `0` or `0:<REASON>`; an older `0` entry reads back without a reason until it expires), Valkey sits on the internal network behind its password, and an HMAC would need a new secret in every environment; the hash only keeps addresses out of keys and tooling output (a determined holder of Valkey could still test guesses from a street list). Entries live 1 h (`gisCacheTTL`, was 24 h), which bounds how long an answer outlives a change of GIS provider or `GEO_UNSERVED_CITIES`; qualification does not know the provider, so there is no provider tag in the key. Bump `gisKeyVersion` to retire every entry. The old plaintext keys are never read again and expire within 24 h of the deploy (cold cache after rollout). To purge them at once, run (replace `<prefix>` with the configured key prefix, `<pw>` with the Valkey password): `valkey-cli -a "<pw>" --scan --pattern '<prefix>gis:polygon:*' | grep -v ':v2:' | while IFS= read -r k; do valkey-cli -a "<pw>" del "$k"; done` (a loop, not xargs: old keys held street names with spaces; tried against a Valkey holding an old-style key, a v2 key and a foreign key: only the old key was deleted).

### 1.5 Testing Standards
- **Mandatory Coverage**: All functionality must be covered by both **Unit Tests** (for domain logic/rules engine) and **Integration Tests** (for the scatter-gather flow).
- **Zero Regressions**: No code shall be merged without passing tests.

## 2. Communication Pattern
The service participates in a **Request-Response via Events** flow:

### 2.1 Scatter-Gather Pattern
1.  **Ingress**: Receives a `cmd.qual.eligibility.check` command.
2.  **Process (Scatter)**: Spawns concurrent RPC queries (using `errgroup`) to:
    *   **GIS Service**: Verify geographic footprint.
    *   **Inventory Service**: Verify port capacity.
    *   **Catalog Service**: Filter eligible offerings.
3.  **Process (Gather)**: Aggregates results into a final `EligibilityResult`.
4.  **Egress**: Publishes an `evt.qual.checked` event with the decision.

### 2.2 Message Topology

| Type | Topic / Subject | Description |
| :--- | :--- | :--- |
| **Input (Command)** | `cmd.qual.eligibility.check` | Request to check eligibility for an address. |
| **Output (Event)** | `evt.qual.checked` | Result of the check (Qualified/Unqualified). |
| **Input (Event)** | `evt.customer.deleted` | GDPR erasure of a customer (s.5.10), from the service's own queue `q.qualification.customer.erasure` (off until `QUALIFICATION_ERASURE_QUEUE` is set). |
| **Output (Event)** | `evt.privacy.customer.erased` | Confirmation of that erase, through the outbox, to `privacy.events` (an internal contract, `docs/interfaces/customer-erasure.json`; not a TM Forum event). |
| **Dependency (Query)** | `query.gis.geography.check` | RPC to GIS Service. |
| **Dependency (Query)** | `query.inventory.resource.capacity` | RPC to the Inventory provider: `services/resource-allocation`, from its `RS_PORT` pool (no location). |
| **Dependency (Query)** | `query.catalog.offering.filter` | RPC to Product Catalog Service. |

## 3. Interface Definition (AsyncAPI)

### 3.1 Input: Check Qualification Command
**Topic**: `cmd.qual.eligibility.check`
**Payload**:
```json
{
  "correlationId": "req-123",
  "replyTo": "q.bff.reply.123",
  "address": {
    "street": "Main St",
    "number": "55",
    "city": "Berlin",
    "zip": "10115"
  },
  "categoryFilter": ["Internet"]
}
```

### 3.2 Output: Qualification Checked Event
**Topic**: `evt.qual.checked`
**Payload**:
```json
{
  "correlationId": "req-123",
  "qualificationId": "Q_999",
  "status": "Qualified", // Qualified, Unqualified, Error
  "eligibleCategories": [
    {
      "id": "CAT_FIBER",
      "name": "Fiber Internet",
      "characteristics": {
        "MaxSpeed": "1000Mbps",
        "Technology": "GPON"
      }
    }
  ],
  "reason": null
}
```

## 4. Internal Architecture (Clean Architecture)
To ensure maintainability and testability, we strictly follow **Clean Architecture**. The application core is independent of frameworks (RabbitMQ).

### 4.1 Directory Structure
```text
internal/
├── core/                   # The Inner Ring (Pure Domain)
│   ├── domain/             # Entities & Value Objects
│   │   ├── models.go       # Address, EligibilityResult
│   │   └── rules.go        # Qualification Logic/Rules
│   └── ports/              # Interfaces (Input/Output Ports)
│       ├── ports.go        # Driver (UseCase) & Driven (Clients) interfaces
│
├── usecase/                # Application Business Rules
│   ├── check_eligibility.go # Use Case: CheckEligibility
│   └── ...
│
└── adapter/                # The Outer Ring (Implementation)
    ├── handler/            # Driving Adapters (RabbitMQ Consumers)
    ├── rpc/                # Driven Adapters (GIS/Inv/Catalog Clients)
    └── publisher/          # Driven Adapters (RabbitMQ Publisher)
```

### 4.2 Use Case Definition
The primary user intention "Check Eligibility" maps to `usecase.CheckEligibility`.
*   **Isolation**: Business logic depends ONLY on the Domain and Ports.
*   **Concurrency**: The Use Case manages the `errgroup` logic for parallel execution.

## 5. Qualification Session Architecture (TMF679 Extension)

> [!IMPORTANT]
> **Evolution**: The service is being extended from stateless to **session-based** to support TMF679 qualification sessions that carry catalog base prices (customer-tier discounts and tax are Pricing's).

### 5.1 Why Sessions?

**Problem**: If pricing is calculated separately in BFF (for display) and Shopping Cart (for cart), prices might differ → **legal liability**.

**Solution**: Qualification creates a **persistent session** with:
- Qualified offerings
- **Catalog base prices** (read once; customer-tier discounts and tax are applied by services/pricing when the cart is priced)
- Eligibility results
- Session ID (reusable)

### 5.2 Session Flow

#### Customer Browses Catalog

```mermaid
graph TB
    UI[UI] -->|1. Show offerings for address| BFF[BFF]
    BFF -->|2. Create qualification| Qual[Qualification Service]
    
    Qual -->|Query| GIS[GIS Service]
    Qual -->|Query| Catalog[Product Catalog]
    
    GIS -->|Address coverage| Qual
    Catalog -->|Offerings + base prices| Qual
    
    Qual -->|Store session| DB[(PostgreSQL)]
    
    Qual -->|3. Return sessionId + offerings + prices| BFF
    BFF -->|4. Display| UI
    
    style Qual fill:#e1f5ff
    style DB fill:#ffe1e1
```

#### Add to Cart Flow

```mermaid
sequenceDiagram
    participant UI
    participant BFF
    participant Cart as Shopping Cart
    participant Qual as Qualification
    
    UI->>BFF: Add offering (offeringId, sessionId)
    BFF->>Cart: cmd.cart.item.add (offeringId, sessionId, qty)
    
    Cart->>Qual: query.qual.session.get (sessionId)
    Qual->>Qual: Validate session not expired
    Qual-->>Cart: Return session with prices
    
    Cart->>Cart: Extract price from session
    Cart->>Cart: Store item in cart
    Cart-->>BFF: Success
    BFF-->>UI: Cart updated
    
    Note over Cart,Qual: Price from session = Price shown to customer
```

#### Complete E2E Flow

```mermaid
sequenceDiagram
    participant UI
    participant BFF
    participant Qual as Qualification
    participant Cart as Shopping Cart
    participant POCV as POCV Saga
    participant Catalog
    
    rect rgb(200, 220, 255)
        Note over UI,Catalog: Phase 1: Qualification
        UI->>BFF: Check offerings for address
        BFF->>Qual: cmd.qual.check (address, customerId)
        
        Qual->>Catalog: Get offerings + base prices
        Qual->>Qual: Store session (sessionId, offerings, prices)
        
        Qual-->>BFF: evt.qual.checked (sessionId, offerings with prices)
        BFF-->>UI: Display offerings + prices
    end
    
    rect rgb(200, 255, 220)
        Note over UI,POCV: Phase 2: Add to Cart
        UI->>BFF: Add to cart (offeringId, sessionId)
        BFF->>Cart: cmd.cart.item.add (offeringId, sessionId)
        
        Cart->>Qual: query.qual.session.get (sessionId)
        Qual-->>Cart: Return session with prices
        
        Cart->>Cart: Store item with price from session
    end
    
    rect rgb(255, 220, 200)
        Note over Cart,POCV: Phase 3: Checkout
        UI->>BFF: Checkout
        BFF->>POCV: cmd.order.checkout.submit (cartId)
        
        POCV->>Cart: query.cart.session.get (cartId)
        Cart-->>POCV: Return cart with prices
        
        POCV->>POCV: Store cart snapshot
        POCV->>POCV: Process order with prices from cart
    end
```

### 5.3 Session Data Model

```go
type QualificationSession struct {
    ID              string                 `json:"id"`
    CustomerID      string                 `json:"customerId"`
    Address         Address                `json:"address"`
    QualifiedOffers []QualifiedOffer       `json:"qualifiedOffers"`
    Status          string                 `json:"status"` // "QUALIFIED", "UNQUALIFIED"
    CreatedAt       time.Time              `json:"createdAt"`
    ExpiresAt       time.Time              `json:"expiresAt"` // 24 hours
}

type QualifiedOffer struct {
    OfferingID      string                 `json:"offeringId"`
    OfferingName    string                 `json:"offeringName"`
    Price           Price                  `json:"price"` // Catalog base price
    Eligibility     string                 `json:"eligibility"` // "QUALIFIED" | "NOT_AVAILABLE"
    Constraints     []string               `json:"constraints,omitempty"` // why NOT_AVAILABLE
}
```

**NOT_AVAILABLE offers.** `qualifiedOffers` lists every catalog offer for the requested
category, never only the orderable ones. An offer is `QUALIFIED` when the address is inside
the service area, has free ports and the offer could be priced; otherwise it is
`NOT_AVAILABLE` with human-readable `constraints`:

| Cause | Constraint | Session status |
|:------|:-----------|:---------------|
| Outside the GIS service area (GIS reason `OUT_OF_FOOTPRINT`, any other reason, or none, as mock-gis answers) | `Address outside service area` | `Unqualified` |
| Address not valid (GIS reason `INVALID_ADDRESS`, e.g. a missing street) | `Address not recognised: check street, number, zip and city` | `Unqualified` |
| No free ports | `No free ports at this address` | `Unqualified` |
| Pricing failed for that offer | `Pricing unavailable` (appended; price is zero, currency empty) | `Qualified` while at least one other offer is `QUALIFIED` |
| Pricing failed for every offer, or the catalog has no offers | `Pricing unavailable` per offer | `Unqualified` (see below) |

**A session is `Qualified` only if at least one offer is `QUALIFIED`.** When the address is in
the service area with free ports but no offer is orderable, the service downgrades the session
to `Unqualified` (session-level reason `No offering could be ordered at this address` on the
`evt.qual.checked` result, `eligibleCategories` empty). The per-offer `NOT_AVAILABLE` entries and
their constraints are still persisted, so the UI can explain each one; the cart and any other
consumer can rely on the session status alone instead of re-scanning the offers.

**Catalog seeding requirement.** The product-catalog migrations and `scripts/db-init.sql` start
with an empty `product_offerings` table, and against an empty catalog every address is
`Unqualified` (the demo shows "Service Not Available"), so an environment must hold at least one
sellable, `Active`, priced offering in the requested category (for example `Internet`).
The docker compose stack seeds one: the one-shot `catalog-seed` service
(`scripts/seed/seed-catalog.sh`) creates the `Internet` and `Fiber` categories, a specification and the offering
`Fiber Internet 1000` through the catalog RPC commands (`cmd.catalog.category.create`,
`cmd.catalog.specification.create`, `cmd.catalog.offering.create`), so the domain rules and outbox
events run. Qualification resolves the category name it is given (`Fiber` by default, or the first
`categoryFilter` entry) to the category id through `query.catalog.category.list` (cached for 30
seconds, `CategoryResolvingCatalogClient`) and queries `query.catalog.offering.by_category` with the
id; an unknown name yields no offers (Service Not Available) and a failing list is an error. The
offering therefore lists the ids of both categories, never their names. The seed also creates a `Devices` category and a `Wifi 6 Router` offering (not in `Fiber`, so it is never offered as an access line; it is linked to the service catalog's `RFS_CPE`, see `services/order-decomposition/docs/ARCHITECTURE.md`). The seed adds a second
offering, `Fiber Internet 500 Installed` (own specification, same two categories, so it qualifies
the same way), with a recurring monthly price and a `one_time` install fee of tax category
`reduced`. The seed is idempotent (lookup by name first) and opt-out with `SEED_CATALOG=false`. The
`tmf-gitops` dev environment is not seeded yet (tracked on that repository's board). The e2e suite
seeds its own offering with `seedProductOffering` before every qualification.

Offers of an `Unqualified` session keep their (best-effort) price. The session-level
`unavailabilityReason` stays on the `evt.qual.checked` event result for event consumers; it is
not persisted on the session, so the per-offer `constraints` are the reason the BFF/UI read.
Consumers must treat only `eligibility == "QUALIFIED"` as orderable (the shopping cart does).

```go

type Price struct {
    Amount          float64                `json:"amount"`
    Currency        string                 `json:"currency"`
    TaxIncluded     bool                   `json:"taxIncluded"`
}
```

### 5.4 New RPC Endpoints

| Topic | Direction | Purpose |
|:------|:----------|:--------|
| `query.qual.session.get` | IN (RPC) | Shopping Cart queries session by ID |
| `query.qual.session.validate` | IN (RPC) | Validate session is still valid |

### 5.5 Session Storage

**Options:**
- **Redis**: Fast, TTL support, but ephemeral
- **Postgres**: Durable, auditable, but slower

**Recommendation**: **Postgres** for legal compliance and auditability.

**Database Schema:**
```sql
CREATE TABLE qualification_sessions (
    id UUID PRIMARY KEY,
    customer_id UUID NOT NULL,
    address JSONB NOT NULL,
    qualified_offers JSONB NOT NULL,
    status VARCHAR(50) NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT NOW(),
    expires_at TIMESTAMP NOT NULL,
    INDEX idx_customer_id (customer_id),
    INDEX idx_expires_at (expires_at)
);
```

### 5.6 Implementation Changes

**Qualification Service:**
1. Add PostgreSQL database (currently stateless)
2. Add repository layer for session persistence
3. Read the catalog base price per offer (no customer lookup, no discount: those are Pricing's)
4. Add RPC handler: `query.qual.session.get`
5. Add RPC handler: `query.qual.session.validate`

**Shopping Cart Service:**
1. Accept `qualificationSessionId` in `cmd.cart.item.add`
2. Add Qualification RPC client
3. Query qualification session for prices
4. Remove independent pricing calculation

**BFF Service:**
1. Display `sessionId` to UI (for debugging)
2. Pass `sessionId` when adding to cart

### 5.7 Benefits

✅ **Legal Compliance**: Price shown = price charged (same session)
✅ **TMF Aligned**: Qualification is the pricing authority
✅ **Performance**: Calculate once, reuse many times
✅ **Auditable**: Sessions persisted with timestamp
✅ **Consistency**: Single source of truth

### 5.8 Open Questions

1. **Session Expiry**: How long should qualification sessions be valid? (Recommendation: 24 hours)
2. **Price Changes**: What if catalog price changes after qualification? (Options: notify customer, invalidate session)
3. **Session Cleanup**: How to handle expired sessions? (Recommendation: background job)
4. **Backward Compatibility**: Can we add this without breaking existing flow? (Yes, make sessionId optional initially)

---

### 5.9 Outbox and its retention
`evt.qual.checked` is written to `outbox_events` in the transaction of the session it announces and relayed to RabbitMQ by the `OutboxWorker` (a row is claimed `IN_FLIGHT` under a lease and marked `PUBLISHED` once the broker confirmed it). **Retention**: published rows are pruned: the relay never deletes what it published, so the shared `tmf/pkg/outbox.Pruner` (started by `run`, once an hour) deletes the `PUBLISHED` rows created more than `QUALIFICATION_OUTBOX_RETENTION` ago (a Go duration parsed by `pkg/envconfig`, default `168h` (7 days), must be positive; an invalid value stops the service at start). `OutboxWorker.PruneOutbox` does the delete. Rows that are not `PUBLISHED` are never deleted, however old (`PENDING`, `IN_FLIGHT`). The age is the row's `created_at` (there is no published-at column; a row is relayed within a second of creation, so the difference is negligible). A failed pass is logged and retried on the next tick; shutdown waits for the pruner. The delete is served by the partial index `idx_outbox_published` on `created_at` `WHERE status = 'PUBLISHED'` (migration 8), so a pass reads only the rows it deletes and the index costs nothing for the unpublished ones.

Configuration of the process (environment only): `POSTGRES_URL`, `RABBITMQ_URL`, `REDIS_ADDR`, `HTTP_PORT` (default 8080; the probes `/healthz`, `/readyz`, `/health`), `QUALIFICATION_OUTBOX_RETENTION` (Go duration, default `168h`, must be positive), `QUALIFICATION_SESSION_GRACE` (Go duration, default `24h`, must be positive) and `QUALIFICATION_SESSION_PRUNE_INTERVAL` (Go duration, default `1h`, must be positive) (section 5.11), and the `DB_*` pool settings of `pkg/dbpool`.

### 5.10 GDPR erasure (`real-gdpr-erasure-qualification`)
Contract: `docs/architecture/PERSONAL_DATA.md` section 4; event shapes `docs/interfaces/customer-erasure.json`.
`qualification_sessions` holds the customer id and the street address the customer typed (class D1/D2:
operational, no legal retention duty), so on erasure the customer's sessions are **deleted**, not anonymised.
The price the customer saw is kept by the cart and the quote, which anonymise their own copies.

* **Consumer.** `evt.customer.deleted` (`{"id": ...}`) on the exchange `customer.events`, on the durable queue
  named by `QUALIFICATION_ERASURE_QUEUE` (`q.qualification.customer.erasure`, dead-letter exchange
  `q.qualification.customer.erasure.dlx`, DLQ `.dlq`, binding `customer.events -> q.qualification.customer.erasure :
  evt.customer.deleted`, all in `scripts/rabbitmq/definitions.json`). A malformed body is dead-lettered without
  retries, a database failure is retried (`erasure.Handler`). **The consumer is off while the variable is unset**
  (a warning is logged at start, and no ledger is checked): the chart and the compose file must set it together
  with `ERASURE_REF_KEY` (and `APP_ENV` outside production), and tmf-gitops must declare the queue, because
  production declares queues passively. That wiring is the task `real-gdpr-erasure-qualification-followups`. With
  the consumer on, the service does not start without `ERASURE_REF_KEY` (`erasure.LoadConsumerKeys`).
* **One transaction** (`postgres.Eraser.EraseCustomer`, as `system.qualification`, under the customer's advisory
  lock): deletes the customer's `qualification_sessions`; redacts the customer's `audit.logged_actions` rows in
  place (`audit.redact_subject`, migration 000010: a redacted session row keeps `id`, `status`, `created_at` and
  `expires_at`; `address` and `qualified_offers` are dropped; `user_name` equal to the customer's id becomes the
  tombstone id, PERSONAL_DATA.md 4.8); scrubs the `outbox_events` rows written on behalf of the customer (stored
  header `X-User-ID` or `user` equals the customer: payload replaced by `{"redacted": true}`, the rows still
  `PENDING`, `FAILED` or `IN_FLIGHT` become `DEAD`, which the relay never claims, and published rows younger than
  `QUALIFICATION_OUTBOX_RETENTION`; the user is removed from the headers of every such row whatever its age);
  writes the tombstone (`erased_customers`, migration 000009: only HMACs, so it carries no audit trigger); queues
  `evt.privacy.customer.erased` in the outbox (no user header; the relay publishes it to `privacy.events`).
  Outcome `erased` when anything changed, else `nothing_found`; a second delivery changes nothing and confirms
  again. Counts: `qualification_sessions`, `audit.logged_actions`, `outbox_events`, `outbox_events.headers`.
  The id is canonicalised (`erasure.CanonicalCustomerID`); an id that is not a uuid cannot be in the uuid column,
  so the delete is skipped for it and the rest of the erase still runs.
* **Late writes** (PERSONAL_DATA.md 4.5). `CheckEligibility` for an erased customer: the session repository
  checks the ledger under the customer's lock in the transaction that would store the session, and returns
  `domain.ErrCustomerErased`; the use case then stores **neither the session nor its `evt.qual.checked`** and
  acknowledges the command. A write whose acting user (`X-User-ID`) is an erased customer is audited as
  `system.qualification` and stores no user in its outbox headers (`TxManager.RunAs`). Anonymous checks
  (no customer id) are never blocked. The outbox headers store the user in canonical form so the erase's exact
  match finds it.
* **Not covered here.** Sessions without a customer (anonymous checks) hold an address but no link to a
  customer; an erase cannot reach them. The retention job of section 5.11 deletes them (and every other
  session) once they have expired.
* **Migrations 000009 and 000010.** Both set `lock_timeout = '5s'`. 000009's down file drops the ledger
  (`-- LOSSY`): rolling back past it needs a backup first, because an erased customer's late command could then
  store a session again (`docs/architecture/MIGRATIONS.md` s.4, `docs/BACKUP_RESTORE.md`); 000010's down drops
  the two audit functions (nothing is lost, the redaction stops working). The SQL is the kit's templates
  rendered once (`TestErasureMigrations_AreTheKitsTemplatesRendered` fails when the template changes).
* **Migrations 000012 to 000015: the audit lookup indexes.** `audit.redact_subject` (000010) read every row of
  `audit.logged_actions` on each erase (4 to 6 s over 1 000 000 audit rows, under the customer's advisory
  lock). 000012 to 000014 are one `CREATE INDEX CONCURRENTLY IF NOT EXISTS` file each (no `lock_timeout`, no
  transaction: `docs/architecture/MIGRATIONS.md` s.3): expression indexes on `original_data ->> 'customer_id'`,
  `new_data ->> 'customer_id'` and `user_name` (the actor is pseudonymised). 000015 re-renders the function with
  `IndexedLookup` (13 to 24 ms over the same rows); its down restores the 000010 rendering. Rolling back past 000015
  needs nothing: the older function is correct with the indexes in place, only slow; the index downs drop
  indexes only (no data is lost). A failed concurrent build leaves an `INVALID` index that `IF NOT EXISTS`
  would skip: `DROP INDEX CONCURRENTLY audit.<name>` and rerun. The files are the kit's rendering
  (`TestErasureMigrations_AreTheKitsTemplatesRendered`); the older image still works after the up (the files add
  indexes and swap a function with the same signature and result).

Configuration of the erase: `QUALIFICATION_ERASURE_QUEUE`, `ERASURE_REF_KEY`, `APP_ENV`
(`docs/PRODUCTION_SECRETS.md`).

### 5.11 Retention of the sessions (`real-qualification-session-expiry-retention`)
A session is created with `expires_at` = 24 hours after the check (TMF679 has no lifecycle for a qualification
beyond its validity, so the period is this service's decision). The row holds the street address the customer
typed (PERSONAL_DATA.md 3.8), so it must not outlive its usefulness:

* **Refused on read.** `SessionRepository.Get` (the `query.qual.session.get` RPC) returns
  `domain.ErrSessionExpired` (reply `NOT_FOUND`, "session expired") for a session whose `expires_at` has passed.
  The database decides, with `now() AT TIME ZONE 'UTC'` (the columns are `TIMESTAMP`, UTC wall clock), the same
  expression the pruner uses, so a session the RPC refuses is exactly one the pruner will delete once the grace
  period has passed, whatever the clock of a replica says. `FindExpired` uses the same clock.
* **Deleted after a grace period.** The job (`usecase.PruneSessions`, over `postgres.SessionPruner`) deletes the
  sessions whose `expires_at` is older than `QUALIFICATION_SESSION_GRACE` (a Go duration parsed by
  `pkg/envconfig`, default `24h`, must be positive; an invalid value stops the service at start), at start and
  every `QUALIFICATION_SESSION_PRUNE_INTERVAL` (default `1h`, must be positive). The grace period is a
  recommendation, not a decided business value (nothing needs a session after it is refused; a day lets an
  operator look at a session a customer complained about), so it is configuration. A session with a customer id
  and an anonymous one (no customer id) are treated alike. The delete is served by
  `idx_qualification_sessions_expires_at`.
* **Short transactions.** 200 sessions per transaction, as `system.qualification` (`TxManager.RunAs`), the rows
  locked `FOR UPDATE SKIP LOCKED` so replicas do not wait for each other. The same transaction redacts the audit
  copies of what it deleted: `audit.redact_sessions` (migration 000011, `SECURITY DEFINER`, one pass over
  `audit.logged_actions` per batch) finds them by the session's own id (an anonymous session has no customer id
  for `audit.redact_subject` to find), keeps `status`, `created_at` and `expires_at` and replaces the id by a
  tombstone id, exactly the whitelist of the erase (`address`, `qualified_offers` and `customer_id` are dropped,
  `query` is nulled). A session is never deleted with its audit copy left behind: if the redaction fails the
  batch rolls back. The audit rows' `user_name` is not touched (a customer's own writes carry their id there):
  the erase of that customer, when it comes, pseudonymises it.
* **Failure and shutdown.** A failed run is logged (`session retention job failed`) and retried at the next tick
  (the job is idempotent); the log line of a successful run holds a count, never an address. Shutdown cancels the
  job's context and `run` waits for it.
* **Migration 000011** only adds the function (`lock_timeout = '5s'`); its down file drops it. Old code on the new
  schema is unaffected, new code on the old schema would fail the prune (the redaction function is missing) and
  not delete anything.

## 6. Technology Stack
- **Languages**: Go 1.23+
- **Messaging**: RabbitMQ (AMQP 0.9.1)
- **Database**: PostgreSQL 16+ (for qualification sessions)
- **Caching**: Redis (Optional, for GIS Polygon caching).

## 7. Deployment Diagram
```mermaid
graph LR
    Client["BFF / Client"] -- "cmd.qual.eligibility.check" --> Broker(("RabbitMQ"))
    Broker -- "cmd.qual.eligibility.check" --> QualSvc["Qualification Svc"]
    
    QualSvc -- "RPC: CheckPolygon" --> Broker
    Broker -- "RPC" --> GISSvc["GIS Service"]
    
    QualSvc -- "RPC: CheckPorts" --> Broker
    Broker -- "RPC" --> InvSvc["Inventory Service"]
    
    QualSvc -- "evt.qual.checked" --> Broker
```
