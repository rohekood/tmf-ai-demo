# Architecture: Shopping Cart Service (TMF663)

## Overview
The Shopping Cart Service is designed as a high-throughput, event-driven component responsible for managing the customer's intent-to-buy state. It strictly adheres to the project's **Clean Architecture** and **Transactional Outbox** patterns.

## 1. Core Principles

### 1.1 Context Propagation
**Requirement**: All methods MUST accept `context.Context` as the first parameter to ensure timeout control, cancellation propagation, and trace ID transport.

### 1.2 Asynchronous First
*   **No Synchronous Calculations**: Pricing, Inventory Checks, and Eligibility are performed asynchronously by external services.
*   **Eventual Consistency**: The Cart State displayed to the user may be "Pending Pricing" until the `evt.cart.priced` event is processed.

### 1.3 Data Consistency
*   **Transactional Outbox**: State changes (Cart DB) and Events (Outbox DB) are persisted in a single ACID transaction.
*   **Optimistic Locking**: Uses a `version` field to manage concurrent updates and the async pricing loop.

## 2. Communication Pattern

### 2.1 Ingress (Commands)
The service consumes commands via RabbitMQ (from BFF or Pricing Service).

| Topic / Subject | Payload Schema | Source | Description |
| :--- | :--- | :--- | :--- |
| `cmd.cart.session.create` | `CreateCartCmd` | BFF | Create a new session. |
| `cmd.cart.item.add` | `AddCartItemCmd` | BFF | Carries `customerId` (a uuid, optional; a non-uuid is dead-lettered), which the cart stores so Pricing can price by the customer's tier. **Pricing source** (`CART_PRICING_SOURCE`, see "Pricing source" below): with `pricing` the item is added unpriced (unit price 0, cart status `Pricing`, totals cleared) and `evt.cart.session.updated` asks Pricing; the qualification session and `product_prices` are not read. With `inline` (default) the cart prices the item itself: priced from the qualification session or, without one, from the price the cart synced from `evt.catalog.offering.created`. A synced price of 0 is a free offering and is added at 0. An offering with no synced price yet is NOT added at 0: the command fails with a retryable error (`ports.ErrPriceNotSynced`), is retried with the consumer's bounded backoff so the sync can land, then dead-lettered. The command is fire-and-forget (the BFF has answered 202), so the item is missing from the cart, never free, and the user is told why: when the consumer dead-letters an add command (permanent error or retries exhausted) its dead-letter hook (`handler.NewAddFailureHook`) records `evt.cart.item.add_failed` in the outbox with the command's user headers (see "Add failure event" below). The consumer is serial, so a retried `ErrPriceNotSynced` holds the cart command queue for about 3.5s per message (3 retries at 0.5s, 1s and 2s) before it dead-letters. |
| `cmd.cart.item.update` | `UpdateCartItemCmd` | BFF | Change quantity/config. |
| `cmd.cart.item.remove` | `RemoveCartItemCmd` | BFF | Remove an item. An RPC: replies when committed (also for an already-removed item), or `NOT_FOUND` for an unknown cart (acked after that reply, not dead-lettered: the caller already has its answer; only a reply that fails to publish is retried); needs a `replyTo`. `query.cart.get` for an unknown cart still replies `null` (not NOT_FOUND): the UI stores the cartId before the async add creates the cart and reads `null` as an empty cart. |
| `cmd.cart.price.update` | `UpdateCartPriceCmd` | Pricing Svc | Apply calculated prices to items/total. |
| `cmd.cart.session.checkout` | `CheckoutCartCmd` | BFF | Finalize and trigger Order Saga. |
| `evt.customer.deleted` | `{id}` ([`docs/interfaces/customer-erasure.json`](../../../docs/interfaces/customer-erasure.json)) | Customer Management | Erases the customer: deletes their carts, redacts the audit copies, scrubs the outbox (see "Customer erasure" below). Own durable queue `q.shopping-cart.customer.erasure` on `customer.events`. |

