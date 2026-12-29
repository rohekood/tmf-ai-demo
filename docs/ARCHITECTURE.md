# General Architecture Guidelines

This document establishes the mandatory architectural standards for all services within the TMF project. All new services and refactors must strictly adhere to these rules.

## 1. Core Principles

### 1.1 Context Propagation
**Requirement**: All methods across all layers (Domain, Infrastructure, Transport) MUST accept `context.Context` as their first parameter.
**Rationale**:
- **Timeout Control**: Ensures database and broker operations are bound by time.
- **Cancellation**: Allows the service to halt processing upon client disconnect or system shutdown.
- **Observability**: Carries trace IDs and other relevant metadata.

### 1.2 Error Handling
- **Domain Errors**: Use domain-specific errors (e.g., `ErrEntityNotFound`) defined in `internal/core/domain/errors.go`.
- **Wrapping**: Always wrap low-level errors with `%w` to preserve context.
- **Mapping**: Map infrastructure-specific errors (e.g., `gorm.ErrRecordNotFound`) to domain errors at the Adapter boundary.

### 1.3 Resilience
- **Graceful Shutdown**: Implement `Close()` methods for all long-running components (Servers, Consumers).
- **Signal Handling**: Use `os.Signal` to catch `SIGINT` / `SIGTERM` and wait for active processes to finish (`sync.WaitGroup`).
- **Connection Managers**: Use retry logic for infrastructure connections (RabbitMQ, Postgres).
- **Database Pools**: Bound every service's `*sql.DB` with `pkg/dbpool` (`DB_MAX_OPEN_CONNS`, `DB_MAX_IDLE_CONNS`, `DB_CONN_MAX_LIFETIME`, `DB_CONN_MAX_IDLE_TIME`; see `docs/architecture/POSTGRES_STANDARDS.md` s.4). The outbox relay holds a connection during its publish transaction, so the pool is never smaller than 2 (an invalid environment value stops startup via `dbpool.ConfigFromEnv`; a programmatic `Config` is sanitised by `Config.Sanitize`).

### 1.4 Logging
- **Structured Logging**: Use `log/slog`.
- **Attributes**: Include TraceID, UserID, and relevant entity IDs in log attributes.
- **Payment method tokens**: the provider's token of a customer's payment method is sensitive: never log it whole. Log `paymenttoken.Mask(token)` (`pkg/paymenttoken`), which is also what the debug console shows. Validate it with `paymenttoken.Validate` at every boundary that accepts one; it is never replaced by a constant.

### 1.5 Testing Standards
- **Mandatory Coverage**: All functionality must be covered by both **Unit Tests** (for domain logic and isolated components) and **Integration Tests** (for use cases, event flows, and database interactions).
- **Zero Regressions**: No code shall be merged without passing tests that cover the new or modified functionality.
- **Tools**: Use the standard Go `testing` package.
- **Cross-service contracts**: a message one service publishes and another consumes is pinned by a shared JSON fixture that both sides' tests read (`pkg/contract`, `testdata/contracts`), not by each side's own mock. See [`docs/architecture/CONTRACT_TESTS.md`](architecture/CONTRACT_TESTS.md).

## 2. Structural Standards (Clean Architecture)

Services must follow the **Hexagonal / Clean Architecture** pattern to ensure testability and independence from frameworks.

### 2.1 Directory Structure
```text
internal/
├── core/                   # The Inner Ring (Pure Business Logic)
│   ├── domain/             # Entities, Value Objects, Logic
│   └── ports/              # Interfaces (Input/Output definitions)
│
├── usecase/                # Application Orchestration
│   └── ...                 # Use Case Interactors (e.g. CreateOrder)
│
└── adapter/                # The Outer Ring (Implementation details)
    ├── handler/            # Driving Adapters (HTTP, RabbitMQ Consumers)
    ├── repository/         # Driven Adapters (Database, File System)
    └── gateway/            # Driven Adapters (External Service Clients)
```

### 2.2 Rules of Dependency
- **Direction**: Dependencies point **INWARDS**.
    - `adapter` depends on `core/ports` and `usecase`.
    - `usecase` depends on `core/domain` and `core/ports`.
    - `core` depends on **NOTHING**.
