# TMF Platform

## 1. Project Goal

The goal of this project is a production telecommunications order-to-cash platform built on industry standards (TM Forum Open APIs) with Event-Driven Architecture and CQRS. External systems (billing, GIS, payment and so on) sit behind ports with a documented contract; mock providers exist only for test and staging environments.

The code is developed with LLM assistance under human review.

## 2. Overview of Application

The application implements a subset of the TM Forum (TMF) Open APIs, covering the full lifecycle from product discovery to order submission in a telecommunications context. It started with the seven main services below; the order-to-cash services added since (Pricing, Order Management, Product Inventory, Quote, Credit Check, Service Catalog and the mock providers) are listed with their status in `docs/ANALYSIS.md` section 2.6.

### Services

1.  **Party Management Service (TMF632)**:
    *   **Role**: Manages identity information for **Individuals** and **Organizations**.
    *   **Key Features**: Party lifecycle (Create, Update, Delete), Contact Mediums, Identifications, and External References.
    *   **Source of Truth**: Serves as the central registry for "Who" a user is.

2.  **Customer Management Service (TMF629)**:
    *   **Role**: Manages the business relationship between the Enterprise and a Party.
    *   **Key Features**: Customer onboarding, Account management, Credit Profiles, and Tax Exemptions.
    *   **Dependency**: Every Customer record must reference an existing Party from the Party Management Service.

3.  **Product Catalog Management (TMF620)**:
    *   **Role**: Source of truth for commercial product offerings, specifications, and categories.
    *   **Key Features**: Full CRUD for Catalogs, Categories, Product Specifications, and Product Offerings (including pricing, attachments, and advanced filtering).

4.  **Qualification Service (TMF679)**:
    *   **Role**: Determines the technical and commercial eligibility of a product offering at a specific location.
    *   **Key Features**: **Scatter-Gather** pattern for parallel eligibility checks (GIS, Inventory, Catalog); **session-based** qualification to lock in customer-specific prices once and reuse them across the cart and checkout flow.

5.  **Shopping Cart Service (TMF663)**:
    *   **Role**: Manages transient customer selection state.
    *   **Key Features**: Item add/update/remove, optimistic locking for concurrent price updates, Transactional Outbox for reliable event publishing, and RPC endpoint for POCV to read the cart snapshot.

6.  **Product Order Capture & Validation (POCV — TMF C002/TMF622)**:
    *   **Role**: Central **Saga Orchestrator** for the checkout distributed transaction.
    *   **Key Features**: Coordinates stock reservation, payment authorization, and order creation across multiple services via asynchronous commands; compensates (rollback) on any failure; Timeout Monitor to detect and resolve stuck sagas.

7.  **Self-Service UI & BFF**:
    *   **Role**: A modern web interface for users to interact with the system.
    *   **Frontend**: React 19 application (Vite, TypeScript, TanStack Query) providing management pages for all entities.
    *   **Backend-for-Frontend (BFF)**: A Go service that acts as an API Gateway, handling Authentication (Auth0) and translating synchronous HTTP requests from the UI into asynchronous RabbitMQ messages for the backend services.

## 3. Architecture Overview

The system is built on a **100% Asynchronous, Event-Driven Architecture (EDA)** following **TM Forum ODA** standards.

### Core Principles
*   **Asynchronous Communication**: All inter-service communication happens via **RabbitMQ**. There are no direct HTTP calls between the core microservices.
*   **Command Query Responsibility Segregation (CQRS)**:
    *   **Commands (Write)**: Handled via distinct command topics (e.g., `cmd.party.create`, `cmd.catalog.offering.create`).
    *   **Events**: State changes are broadcasted as events (e.g., `evt.party.created`, `evt.cart.session.updated`).
    *   **Queries (Read)**: Handled via an **Async Request-Reply (RPC)** pattern over RabbitMQ to support data retrieval without REST endpoints.
*   **Clean / Hexagonal Architecture**: Every service follows a strict `core → usecase → adapter` layering. Domain logic has zero dependencies on infrastructure frameworks (GORM, AMQP, Gin).
*   **Transactional Outbox**: All services persist domain entities and outbox events in the same ACID transaction, guaranteeing at-least-once event delivery to RabbitMQ.
*   **Statelessness**: All services, including the BFF and UI, are designed to be stateless and horizontally scalable.
*   **Context Propagation**: Distributed tracing and timeouts are managed by propagating `context.Context` across all layers.