### 2.2 Egress (Events)
The service emits events to broadcast state changes.

| Topic / Subject | Payload Schema | Trigger |
| :--- | :--- | :--- |
| `evt.cart.session.created` | `Cart` | New cart created. |
| `evt.cart.session.updated` | `Cart` | Items added/removed/modified. **Triggers Pricing**. |
| `evt.cart.session.priced` | `Cart` | Prices applied successfully. |
| `evt.cart.session.checkout_initiated` | `CartCheckoutNotification` | Handover to POCV Saga. |
| `evt.cart.session.deleted` | `CartDeleteNotification` | Cart emptied/expired. |
| `evt.cart.item.add_failed` | `{eventType, cartId, offeringId, quantity, reason, message, failedAt}` ([`docs/interfaces/shopping-cart.json`](../../../docs/interfaces/shopping-cart.json)) | A `cmd.cart.item.add` was dead-lettered after the BFF had answered 202. Addressed to the command's user (see below). |
| `evt.privacy.customer.erased` | `{customerRef, service, outcome, erasedAt, counts}` ([`docs/interfaces/customer-erasure.json`](../../../docs/interfaces/customer-erasure.json)) | Confirmation of one erase, through the outbox to `privacy.events`. Carries the HMAC of the customer id, never the id, and the correlation id as its only header. |

#### Add failure event
`cmd.cart.item.add` is fire-and-forget, so a failure after the BFF's 202 would leave the item silently missing. The command consumer (`q.cart.commands`) is built with `rabbitmq.WithDeadLetterHook`: when it dead-letters a message (a permanent error at once, a transient one after its retries) the hook (`internal/adapter/handler/add_failure_hook.go`) turns an add command into `evt.cart.item.add_failed` with a `reason` (`PRICE_NOT_SYNCED`, `QUALIFICATION_SESSION_EXPIRED`, `QUALIFICATION_UNAVAILABLE`, `OFFERING_NOT_QUALIFIED`, `OFFERING_NOT_ELIGIBLE`, `CONFIGURATION_INVALID`, `CONFIGURATOR_UNAVAILABLE`, or `ADD_FAILED`). The event is written to the outbox (`outbox_events`, no cart row changes) with the headers of the consumed command (`X-User-ID`, `user`, `X-Correlation-ID`), so the relay publishes it as that user's event; the BFF's `/ws/events` hub delivers it only to that user's connections. It is best effort: a failed write is logged and the message is dead-lettered anyway. The event is late by the retry time (about 3.5s for `ErrPriceNotSynced`).

### 2.3 Queries (RPC)
*   **Queue**: `query.cart.session.get`
*   **Request**: `{"cartId": "uuid"}`
*   **Response**: `Cart` JSON.

### 2.4 Broker connection loss
The four consumers (`q.cart.commands`, `q.cart.catalog.sync`, `q.cart.rpc.v2`, `q.shopping-cart.customer.erasure`) run under `rabbitmq.Supervise` on one named connection (`tmf-shopping-cart`): when the broker drops it they are rebuilt on a fresh connection with exponential backoff, so the process never stays up without consumers. The publisher (`tmf-shopping-cart-publisher`) and the qualification RPC client redial on their own. `TestRun_ResumesConsumingAndPublishingAfterBrokerConnectionLoss` proves it against a broker that is told to `close_all_connections`.

## 3. Internal Architecture (Hexagonal)

```text
internal/
├── core/
│   ├── domain/             # Entities (Cart, CartItem, Price)
│   │   ├── cart.go         # Aggregate Root
│   │   └── errors.go       # Domain Errors
│   └── ports/              # Interfaces
│       ├── repository.go   # CartRepository
│       ├── publisher.go    # EventPublisher
│       └── usecases.go     # Primary Ports
│
├── usecase/                # Application Logic
│   ├── manage_items.go     # Add/Update/Remove logic
│   ├── update_price.go     # Handling Pricing callbacks
│   └── checkout.go         # State transition logic
│
└── adapter/
    ├── handler/            # RabbitMQ Consumers
    ├── repository/         # Postgres Implementation (GORM)
    └── worker/             # Outbox Worker
```

