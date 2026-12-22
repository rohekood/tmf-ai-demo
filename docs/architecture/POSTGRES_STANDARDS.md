# Architecture: Postgres & Persistence Standards

## Overview
All services in the TMF monorepo MUST follow these strict standards for PostgreSQL persistence to ensure consistency, testability, and reliability.

## 1. Schema Management
*   **No AutoMigrate**: Never use `gorm.AutoMigrate()`.
*   **Migration Library**: Use `github.com/golang-migrate/migrate/v4`.
*   **SQL Files**: Store migration files in `internal/infrastructure/postgres/migrations`.
*   **Naming**: `V1__init_schema.up.sql`, `V1__init_schema.down.sql`.
*   **Execution**: Run migrations on service startup in `main.go`.

## 2. Repository Pattern
*   **Separation of Concerns**:
    *   **Domain Model**: Pure Go structs in `internal/core/domain`. No `gorm` tags allowed.
    *   **DAO (Data Access Object)**: Structs mirroring DB tables in `internal/infrastructure/postgres` (or `adapter/repository`). Include `gorm` tags here.
    *   **Mappers**: Explicit conversion methods between DAO and Domain.
*   **Transaction Management**:
    *   Use a `GetTx(ctx, db)` helper.
    *   Transactions are managed by the Usecase/Service layer, injected into Context, and retrieved by the Repository.
    *   Catalog, party, customer, POCV and qualification have a transaction manager (`Run(ctx, fn)`; customer names it `RunInTransaction`; `RunAs(ctx, user, fn)` exists only in POCV and qualification, for workers). It opens the transaction, puts it in the context passed to `fn`, and commits or rolls back on `fn`'s result. Audit user: catalog, POCV and qualification set it as the first statement, falling back to the system user when the context has none; customer sets it only when `domain.UserContextKey` is on the context (otherwise it runs no `set_config`); party's manager does not set it, its repository does (`withUser`). Nested `Run`: in every service that has a manager, a `Run` (`RunAs`, `RunInTransaction`) called with a context that already carries a transaction joins it: `fn` runs on the outer transaction, so it uses no second connection, sees the outer uncommitted writes, sets no second audit user (the outer one stays) and opens no savepoint; an error returned from `fn` or a failed statement therefore aborts the whole unit of work, except a failed read in party's `GetIndividual`/`GetOrganization`, which runs in its own savepoint and is rolled back to it. Shopping-cart has no transaction manager: its repository's exported `WithUser` opens the GORM transaction and sets the audit user, and its outbox worker (`adapter/worker/outbox_worker.go`) opens its own transaction without setting one. Where a manager exists, use cases compose repository calls inside `Run`, and repositories take the context's transaction through `GetTx(ctx, db)` (else the plain connection). Catalog goes further, for writes (GAP-016 follow-up): its repositories' `Create`/`Update`/`Delete` and the outbox publisher take the transaction from `WriteTx(ctx)`, which returns `ErrNoTransaction` when the context has none, so a write to an audited table can only happen under `Run` (where the audit user is set) instead of being audited as the database login; `GetTx` is for reads. Pinned by `write_guard_test.go` in the catalog repository package: every write method called on a bare context fails and writes nothing, and a source scan fails when a write is issued on a `GetTx` handle or on the repository's own `db`. Other services still fall back to the bare connection for writes (see the follow-up task `gap-016-write-guard-other-services`). Some code still opens a transaction directly: the outbox relays and workers (catalog, customer, party, shopping-cart) and party's repository: `GetIndividual` and `GetOrganization` call `GetTx(ctx, db).Transaction` (a nested savepoint when the context already has a transaction), and `withUser` reuses the context's transaction and opens one only when there is none. A multi-statement write (state + outbox event) run inside `Run` is atomic by construction in the use case. Join semantics are a safety net, not a design tool: no production use case calls another use case inside `Run` (catalog, party and customer have no nested-`Run` caller), and a new one should be a deliberate decision, because a failure in the inner call aborts the outer unit of work. This is a review rule, not a lint or test (a source scan for nested `Run` calls would be brittle); the join behaviour itself is tested in `transaction_join_test.go` (catalog, party), `tx_manager_join_test.go` (customer) and the `audit_user_test.go` files (POCV, qualification).

## 3. Data Consistency
*   **Transactional Outbox**:
    *   All state changes MUST be accompanied by an Outbox Event in the **same transaction**.
    *   Use a standard `outbox_events` table.