### High-Level Diagram

```mermaid
graph LR
    User[User Browser] -->|HTTPS| UI[React UI]
    User -->|HTTPS - API| BFF[Go BFF]
    BFF -->|RPC / Commands| RMQ((RabbitMQ))

    RMQ -->|cmd / query| Party[Party Mgmt\nTMF632]
    RMQ -->|cmd / query| Customer[Customer Mgmt\nTMF629]
    RMQ -->|cmd / query| Catalog[Product Catalog\nTMF620]
    RMQ -->|cmd / query| Qual[Qualification\nTMF679]
    RMQ -->|cmd / query| Cart[Shopping Cart\nTMF663]
    RMQ -->|cmd / query| POCV[POCV Saga\nTMF622]

    Party    -->|Events| RMQ
    Customer -->|Events| RMQ
    Catalog  -->|Events| RMQ
    Qual     -->|Events| RMQ
    Cart     -->|Events| RMQ
    POCV     -->|Events| RMQ

    Party    -->|Persist| DB_P[(Party DB)]
    Customer -->|Persist| DB_C[(Customer DB)]
    Catalog  -->|Persist| DB_CAT[(Catalog DB)]
    Qual     -->|Persist| DB_Q[(Qual Sessions DB)]
    Cart     -->|Persist| DB_CART[(Cart DB)]
    POCV     -->|Persist| DB_POCV[(Saga DB)]
```

### End-to-End Order Flow

The following sequence shows how services collaborate from product discovery to order submission:

```mermaid
sequenceDiagram
    actor User
    participant BFF
    participant Qual as Qualification (TMF679)
    participant Catalog as Product Catalog (TMF620)
    participant Cart as Shopping Cart (TMF663)
    participant POCV as POCV Saga (TMF622)

    User->>BFF: Check offers for address
    BFF->>Qual: cmd.qual.eligibility.check (address, customerId)
    Qual->>Catalog: RPC — query.catalog.offering.list
    Qual->>Qual: Calculate customer-specific prices & persist session
    Qual-->>BFF: evt.qual.checked (sessionId, offers + prices)
    BFF-->>User: Display eligible offers with prices

    User->>BFF: Add to cart (offeringId, sessionId)
    BFF->>Cart: cmd.cart.item.add (offeringId, sessionId)
    Cart->>Qual: RPC — query.qual.session.get (sessionId)
    Qual-->>Cart: Session with locked prices
    Cart->>Cart: Persist item with price from session

    User->>BFF: Checkout
    BFF->>POCV: cmd.order.checkout.submit (cartId)
    POCV->>Cart: RPC — query.cart.session.get (cartId)
    POCV->>POCV: Reserve stock → Authorize payment → Create order
    POCV-->>BFF: evt.saga.lifecycle.update (COMPLETED)
    BFF-->>User: Order confirmed
```

### Key Patterns

*   **RPC over RabbitMQ**: The BFF and inter-service calls simulate synchronous responses by listening to exclusive reply queues, allowing callers to await a response even though the backend is purely async.
*   **Saga Pattern (Orchestration)**: The POCV service is a stateful saga orchestrator that coordinates stock reservation, payment authorization, and order creation. It handles compensation (rollback) when any downstream step fails and includes a Timeout Monitor for stuck sagas.
*   **Scatter-Gather**: The Qualification service fans out concurrent RPC queries to GIS, Inventory, and Catalog services using `errgroup`, then aggregates the results into a single eligibility decision.
*   **Session-Based Pricing**: Qualification persists a session containing customer-specific prices in PostgreSQL. The Shopping Cart and POCV read this session via RPC to guarantee that the price shown to the customer is identical to the price charged.
*   **Transactional Outbox**: All state mutations (DB entity + outbox event) are written in a single transaction. A background worker polls the outbox and publishes events to RabbitMQ, ensuring no event is lost even if the broker is temporarily unavailable.
*   **Safe Dynamic Queries**: Strict patterns are enforced in the codebase to prevent SQL injection during dynamic filtering, using explicit switch-case column mapping instead of string interpolation.

**External systems.** OSS systems and third-party services (NMS, notification channel, credit bureau, payment gateway, GIS, WFM, network inventory) sit behind ports and are external; the provider contracts are in [docs/interfaces/external](docs/interfaces/external/README.md).

## 4. Deployment Overview