## 4. Data Model (PostgreSQL)

### 4.1 `carts` Table
| Column | Type | Notes |
| :--- | :--- | :--- |
| `id` | UUID | PK |
| `customer_id` | UUID | Nullable (Guest). Personal data (D2): the cart is deleted when the customer is erased (see "Customer erasure") |
| `status` | VARCHAR | Active, Pricing, CheckedOut |
| `version` | INT | For Optimistic Locking |
| `total_price_amount` | DECIMAL | GROSS (net + VAT): what the customer pays and what the order saga authorizes |
| `total_net_amount`, `total_tax_amount`, `tax_rate` | DECIMAL | Migration 000004. From Pricing's `totalPrice.netAmount/taxAmount/taxRate`; inline-priced carts have net = total, tax 0, rate 0 |
| `total_price_currency` | CHAR(3) | |
| `valid_for_end` | TIMESTAMP | TTL |

### 4.2 `cart_items` Table
| Column | Type | Notes |
| :--- | :--- | :--- |
| `id` | UUID | PK |
| `cart_id` | UUID | FK -> carts |
| `offering_id` | UUID | Reference to Catalog |
| `quantity` | INT | |
| `product_config` | JSONB | Selected characteristics. May carry a place id: personal data (D2), deleted with the cart; the audit copies never keep it |
| `item_price` | JSONB | Cached price details |
| `tax_rate` | DECIMAL(7,4) NULL | Migration 000006. The VAT rate Pricing answered for the recurring unit price; NULL = unknown (priced before the migration, or Pricing sent none), a real 0% is 0. Emitted as `itemPrice[recurring].taxRate`, omitted when NULL |

### 4.3 `outbox_events` Table
Standard Outbox table for reliable messaging. The `OutboxWorker` claims each batch (10 `PENDING` rows, oldest first) in one transaction with `SELECT ... FOR UPDATE SKIP LOCKED` and marks each published row in that transaction, so several replicas take disjoint rows and never publish the same event at once. A failed publish leaves its row `PENDING`; if the transaction cannot commit, the batch is published again (at-least-once).

**Retention.** Published rows are pruned: the relay never deletes what it published, so the shared `tmf/pkg/outbox.Pruner` (started by `run`, once an hour) deletes the `PUBLISHED` rows created more than `SHOPPING_CART_OUTBOX_RETENTION` ago (a Go duration parsed by `pkg/envconfig`, default `168h` (7 days), must be positive; an invalid value stops the service at start). `OutboxWorker.PruneOutbox` does the delete. Rows that are not `PUBLISHED` are never deleted, however old (`PENDING`). The age is the row's `created_at` (there is no published-at column; a row is relayed within a second of creation, so the difference is negligible). A failed pass is logged and retried on the next tick; shutdown waits for the pruner. The delete is served by the partial index `idx_outbox_published` on `created_at` `WHERE status = 'PUBLISHED'` (migration 7), so a pass reads only the rows it deletes and the index costs nothing for the unpublished ones.

The nullable JSONB `headers` column (migration `000003_outbox_headers`) holds the identity and correlation of the request that produced the event, following the GAP-012 contract in `docs/design/01_architecture_eda.md` s.4.2:
*   `Save` writes a JSON object with only the keys `user` and `X-User-ID` (the acting user: the consumed `X-User-ID`, else the `user` context value) and `X-Correlation-ID` (of the message being handled). Keys without a value are omitted, and the column is `NULL` when the request had neither a user nor a correlation id (and for rows written before the migration).
*   The caller's `Authorization` bearer token is never stored (the row sits at rest in the database), nor any claims or scopes.
*   The `OutboxWorker` re-attaches exactly those three keys to the context it publishes with, so `pkg/rabbitmq` puts them on the relayed message; any other stored key, in particular an `Authorization`, is ignored. Consumers of `evt.cart.*` events must therefore not require an `Authorization` header.