*   **Audit Fields**: `created_at`, `updated_at` (managed by DB or DAO).

## 4. Connection Management
*   **Config**: Use `pgx` driver via GORM: `gorm.Open(postgres.Open(dsn), ...)`.
*   **Resilience**: Configure connection pooling (`SetMaxIdleConns`, `SetMaxOpenConns`, `SetConnMaxLifetime`, `SetConnMaxIdleTime`). Every service does this through `pkg/dbpool` right after opening the `*sql.DB` (`db.DB()` for GORM), so unbounded connections cannot exhaust Postgres `max_connections` when replicas scale.
    *   Environment variables (identical in every service; unparsable or out-of-range values are logged and fall back to the default):

        | Variable | Default | Meaning |
        |----------|---------|---------|
        | `DB_MAX_OPEN_CONNS` | `10` (minimum `2`) | Max open connections per process |
        | `DB_MAX_IDLE_CONNS` | `5` | Idle connections kept (`0` keeps none; capped at `DB_MAX_OPEN_CONNS`) |
        | `DB_CONN_MAX_LIFETIME` | `30m` | Max age of a connection (`0` = unlimited) |
        | `DB_CONN_MAX_IDLE_TIME` | `5m` | Max idle time of a connection (`0` = unlimited) |

    *   Sizing rule: Postgres sees `replicas x DB_MAX_OPEN_CONNS` from each service; keep the sum over all services below `max_connections`. The transactional-outbox relay holds one connection for its whole claim-publish-mark transaction (`FOR UPDATE SKIP LOCKED`), so the pool must always leave connections for request traffic: that is why the minimum is 2 and the default (10) is well above the single relay worker each service runs. Helm charts expose the values as `dbPool.*`.
    *   One rule set for every entry point: `dbpool.Config.Sanitize` (used by `ConfigFromEnv` and by `dbpool.Apply`, so also by pocv's programmatic `Config.DBPool`) replaces a `MaxOpenConns` below 2, a negative `MaxIdleConns` and a negative duration with the default, and lowers `MaxIdleConns` to `MaxOpenConns` when it is larger (e.g. `DB_MAX_OPEN_CONNS=3` gives at most 3 idle connections, not the default 5).
    *   Startup fails if a GORM handle has no `*sql.DB` to bound: GORM services open their database with `gormpool.Open(dialector, getenv, ...gorm.Option)`, which wraps `gorm.Open` and `dbpool.ConfigureGorm` (it returns the `db.DB()` error), and every service returns that error instead of running with an unbounded pool. pocv opens through its own `openDB` because it takes a programmatic `Config.DBPool` rather than the environment.
    *   Local runs: set the same variables on the service, for example `DB_MAX_OPEN_CONNS=4 go run ./cmd/server`, or under a service's `environment:` in `docker-compose.yml` (see the commented example at the top of that file). Unset variables keep the defaults above, which match the Helm `dbPool` values.

## 5. Security & Auditing
*   **Credentials**: Never hardcode. Load from Environment Variables (Secrets).
*   **Mandatory Auditing**:
    *   All services must implement the standard `audit` schema and `logged_actions` table.
    *   All public tables (except `outbox_events` usually) must have the `audit_trigger` applied.
    *   **Application Logic**: The code that opens a transaction MUST execute `SELECT set_config('app.current_user', ?, true)` at the start of it to attribute changes to a user (or service ID): the transaction manager in catalog, POCV and qualification (system user when the context has none) and in customer (only when `domain.UserContextKey` is on the context); the repository in party-management (`withUser`) and shopping-cart (`WithUser`).
    *   **Which user (GAP-016)**: the identity the messaging layer propagates (`docs/design/01_architecture_eda.md` s.4.2, GAP-012), never a token or claims: the `X-User-ID` header the consumer stores as `rabbitmq.ContextKeyUserID`, else the `user` header. `pkg/audituser.FromContext(ctx, fallback)` resolves it. A transaction run by a worker (outbox relay, timeout monitor, batch worker), or on a message that carries no identity (e.g. a provider reply), is attributed to the service's system user `system.<service>` (`audituser.SystemUser`, e.g. `system.pocv`, `system.qualification`, `system.product-catalog-management`). Workers pass the system user explicitly and never the user of the event they relay.
    *   **Same transaction**: `set_config(..., true)` is transaction-local, so it must run on the transaction that performs the writes (see the previous point for where each service does it), never on a separate pooled connection, where it would not reach the write (or would be lost on the next statement).