### Local Development
The project includes a `docker-compose.yml` file for easy local setup.
```bash
docker-compose up --build
```
This spins up:
- Postgres (shared database server, separate DBs per service)
- RabbitMQ (Message Broker)
- Party Management Service (TMF632)
- Customer Management Service (TMF629)
- Product Catalog Management Service (TMF620)
- Self-Service UI & BFF

Qualification, Shopping Cart, POCV, Valkey and the mock GIS/Inventory providers are included too.

**Reference data (not a migration).** Migrations are schema only: a new database has an empty catalog and no policy. The `catalog-seed` service first runs `scripts/seed/seed-reference-data.sh all`, which loads the service catalog specifications `CFS_HSI`, `RFS_GPON` and `RFS_CPE` and the three Product Configurator policies (idempotent SQL, `scripts/seed/service-specs.sql` and `scripts/seed/product-configurator-policies.sql`); operators run the same script against their own databases, see `scripts/seed/README.md`.

**Catalog seed.** Qualification reports an address `Unqualified` ("Service Not Available") when the catalog holds no orderable offering, so the compose stack ships a one-shot `catalog-seed` service (`scripts/seed/seed-catalog.sh`). After the catalog service is up it creates, through the catalog RPC API (`cmd.catalog.*` via the RabbitMQ management API, so domain rules and outbox events run), the `Internet` and `Fiber` categories, the `Fiber Internet 1000` specification and one `Active`, sellable offering of that name (49.90 EUR/month) in the `Internet` and `Fiber` categories, and a second one, `Fiber Internet 500 Installed` (own specification, same categories, so it qualifies like the first): 29.90 EUR/month plus a `one_time` 99.00 EUR install fee with tax category `reduced` (Pricing's `PRICING_TAX_RATES`, 0.10 in compose; the monthly price has no category and takes the default VAT rate), which shows the cart's `oneTime` price next to the recurring total. The install fee is only shown and charged once `gap-008-onetime-fee-ui`, `gap-008-onetime-fee-order` and `gap-008-onetime-fee-payment` land; until then a buyer of `Fiber Internet 500 Installed` sees and pays only the monthly price. It is idempotent (entities are looked up by name and only created when missing, so `docker compose up` or `docker compose run --rm catalog-seed` again changes nothing) and exits when done. Opt out with `SEED_CATALOG=false docker compose up -d` (the container then exits at once and the catalog stays empty). It also creates a `Devices` category and the `Wifi 6 Router` offering (own specification, a recurring 4.90 EUR/month rental plus a `one_time` 79.00 EUR fee with tax category `reduced` (a `one_time`-only offering would be priced as its recurring unit price, so the rental keeps the fee out of the monthly total), not in the `Fiber` category so qualification does not offer it as an access line), and links the id the product catalog generated to the service catalog's `RFS_CPE` (`PATCH /serviceSpecification/RFS_CPE`, `productOffering`, via `SERVICE_CATALOG_URL`; the PATCH replaces the list, so the seed reads it and adds the id, keeping the links it already has), so an order for Fiber plus router decomposes into `CFS_HSI`, `RFS_GPON` and `RFS_CPE`; a re-run finds the id linked and changes nothing. The ids of `Fiber Internet 1000` and `Fiber Internet 500 Installed` are linked to `CFS_HSI` the same way (read, add, PATCH, keeping the links it already has), so a Fiber order decomposes to `CFS_HSI` and `RFS_GPON` with no id copied into an environment variable (order decomposition follows the service catalog by event, no restart). **Upgrading a stack seeded before this change:** it has no Fiber links on `CFS_HSI`, so Fiber orders stay unmapped (recorded in `decompositions.unmapped_items`) until `docker compose run --rm catalog-seed` is run once more (idempotent; the order decomposition replica follows the PATCH by event, no restart needed). `DECOMPOSITION_FIBER_OFFERING_IDS` is no longer read: a leftover value in `.env` or a compose override is ignored. The `tmf-gitops` dev environment is not seeded by this. See `services/qualification/docs/ARCHITECTURE.md` section 5.3.

Notes for local and remote (e.g. rootless Podman) container engines:
- Postgres and RabbitMQ are built from `scripts/postgres.Dockerfile` and `scripts/rabbitmq/Dockerfile`, which bake in `scripts/db-init.sql` (per-service databases) and `scripts/rabbitmq/definitions.json` (users, exchanges, queues, bindings; mirrors `tmf-gitops/clusters/dev/release/rabbitmq`). Nothing is bind-mounted from the host, so it works when the engine runs on another machine. Services start only once both report healthy. Edit those files and re-run `docker compose up -d --build`; they apply to fresh volumes only (`docker compose down -v` to reset). `pkg/rabbitmq` consumers declare their queue with `x-dead-letter-exchange=<queue>.dlx` and the definitions file provisions exactly those queues, exchanges and `<queue>.dlq` queues: an old `rabbitmq_data` volume holding the previous argument-less queues makes the services fail with `PRECONDITION_FAILED`, so run `docker compose down -v` once after upgrading.
- The self-service host port is `${SELF_SERVICE_PORT:-80}`; set e.g. `SELF_SERVICE_PORT=8000` where privileged ports are not allowed (rootless Podman). `DEMO_UI_PORT` (the name before the services/demo-ui to services/self-service rename) is no longer read: a stale `DEMO_UI_PORT` is silently ignored and the host port falls back to 80, so rename it in your shell, `.env` and CI.
- If `docker compose build` fails in BuildKit/buildx on a remote engine, fall back to the classic builder: `DOCKER_BUILDKIT=0 COMPOSE_DOCKER_CLI_BUILD=0 docker compose up -d --build`.

### Go toolchain patch bumps
`go` in `go.work` and every `go.mod` is the **minimum** toolchain (kept at what the devcontainer ships, so no `GOTOOLCHAIN` download). Each Go Dockerfile builds with `ARG GO_VERSION=<x.y.z>` behind `FROM golang:${GO_VERSION}`; `scripts/check-dockerfile-go-version.sh` requires the same major.minor as `go.work` and a patch greater than or equal to it.
Dependabot (docker ecosystem, patch updates allowed) cannot rewrite an `ARG` default behind `${GO_VERSION}`, so patch releases are bumped by hand:
1. `docker manifest inspect golang:<x.y.z>` to confirm the tag exists.
2. `sed -i 's/^ARG GO_VERSION=.*/ARG GO_VERSION=<x.y.z>/'` in every Go Dockerfile (`git grep -l 'ARG GO_VERSION'`).
3. `scripts/check-dockerfile-go-version.sh`, then build an image to check it.
Raise the `go` line of `go.work`/`go.mod` only when code needs a newer language or stdlib feature or the devcontainer toolchain moves.

### Kubernetes
For production-like environments, the services are designed to be deployed on Kubernetes.
- **Secrets**: Sensitive data (DB URLs, RabbitMQ credentials) should be managed via K8s Secrets.
- **Deployments**: Each service is deployed as a stateless `Deployment` with a corresponding `Service`.
- **Configuration**: Environment variables (`DB_URL`, `RABBIT_URL`) are used to inject configuration.
- **Service credentials**: Billing and Invoicing reads Rating as itself (OAuth2 client credentials, scope `charge:read:any`): `AUTH_TOKEN_URL`, `RATING_CLIENT_ID` and the `RATING_CLIENT_SECRET` secret key, required by the chart (`billing-invoicing.env.rating`). It also charges each issued bill through Account Payment as itself, scope `payment:collect:any`, with its own client: `ACCOUNT_PAYMENT_CLIENT_ID` and the `ACCOUNT_PAYMENT_CLIENT_SECRET` secret key (`billing-invoicing.env.accountPayment`). Charging is off by default (`billing-invoicing.env.collectionEnabled`, `BILL_COLLECTION_ENABLED`): it stays off until the customer consent and mandate wording exists (owner decision pending).

*See `docs/KUBERNETES.md` for detailed manifest examples and `docs/RELEASING.md` for how services are released and their images published.*

## 5. Contribution

Contributions are welcome! This project is developed with LLM assistance:

1.  **Issues**: Please file issues on GitHub for any bugs, feature requests, or architectural gaps found.
2.  **LLM prompting**: When submitting a PR, it is encouraged to mention if the code was generated via LLM prompts and which model was used.
3.  **Shell scripts**: `scripts/*.sh` and `scripts/seed/*.sh` must pass shellcheck; see [`scripts/README.md`](scripts/README.md) for how to install and run it.

### Rules of Engagement
*   **Tests**: All new features must include unit and integration tests.
*   **Linting**: Ensure code passes `golangci-lint` and frontend linting rules.
*   **Docs**: Update the relevant `ANALYSIS.md` or `ARCHITECTURE.md` if you are changing the design or adding new features.