### 4.3a Retention of carts and of the erasure ledger (`real-shopping-cart-expiry-retention`)

`run` starts one retention job (`worker.RetentionJob`, stores in `repository.Retention`), at start and then every `SHOPPING_CART_PRUNE_INTERVAL` (default `1h`); shutdown waits for it, and a failed pass is logged and retried on the next tick.

* **Abandoned carts.** A cart is deleted, with its `cart_items`, when the latest of `valid_for_end`, `updated_at` and `created_at` is older than `SHOPPING_CART_ABANDONED_GRACE` (default `168h`, 7 days; a recommendation until the owner decides, task `real-shopping-cart-retention-owner-decision`). `valid_for_end` is set once, 24 hours after the first add, and never extended, so looking at it alone would delete a cart that is still being edited: the latest of the three keeps such a cart; a cart with none of the three is kept. The delete works in batches of `SHOPPING_CART_PRUNE_BATCH` carts (default `500`), at most `SHOPPING_CART_PRUNE_MAX_PER_PASS` carts per pass (default `10000`, at least 1; the last batch is cut to what the cap leaves, and the rest waits for the next tick, so the first pass on a large backlog ends and leaves the pool to the writers. Why the cap cannot starve pruning: at the default hourly interval the cap allows 24 x 10,000 = 240,000 carts a day, and a cart only becomes deletable after it has been idle for the whole grace, so in steady state the pruner has to delete what customers abandon each day. It keeps up as long as that stays under 240,000 carts a day; the expected volume is far below that, but no abandonment rate has been measured or forecast, so this is a capacity bound and not an observation. A pass that stops at the cap is not lost work: the remainder is picked up by the next tick, and a backlog after an outage drains at 10,000 carts an hour. If a pass deletes exactly the cap on every tick for days, raise `SHOPPING_CART_PRUNE_MAX_PER_PASS` or shorten `SHOPPING_CART_PRUNE_INTERVAL`), each batch in its own transaction as `system.shopping-cart`, selecting `FOR UPDATE SKIP LOCKED` so a cart a writer holds is left for the next pass. There is deliberately no index on the timestamps. Measured (PostgreSQL 15 in a container, 100,000 carts, none past the cutoff, the worst case because the whole table is read): one batch query takes about 105 ms (`EXPLAIN ANALYZE`, a scan of `carts_pkey` with the `GREATEST(...)` filter, about 100,000 buffer hits). `carts` holds live carts only (the pruner is what keeps it so), one pass costs one such scan when nothing is left, and it runs once an hour. Only 100,000 carts were measured (a run with 500,000 carts failed and was not repeated), so larger tables are a linear extrapolation of that one figure, not a measurement: at about 1 ms per 1,000 carts a table of 500,000 carts would cost roughly half a second a pass, under a second an hour, if the scan stays linear. An expression index on `GREATEST(valid_for_end, updated_at, created_at)` would add a write cost to every cart edit (the hot path, `updated_at` changes on each one) and a `CREATE INDEX CONCURRENTLY` migration, to save that. Revisit if `carts` grows into the millions or the pass time shows in the logs. The audit copies of the deleted rows follow the audit retention (13 months, `real-audit-log-retention`). When `real-audit-log-retention` implements its audit delete, it must keep `TestPruneCarts_TheAuditRowsOfAPrunedCartAreRedactedByALaterErasure` passing (it proves that a later erasure still redacts a pruned cart's audit rows), and reference that test as a decision on its task.
* **Expired carts inside the grace.** A cart whose `validFor.endDateTime` has passed but which is still inside the grace is served as stored by `query.cart.get`: same `status`, same `validFor`, not hidden and not rewritten (the handler test `Should serve a cart past its validity within the grace as stored`). TMF663 `ShoppingCart.validFor` (TimePeriod) says for how long the cart is valid, and `status` is the cart's lifecycle; the API defines no rule that an out-of-period cart must be hidden or reported as another status, and it has no "expired" status to report. So the resource says what is true (its validity ended) and the consumer decides; the grace is the window in which a customer can still come back to their cart and keep editing it (an edit moves the cart's clock, see above), after which the pruner deletes it (a later `query.cart.get` replies `null`, as for any unknown cart). Listing carts is not offered by this service.
* **Audit copies of pruned carts.** The pruner's deletes are audited as `system.shopping-cart` and the copies keep the customer id for the audit retention; a later erasure of the customer redacts them (it redacts by `customer_id` in `audit.logged_actions`, not through the live rows, so it finds no cart and still redacts). Test: `TestPruneCarts_TheAuditRowsOfAPrunedCartAreRedactedByALaterErasure`.
* **Erasure ledger.** `erased_customers` rows older than `ERASURE_LEDGER_RETENTION` are deleted with `erasure.LedgerPruneSQL` (PERSONAL_DATA.md 4.5 item 4: at least the backup retention plus 30 days, never under 90 days). Unset (the default) keeps the rows and logs a warning at start; a value under `2160h` stops the service, as in Customer Management.
* All four settings are Go durations or integers parsed by `pkg/envconfig`; an invalid value stops the service at start. The chart sets the first three in `env.extra`.