- **Isolation**: Domain logic must never import `gorm`, `amqp`, or `gin`.
- **Personal data**: where it lives and what every service does on `evt.customer.deleted` (erase or anonymise, idempotency, audit and outbox handling, legal retention recommendations): [`docs/architecture/PERSONAL_DATA.md`](architecture/PERSONAL_DATA.md).
- **External systems**: NMS, notification channel, credit bureau and the other OSS systems are reached through a port and are external to this repository; mocks are for test and staging only. What a provider must implement is in `docs/interfaces/external/README.md` (index and contract template).

### 2.3 Repo-scanning guard tests in `pkg` need the full checkout
Four tests in the `pkg` module walk the services' sources through relative paths (`../..` or `../../..`), so they need the whole monorepo checkout (`go.work` at the repository root) and fail when `pkg` is tested on its own (for example from a copy of `pkg` alone):

- `TestProductionCodeNeverImportsWriteguard` (`pkg/writeguard`): also requires `go.work` at the root with `require.FileExists`.
- `TestServicesOpenGormOnlyThroughGormpool` (`pkg/dbpool/gormpool`): also requires `go.work` at the root.
- `TestTestOnlyPackagesAreImportedOnlyFromTests` (`pkg/rabbitmq`): fails its non-vacuity check when the services are not found.
- `TestEveryServiceConsumerGoesThroughARecordedSeam` (`pkg/rabbitmq/topologytest`): fails when the services are not found.

