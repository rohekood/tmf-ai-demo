# Final Implementation Plan: Event-Driven Fiber Platform

**Status**: APPROVED and implemented (every box below is checked against the code on `main`, except the Phase 5 CorrelationID trace, which no e2e test asserts; the order-to-cash landscape beyond this plan is tracked in `docs/ANALYSIS.md` s.2.6)
**Based on**: Analysis Findings (Topic Alignment, Mock Interfaces, RPC Gaps)
**Supersedes**: Previous partial plans `01` - `04`.

This document is the **Canonical Roadmap** for the implementation. It incorporates the strict 4-part topic naming convention (`type.domain.entity.action`) and addresses the architectural gaps identified in the analysis phase.

---

## Phase 1: Foundation & Infrastructure (The Backbone)
**Goal**: Establish the shared Event-Driven library and define the interfaces for external dependencies.

### 1.1 Shared Library (`pkg/rabbitmq`)
*   [x] **Initialize Module**: `tmf/pkg`.
*   [x] **Publisher**: Implement `Publish(ctx, topic, payload)`.
    *   **Constraint**: Must support 4-part topic routing keys.
    *   **Context**: Auto-inject `X-Correlation-ID`, `X-User-ID` into AMQP headers.
*   [x] **Consumer**: Implement `Consume(topic, handler)`.
    *   **Context**: Auto-extract AMQP headers into Go `context.Context`.
*   [x] **Topic Registry**: Define constant strings for all approved topics to prevent typos.
    *   `cmd.qual.eligibility.check`
    *   `evt.cart.session.updated`
    *   etc.

### 1.2 Infrastructure Topology
*   [x] **RabbitMQ Config**: Define Exchanges and DLQs. Delivered as `scripts/rabbitmq/definitions.json` (docker compose) with the domain exchanges `ex.domain.market`, `ex.domain.order`, `ex.domain.sales`, `ex.domain.service` and `ex.domain.commerce` plus a `.dlx`/`.dlq` pair per queue; the names `ex.market`/`ex.order`/`ex.inventory` of the first draft were never used.

### 1.3 Interface Definitions (The Contracts)
**Gap Fixed**: We need strict JSON contracts for the services we will mock (Inventory, GIS, Billing).
*   [x] **Create `docs/interfaces/inventory.json`**: Define `query.inventory.resource.capacity` (Request/Response) and `cmd.inventory.resource.reserve`.
*   [x] **Create `docs/interfaces/gis.json`**: Define `query.gis.geography.check`.
*   [x] **Create `docs/interfaces/billing.json`**: Define `cmd.payment.transaction.authorize`.

---

## Phase 2: Qualification Service (The Read Path)
**Goal**: Implement the "Scatter-Gather" Logic for Address Checks using the corrected topics.

### 2.1 Core Logic
*   [x] **Implement UseCase**: `CheckEligibility(Address)`.
    *   Use `errgroup` for parallel execution.
*   [x] **RPC Clients**: Implement `InventoryClient` and `GISClient` using the JSON contracts defined in Phase 1.3.

### 2.2 Event Wiring
*   [x] **Ingress**: Listen to `cmd.qual.eligibility.check`.
*   [x] **Egress**: Publish `evt.qual.checked`.

### 2.3 Mocks
*   [x] **Implement `mock-inventory`**: Simple consumer returning static capacity.
*   [x] **Implement `mock-gis`**: Simple consumer returning static polygon match.

---

## Phase 3: Shopping Cart & Pricing (The Reactive Path)
**Goal**: Implement the "Ping-Pong" choreography with **Real Catalog Data**.

### 3.1 Cart Service (`services/shopping-cart`)
*   [x] **Persistence**: Postgres + GORM + Transactional Outbox.
*   [x] **Topic Update**:
    *   Listen: `cmd.cart.item.add` (BFF), `cmd.cart.price.update` (Pricing).
    *   Emit: `evt.cart.session.updated`.
*   [x] **Optimistic Locking**: Enforce `version` check on price updates.

### 3.2 Pricing Service (`services/pricing`)
**Status: built (owner decision Q2, 2026-12-21)**: task `gap-023-pricing-service` built the service (replicas, tier discounts, versioned `cmd.cart.price.update`, cart consumer with stale protection); `gap-023-pricing-cart-reactive` added the cart's `CART_PRICING_SOURCE` switch (Pricing is the source in compose; `inline` stays the default in code and the chart until Pricing is deployed in the cluster, then `gap-023-pricing-cart-inline-removal` removes the inline path), `gap-023-tax-calculation` built VAT (one `PRICING_VAT_RATE`, exclusive, default 0 = no tax) and `gap-023-tier-discounts-to-pricing` moved the discounts out of qualification (offers carry base prices). `gap-023-pricing-campaigns` built campaigns as named discounts from an event-fed replica (`evt.campaign.*` -> `q.pricing.campaign.sync`); `gap-023-pricing-replica-backfill` rebuilds the price replica after downtime; the producing promotion service does not exist yet.

**Architecture Update**: Pure EDA (No RPC). Pricing maintains a local replica of price data.
*   [x] **Persistence**: Postgres table `price_lookup` (id, amount, currency, valid_for).
*   [x] **Catalog Consumer**:
    *   Listen: `evt.catalog.offering.created`, `evt.catalog.offering.updated`.
    *   Action: Upsert data into `price_lookup`.
*   [x] **Logic**:
    *   Receive `evt.cart.session.updated`.
    *   Query **Local** `price_lookup` table.
    *   Calculate Total (versioned, with tax and campaigns; customer-tier discounts live here, not in qualification).
    *   Emit `cmd.cart.price.update`.

---

## Phase 4: Order Capture Saga (The Write Path)
**Goal**: Implement the POCV Saga Orchestrator with the corrected Trigger Flow.

### 4.1 Trigger Flow
**Gap Fixed**: BFF triggers POCV, POCV locks Cart.
*   [x] **BFF**: Sends `cmd.order.checkout.submit` to POCV.
*   [x] **POCV**:
    1.  Receives Command.
    2.  Fetches Cart (RPC `query.cart.session.get`; the shared topic registry also names it `query.cart.get`).
    3.  Validates Cart State (and locks it via internal logic or command).

### 4.2 Saga Orchestration
*   [x] **State Machine**: Persist `SagaInstance` (Pending -> Reserving -> Paying -> Creating).
*   [x] **Step: Inventory**: Emit `cmd.inventory.resource.reserve`.
*   [x] **Step: Payment**: Emit `cmd.payment.transaction.authorize`.
*   [x] **Step: Order**: Emit `cmd.order.management.create`.

### 4.3 Compensation
*   [x] **Handle Failures**: Listen to `evt.payment.transaction.declined` -> Trigger `cmd.inventory.resource.release`.

---

## Phase 5: End-to-End Verification
*   [x] **Scenario**: "Happy Path Fiber Order".
*   [ ] **Trace**: Follow `CorrelationID` from BFF -> Qual -> Cart -> Pricing -> POCV -> Inventory -> Billing -> Order. Not verified end to end: the propagation mechanism exists (`pkg/rabbitmq/context.go`), but no e2e test asserts a `CorrelationID` across the hops (`tests/e2e/e2e_test.go` asserts only `X-User-ID` propagation).