### 4.4 Customer erasure (`evt.customer.deleted`, `real-gdpr-erasure-shopping-cart`)
The contract is `docs/architecture/PERSONAL_DATA.md` s.4 (event shapes: `docs/interfaces/customer-erasure.json`); the shared kit is
`pkg/erasure`. A cart is operational data with no retention duty (class D2), so it is **deleted**, never anonymised: the legal record of what
was sold is the product order (order-management), not the cart.

*   **Consumer.** `q.shopping-cart.customer.erasure` is the service's own durable queue, bound to `customer.events` with `evt.customer.deleted`,
    with `q.shopping-cart.customer.erasure.dlx` and `.dlq` (`scripts/rabbitmq/definitions.json`, pinned by `cmd/server/topology_test.go`).
    `erasure.Handler` parses the body: not an object, an id that is not a string, blank or over 255 characters is `rabbitmq.Permanent`
    (dead-lettered without retries); a database failure is retried and the message acknowledged only after the commit.
*   **One transaction** (`repository.Eraser.EraseCustomer`, port `ports.CustomerEraser`), under a per-customer advisory lock. The erase is
    itself audited as `system.shopping-cart`: `app.current_user` is set to it as the first statement, whoever is in the request context (a
    self-service deletion carries the customer's own id, and the erase's own audit rows name the system, not the customer). Then:
    1.  the customer's `carts` and their `cart_items` are deleted (matched on `customer_id::text`, so an id that is not a uuid is
        `nothing_found`, not an error);
    2.  `audit.redact_subject` (migration 000009, rendered from the kit) redacts the audit rows in place, after the data change (the trigger
        copied the deleted rows). `carts` rows are found by `customer_id` and keep ids, status, totals, currency and timestamps; `cart_items`
        has no customer column, so its rows are found by the id of their cart (the function runs once per deleted cart with the same
        tombstone) and keep ids, offering, quantity, prices and timestamps; `cart_id` becomes the tombstone and `product_config` is dropped.
        A new column of either table is dropped from the audit copy until it is listed
        (`TestErasureAuditWhitelist_CoversEveryColumnOrDropsItOnPurpose`);
    3.  the outbox rows lose their personal data: a row whose payload names the customer (the whole cart on `evt.cart.session.updated` and
        `.priced`) loses its `headers` and its payload (`{"redacted": true}`), a row still PENDING moves to `DEAD`, which the relay never
        selects (`outbox_events.status` has no CHECK constraint, so no `erasure.OutboxStatusMigration`); a row addressed to the customer by
        header only (an `evt.cart.item.add_failed` of a command they sent: its payload has a cart id and an offering id, no customer) loses
        its headers and, when still waiting, becomes `DEAD`: nobody is left to tell. PUBLISHED rows older than the pruner's retention are
        the pruner's, but their headers go too;
    4.  the tombstone `erased_customers(customer_ref)` (migration 000008), `customer_ref` = HMAC of the id with `ERASURE_REF_KEY`;
    5.  the confirmation `evt.privacy.customer.erased` as an outbox row with the correlation id as its only header. The relay publishes that
        topic to `privacy.events`, and publishes it with the stored correlation id only (`confirmationContext`): even a row with user keys
        in its headers goes out without them. Outcome `erased` when any row changed, else `nothing_found`; counts per table (`carts`,
        `cart_items`, `audit.logged_actions`, `outbox_events`).