`scripts/check-modules-standalone.sh` only runs `go mod tidy` and `go build` per module with `GOWORK=off`, not tests, so it does not catch this. The guards deliberately do not skip when the checkout is incomplete: a skip would let a wrong root pass silently. Run them from the monorepo with `-count=1` (they read files outside their module, which Go's test cache does not track), as `scripts/coverage-gate.sh` does.

## 3. Communication Standards (Event-Driven)

### 3.1 Asynchronous First
- **State Changes**: All state mutations must emit an **Integration Event** to RabbitMQ.
- **Transactional Outbox**: To guarantee consistency, write the Event to the DB in the same transaction as the Entity, then publish it asynchronously.

### 3.2 Synchronous vs Asynchronous
- **Commands (Writes)**: Use Asynchronous Command Queues or Outbox Events.
- **Queries (Reads)**: Use **Async Request-Reply (RPC)** over RabbitMQ to avoid direct HTTP coupling between services where possible.
- **BFF/UI**: The BFF communicates with the Frontend via HTTP/WebSockets, but communicates with Backend Services via RabbitMQ.
- **WebSocket authentication (BFF `/ws/events`, `/ws/debug`)**: the JWT travels in the `Sec-WebSocket-Protocol` header as the subprotocol `access_token.<JWT>` (never in the query string, which lands in proxy and access logs). Clients offer `["tmf.v1", "access_token.<JWT>"]`; the BFF validates the token with the same validator as the API (Auth0 or the dev local issuer, and fails closed when none is configured) and selects only the fixed `tmf.v1`, so the JWT is never echoed in the 101 response (browsers require the server to select one offered protocol). `/ws/events` keys the connection by the token's `sub` (a client-supplied `id` is ignored); one user may hold several connections (tabs), each of which receives that user's events. Events are routed only by the user id they carry: `X-User-ID` (the consumer's `ContextKeyUserID`, or the raw `X-User-ID` header key) or the `user` keys (`ContextKeyUser`, raw `user` header key), set by the BFF from the validated token and delivered to every connection registered under that `sub`. `X-Correlation-ID` is deliberately not a routing id: a client controls it on its own requests, so routing on it would let one user inject events into another user's stream (`services/self-service/bff/internal/events/hub.go`, `routingIDs`). `/ws/events` runs a read loop (close frames, ping/pong, 60 s read deadline refreshed by pongs; the server pings every 54 s) and unregisters dead connections. `/ws/events` delivers the catalog events and, per user, the order saga status, the qualification result and `evt.cart.item.add_failed` (a cart add that failed after the BFF's 202; bound on `ex.domain.commerce` with exactly that key). Both sockets are closed with a policy-violation frame at the token's `exp`; the UI hooks reconnect with a fresh token. The `Origin` must be the BFF's own origin or exactly match an entry of `WS_ALLOWED_ORIGINS` (comma separated; empty = same-origin only); requests without an `Origin` header (non-browser clients) still need a valid token. The same-origin comparison covers host and port only (not the scheme, no default-port normalisation): browsers control `Origin` and `Host` and every request needs a token, so this is sufficient behind the current plain-HTTP deployment; add a scheme check if the BFF is ever served over TLS directly. A reverse proxy in front of `/ws` (the ui-020 nginx location) must pass `Host` (`$http_host`, which keeps the port that `$host` drops), `Origin` and `Sec-WebSocket-Protocol` through unchanged. The upgrader does not enable `permessage-deflate`: events are small JSON frames where compression buys little for its CPU and memory cost.
- **Rate limiting (BFF)**: `/api` is limited per authenticated user (token `sub`) and, for anonymous callers (the public qualification routes), per client address; websocket connects are limited per address and per user and data frames per connection. A rejected request gets `429` with `Retry-After`. The client address comes from `X-Forwarded-For` only through `RATE_LIMIT_TRUSTED_PROXIES`. Buckets are in memory, per replica and bounded in number (idle expiry plus LRU eviction); `/healthz` and `/readyz` are exempt. Configuration, replica behaviour and known limitations: `services/self-service/docs/BFF_RATE_LIMITING.md`.
- **Health probes (product-catalog-management, qualification, shopping-cart, pocv, and the other services that share the code)**: each runs a small probe server on `HTTP_PORT` (default 8080; the shared `pkg/health`). `GET /healthz` is liveness: 200 while the process answers and its broker consumers are still consuming; no dependency is checked, so a database or broker outage never restarts every pod. The consumer check is `rabbitmq.Supervisor.ConsumersHealthy`: false only while the connection is open and a consumer's delivery stream ended without `Close` (queue deleted, channel closed by the broker), a state nothing recovers from, so liveness restarts the pod; it never measures delivery age, because an idle queue is healthy, and it stays true while the connection is down (the supervisor is rebuilding), so a broker outage still restarts nothing. Operator note: because of this check, a consumer dead on an open connection fails `/healthz` and the pod restarts; with `RABBITMQ_PASSIVE_DECLARE=true` a deleted queue is not recreated on restart (queues are declared passively), so the pod shows `CrashLoopBackOff` until the topology is restored (re-apply `scripts/rabbitmq/definitions.json`). The registry behind the check is dropped per connection when the connection closes, so an unsupervised connection lost without closing its consumers does not leak. `GET /readyz` (and `/health`, the path customer-management and party-management use) is readiness: 200 only while the database answers a ping (2 s bound) the RabbitMQ connection is open and the consumers are consuming, otherwise 503 with a JSON body naming each check. The broker check reads the connection the `rabbitmq.Supervisor` currently holds, so it turns 503 during a reconnect and back to 200 once the consumers are rebuilt; no probe dials a connection of its own. A probe port that cannot be bound fails startup, and so does an `HTTP_PORT` that is not an integer from 1 to 65535 (all six services check it when the configuration is read, through the one shared helper `pkg/httpport`, which also owns the error text; pocv's `app.Run` validates a non-empty `Config.HealthPort` with the same helper, so another entry point cannot bypass it, while an empty `app.Config.HealthPort` is left to the kernel to assign (`cmd/server` resolves an empty `HTTP_PORT` to 8080 before calling `app.Run`, so the service never runs that way); `0` is never accepted, because the kernel would pick a port nothing can probe). An `HTTP_PORT` that is unset or set but empty means the default (8080; 8081 for customer-management) in all six services, so a chart that templates an empty value gets the default rather than a startup error or an accidental ephemeral port. Tests that need a kernel-assigned port pass the valid sentinel `65535` and rewrite the bind address with `pkg/porttest` (test-only: `pkg/rabbitmq/import_guard_test.go` fails any non-test file that imports it). The BFF serves `/healthz` and `/readyz` itself (readiness = its RPC connection; it has no database). The charts add startup, liveness and readiness probes behind `probes.enabled` (default off: an image older than the endpoints would be killed by liveness); enable it once the deployed image tag contains them.

## 4. Scope: the order-to-cash target
The standards above apply to every service in the order-to-cash landscape, which is a real **target** of this repository, not only a vision (owner decision Q1, answer D, task `gap-025-order-to-cash-scope`): `docs/plans/FINAL_IMPLEMENTATION_PLAN.md` is the first slice, and the board tasks (`task/`) are the roadmap for the rest. The component table with the status and board task of every component is `docs/ANALYSIS.md` section 2.6 (the single place that is kept current; do not copy it here). Order Management (TMF622) is a real service (`services/order-management`, the saga's third step) and Pricing a separate service (`services/pricing`, owner decision Q2, answer A); the five areas explicitly out of scope are listed in `docs/ANALYSIS_BROADBAND.md` s.1.1.