*   **Idempotent.** A second delivery finds nothing, adds no second tombstone and confirms again (`nothing_found`). An unknown customer is
    `nothing_found` and still writes the tombstone.
*   **Late writes** (s.4.5). Every cart write (`Save`, which `AddItem`, `RemoveItem` and `UpdatePrice` end in) checks the ledger inside its
    transaction, **after** taking the customer's advisory lock (the two-key form `pg_advisory_xact_lock(0x47445052, hashtext(ref))`: the
    single-key form belongs to the cart locks), so a write that read the ledger before the erase committed cannot commit its cart after the
    erase looked for the customer's carts, and an erase waits for a write in flight and then deletes what it stored. The locks of the cart's
    customer and of the acting user are taken in the order of their refs. Then:
    *   the cart's **customer** was erased: nothing is stored and no event queued, and the command is acknowledged (`cmd.cart.item.add` for an
        erased customer is dropped, not dead-lettered: there is nobody to report it to);
    *   the **acting user** (X-User-ID, else `user`) was erased, for a cart that is not theirs or has no customer: the write goes ahead as the
        system. The transaction's `app.current_user` is switched to `system.shopping-cart` before the first write and the outbox row is
        stored without `user` / `X-User-ID` (the correlation id stays), so neither the audit row nor the row's headers name the customer;
    *   an `evt.cart.item.add_failed` addressed to an erased user (the dead-letter hook, `eventStore.SaveEvents`) is not stored.
    The `user_name` of audit rows written **before** the erase (migration `000010`, the kit's `PseudonymiseActor` opt-in, owner decision 2026-12-29): `audit.redact_subject` replaces a `user_name` equal to the customer's id (exact, case-sensitive match) with the tombstone id; staff and system names stay.
    The function finds the subject's audit rows through five expression indexes on `audit.logged_actions` (`original_data ->> 'cart_id'` and `'customer_id'`, the same two on `new_data`, and `user_name`; migrations `000012` to `000016`, one `CREATE INDEX CONCURRENTLY` file each, the kit's `AuditRedactIndexMigrations`) instead of reading every audit row (measured by the kit: 4 to 6 s over 1 000 000 audit rows scanning, 13 to 24 ms indexed); migration `000017` re-renders it with `IndexedLookup`. Rolling back past `000017` needs nothing: the older function is correct with the indexes, only slow; a failed index build leaves an `INVALID` index to drop by hand (MIGRATIONS.md s.3). `audit_index_migrations_test.go` pins the files to the kit's rendering and the upgrade with audit rows in place.
*   **Not kept, and what is.** Nothing of the customer's cart is kept. Kept: the `erased_customers` ledger (HMAC only), the redacted audit
    rows (ids, status, totals, timestamps, a tombstone id, the customer's own `user_name` as the tombstone id), the `evt.privacy.customer.erased` outbox row and
    its published copy.
*   **Keys.** `ERASURE_REF_KEY` is required (`erasure.LoadConsumerKeys`): the service does not start without it unless `APP_ENV` is `dev`,
    `development`, `test` or `local` (a public development key and a warning); docker compose sets `APP_ENV=local`, the Helm chart reads the
    key from the Secret (`env.erasure`) and sets `APP_ENV` only when `env.appEnv` is given.

## 5. Technology Stack
*   **Language**: Go 1.24+
*   **Database**: PostgreSQL 16+ (GORM)
*   **Broker**: RabbitMQ (AMQP 0.9.1)
*   **Serialization**: JSON

## 6. Race Condition Handling
**Scenario**: User adds Item A. Cart emits `evt.cart.session.updated` (v1). User immediately adds Item B. Cart emits `evt.cart.session.updated` (v2). Pricing Service processes v1 and sends `cmd.cart.price.update` (for v1).

**Resolution**:
1.  Cart Service receives `cmd.cart.price.update` (for v1).
2.  UseCase loads Cart (Current Version = 2).
3.  Comparison: `cmd.for_version (1) != cart.version (2)`.
4.  Action: **Ignore/Drop** the command.
5.  Outcome: Pricing Service will eventually process v2 and send a new command (for v2), which will be accepted.

## One-time fee (`gap-008-onetime-fee-cart`)

An offering with a one-time fee (an install fee) is answered by Pricing as a separate `oneTime`
price next to the recurring one (owner decision 2026-12-24; `docs/interfaces/pricing.json`).
`cmd.cart.price.update` stores it per item (`cart_items.one_time_*`) and as the cart total
(`carts.total_one_time_*`, `one_time_tax_rate`, migration 000005); `0` means no fee. The recurring
columns and fields never include it. It is exposed as the TMF663 price lists `cartTotalPrice[]` and
`items[].itemPrice[]` of the cart (`query.cart.get`, `evt.cart.session.updated`, `evt.cart.session.priced`):
`cartTotalPrice` always has the recurring entry first and a `oneTime` entry only when there is a fee;
`itemPrice` is always present on an item (recurring first, then `oneTime` only on an item with a fee),
as TMF663 has it (always a list) and as `cartTotalPrice` is; the item shape POCV forwards to inventory
(`docs/interfaces/inventory.json`, key-exact) documents it, and a cart without a fee looks as before plus
the one recurring `cartTotalPrice` entry and the one recurring `itemPrice` entry per item. A `cmd.cart.price.update`
whose `totalPrice.oneTime` is present without any `itemPrices[].oneTime` (or the reverse) is stored as sent but
logged as a warning: Pricing computes both from the same items, so the pair is a Pricing bug, and rejecting it
would leave the cart in `Pricing` for good. A price update replaces the fee (a repriced cart
that lost it has none), is dropped when stale like the rest, and any add/remove clears the fee with
the other totals until Pricing answers. Shape: `docs/interfaces/shopping-cart.json`.

## Pricing source (`CART_PRICING_SOURCE`)

`inline` (the default in code and in the chart, `env.pricingSource`): the cart prices items itself
(qualification session price, else the synced `product_prices` row), exactly as before
gap-023-pricing-cart-reactive. This is the only mode that works where the Pricing service is not
deployed, and the cluster runs it until Pricing is (the cart image auto-deploys).
`pricing` (on in `docker-compose.yml`): the cart is a reactive state machine. Adding or removing an
item sets status `Pricing`, clears the totals and publishes `evt.cart.session.updated` (with
`customerId` and `version`); Pricing's `cmd.cart.price.update` for that version stores the unit
prices, the gross total and net/tax/rate, sets `Active` and publishes `evt.cart.session.priced`; an
answer for an older version is dropped. A cart Pricing cannot price (no customer, customer tier or
offering price replicated yet) stays in `Pricing`; the order saga refuses to charge a cart in
`Pricing`. An unknown value fails the startup. The inline path and `product_prices` are removed by
`gap-023-pricing-cart-inline-removal`, after Pricing is deployed (`raise-gitops-pricing-deployment-items`).

## Configuration check (`CART_CONFIGURATOR_URL`, `gap-025-cart-calls-configurator`)

Before an item is added, the cart asks the Product Configurator
(`POST /tmf-api/productConfigurationManagement/v4/checkProductConfiguration`, contract:
`services/product-configurator/docs/ARCHITECTURE.md` s.3) whether the cart's current lines **plus the
new one** may be bought together (`internal/adapter/configurator`, `usecase.WithConfigurationChecker`).

* **Disabled by default.** `CART_CONFIGURATOR_URL` unset or empty means no check, so the cart runs
  where the configurator is not deployed (the cluster has no chart for it yet,
  `gap-025-configurator-chart`) and a release of the cart never makes every add depend on another
  service. `docker-compose.yml` sets it to `http://product-configurator:8080`
  (`CART_CONFIGURATOR_URL=` empty there turns it off). A value that is not an absolute http(s) URL fails the startup
  rather than silently turning the check off.
* **Per add, not at checkout.** The user learns at the add which item conflicts, next to the item,
  and an invalid cart can never reach checkout. The HTTP call runs **before** the per-cart lock, on
  a snapshot of the cart, so a slow configurator holds no pooled DB connection and no cart row lock.
  Under the lock the cart's lines are compared with the checked ones; only if a concurrent command
  changed them is the check repeated (inside the lock, rare), so two concurrent adds still cannot each
  pass against a cart the other changes.
* **Fails closed.** Only a 200 with `state: "valid"` adds the item. A transport error, the 3s timeout,
  a 5xx (502 when the catalog is down), an unreadable body or an unknown `state` is `ErrConfiguratorUnavailable`:
  retryable (the consumer's bounded backoff), then dead-lettered.
* **Bounded stall (circuit breaker).** `q.cart.commands` is one serial consumer per replica, so a
  check that waits delays every customer's cart commands on that replica. Without a bound that is
  about 3.5s per add when the connection is refused and about 15.5s when the configurator hangs
  (3s timeout x 4 attempts plus backoff). The client therefore opens a circuit breaker after 3
  consecutive checks without a verdict: for 15s every check fails at once with
  `ErrConfiguratorUnavailable` (no HTTP call, still retryable and dead-lettered into
  `CONFIGURATOR_UNAVAILABLE`), then one probe is let through; a verdict closes it, no verdict keeps it
  open for another 15s. A hanging configurator costs the queue one burst of about 9s per 15s window,
  then only the backoff of a command. A configuration refusal (`state: "invalid"`) or a 4xx counts as "up" (the service answered); connection refused, timeouts and 5xx count as failures (no verdict). The in-lock re-check in `AddItem` (when a concurrent command changed the cart after the pre-check) still makes an HTTP call, inside the cart lock and bounded by the breaker; a no-verdict there is retryable and requeues the command. Per replica,
  in memory; thresholds are constants (`configurator.DefaultBreakerThreshold`, `DefaultBreakerCooldown`).
  A 4xx is permanent (the same request is rejected
  again). Nothing is ever added on a guess.
* **Reaches the user through the existing add-failure path.** A `state: "invalid"` answer is
  `ErrConfigurationInvalid` (permanent: dead-lettered at once) carrying the violations; the
  dead-letter hook reports `evt.cart.item.add_failed` with reason `CONFIGURATION_INVALID` and
  `message` = the configurator's violation messages (user-readable), or `CONFIGURATOR_UNAVAILABLE`
  with a standard text. The BFF relays the event to the user's `/ws/events`; the demo UI toast shows
  `message` for a reason it has no own copy for. No new binding, queue or event.
* A cart is checked with one line per cart item (the configurator merges lines of the same offering).
