# Gap analysis: target (docs) vs current implementation

Task: `task/analysis-gap.json`. Baseline: `origin/main` at `9d0dba4` (PR #211 merged, which added
`docs/analysis/CURRENT_STATE.md`, and PR #212, which added `docs/analysis/REUSABLE_COMPONENTS.md` and the `ui-component-*` tasks). Read-only review: no code, chart or shared doc was changed.

Inputs: `docs/analysis/CURRENT_STATE.md` (findings F1-F10, called CS-F1..CS-F10 below to avoid
clashing with the UI findings), `docs/analysis/UI_ANALYSIS.md` (UI-F1..UI-F16), and the target docs
listed in the task: `docs/ARCHITECTURE.md`, `docs/ANALYSIS.md`, `docs/ANALYSIS_BROADBAND.md`,
`docs/architecture/{GENERAL,POSTGRES}_STANDARDS.md`, `docs/design/01..04`, `docs/interfaces/*.json`,
`docs/plans/*.md`, each service's `docs/`. `docs/ARCHITECTURE.md` and `docs/ANALYSIS.md` are shared
areas: cited, not edited.

## 0. Conventions and method

- **Evidence:** `path:line` is relative to the repo root, read on `1a559e6` (code unchanged by #212, which touched docs and `task/` only; the board listing was re-read on `9d0dba4`). `CS s.N` = section N of
  `CURRENT_STATE.md`, used where I did not re-read the code. `tmf-gitops/...` was read-only at `061bcf9`
  (branch `chore/harness-setup`).
- **Status of each gap:** **verified** = I read the cited code/config for this report (or ran the command);
  **carried** = taken from CURRENT_STATE/UI_ANALYSIS, which two reviewers verified, not re-read by me;
  **unverified** = static reasoning or not checkable here. Blockers were all re-verified by reading code.
- **Recommendations** are suggestions by the analyst, not project intent. Docs are the "expected"
  side; where a doc is itself ambiguous or contradicts another, the gap says so.
- **Severity:** *blocker* = a documented core flow cannot work end to end on the deployable stack;
  *major* = a mandatory standard/rule is violated with operational, security or quality impact, or a flow
  works only by accident; *minor* = compliance or hygiene gap without a demonstrated runtime impact.
- **Size:** S = under 1 day, M = 1 to 3 days, L = 3 to 5 days, XL = more than a week or needs a design
  decision first (one PR can not finish it; split before tasking). Estimates are the analyst's, for planning only.
- **Service review:** the `service-architecture-review` skill (concern areas A-F) was applied to each
  of the 7 Go services/BFF; its result is the matrix in section 2 and the gaps in section 3.
  The self-service SPA was reviewed under `ui-architecture-review` in `UI_ANALYSIS.md` and is only referenced here.
- **Not done:** nothing was run on a live compose stack or cluster; no runtime reproduction of CS-F1, F2, F4, F5.
  The e2e suite was not re-run for this report (CURRENT_STATE s.9.2/9.4 ran it twice).

## 1. Summary

45 numbered gaps: **3 blockers, 21 majors, 21 minors** (tally in section 6; the table in
section 3 is the index). "Covered" means an open or in-flight task already owns the work; the gap is
listed so the follow-up task `analysis-gap-tasks` links it instead of duplicating.

### Blockers

| ID | Gap | Why blocker |
|---|---|---|---|
| GAP-001 | BFF/POCV saga id mismatch: checkout status cannot be resolved | Documented checkout flow's status page can never find its saga (verified) | - |
| GAP-002 | Order-management step has no implementation: saga can never reach COMPLETED | Documented saga (design 04) cannot finish (verified) | - |
| GAP-003 | `mock-billing` is not deployable (compose, Dockerfile, chart), so the saga stalls at PAYMENT | Checkout stalls on the deployable stack (verified) | - |

### Corrections to the task context (re-verified today)

- **"Integration-tagged tests don't count toward coverage":** no `//go:build` or `// +build` line exists
  in any Go file (`git grep -n "go:build"` is empty; `-tags integration` appears nowhere except in
  CURRENT_STATE prose). The testcontainers tests are ordinary tests and DO run in the gate. The low
  coverage is therefore real: e.g. `pkg/rabbitmq/consumer.go` and `publisher.go` are 0% because no test
  calls `NewConsumer`/`NewPublisher` (`git grep -n "NewConsumer\|NewPublisher" -- pkg` finds no test
  usage; `go tool cover -func` on `pkg` shows 0.0% for those functions). CURRENT_STATE s.9.2 repeats
  the tag claim; see GAP-033.
- **pkg coverage** measured today: 44.8% (CURRENT_STATE: 45.1%; the figure moves a little between runs).

## 2. Service architecture review (matrix)

Result of applying the `service-architecture-review` checklist (concern areas A-F, standards in
`docs/architecture/*_STANDARDS.md`, `docs/ARCHITECTURE.md`, `docs/design/01`). "ok" = checked and
compliant; a GAP id = a gap; "n/v" = not verified.

| Area | customer-mgmt | party-mgmt | catalog | qualification | cart | pocv | BFF |
|---|---|---|---|---|---|---|---|
| A. Dockerfile + go.mod | ok | ok | ok | ok | ok | ok | ok |
| A. `cmd/server/main.go` entrypoint | ok | ok | `cmd/server/main.go` | ok | ok | ok | ok |
| A. Env config | ok (n/v each var) | ok | ok | ok | ok | exchange/queue names hard-coded (`internal/app/app.go:30-36`, CS s.5.6) | ok |
| B. Domain free of gorm/amqp | gorm + `pkg/rabbitmq` imported (`internal/domain/customer.go:9,11`; GAP-018) | gorm tags (`internal/domain/party.go`; GAP-018) | ok (no `gorm:"` in domain) | ok (raw `database/sql`) | gorm tags (`internal/core/domain/cart.go`; GAP-018) | ok (no gorm tags; persistence models in `internal/adapter/repository/dao.go` and `outbox_model.go`, guarded by `internal/core/domain/purity_test.go`) | n/a |
| C. RabbitMQ only, no HTTP between services | ok | ok | ok | ok | ok | ok | ok (HTTP only to SPA) |
| C. Retry/DLQ per consumer queue | GAP-006 (party/customer queues have DLX) | GAP-006 | GAP-006 | GAP-006 | GAP-006 | GAP-006 | GAP-006 |
| D. No AutoMigrate, golang-migrate | ok | ok | ok | ok | ok | `AutoMigrate` (GAP-015) | n/a |
| D. Transactional outbox | ok | ok | ok | event published directly (GAP-014) | ok | ok | n/a |
| D. `set_config('app.current_user')` | ok (`tx_manager.go:22`) | ok (`party_repository.go:602`) | missing (GAP-016) | missing (GAP-016) | ok (`postgres_repo.go:39`) | missing (GAP-016) | n/a |
| D. Pool settings (`SetMaxOpenConns`) | missing (GAP-019) | missing | missing | missing | missing | missing | n/a |
| D. Tx owned by use case | ok (`tx_manager.go`) | ok (`transaction_manager.go:39`) | ok (`transaction_manager.go:44`) | n/v, no GetTx (GAP-017) | n/v | repository owns tx (`postgres_repo.go:59,87`; GAP-017) | n/a |
| E. Signal handling / shutdown | ok | ok | ok | ok (`NotifyContext`, `cmd/server/main.go:28`) | ok | ok | ok |
| E. `/health`, probes, metrics | yes | yes | none (GAP-020) | none | none | none | none |
| E. `log/slog` only | ok | ok | 8 `log.*` calls (GAP-022) | ok | ok | 8 `log.*` (GAP-022) | 22 `log.*` (GAP-022) |
| F. Unit + integration tests, 100% | 87.3% (GAP-034) | 86.6% | 90.5% | 86.7% | 89.6% | 81.0% | 87.6% |

Compliant and worth stating (verified): no service calls another over HTTP (`grep` for
`http.Get|http.Post|http.NewRequest|http.Client` over `services/` finds none); every service has a
`Dockerfile` and `go.mod`; five of six DB services use golang-migrate with `internal/.../migrations`
(`cmd/server/main.go` of customer, party, cart, qualification; now catalog too, GAP-024).

## 3. Gap index

| ID | Area | Gap (short) | Sev | Size | Depends | Owner task |
|---|---|---|---|---|---|---|
| GAP-001 | pocv/bff | Saga id mismatch | blocker | S | | none |
| GAP-002 | pocv/order mgmt | No order-management implementation | blocker | XL | needs decision (Q1) | none |
| GAP-003 | pocv/deploy | mock-billing not deployable | blocker | M | | none |
| GAP-004 | pocv | Compensation never completes (release unconsumed, stays COMPENSATING) | major | M | GAP-003 | none |
| GAP-005 | pocv | No saga timeout monitor | major | M | GAP-001 | none |
| GAP-006 | pkg/rabbitmq, all | No DLQ/retry policy for consumer queues | major | L | | none |
| GAP-007 | pocv | Saga handlers not uniformly idempotent | minor | S | | none |
| GAP-008 | cart/catalog | Catalog event payload vs cart handler | major | S | | none |
| GAP-009 | tmf-gitops | `query.customer.get` binding missing | major | S | | none |
| GAP-010 | all backends | Only BFF validates JWT; no role/ownership checks | major | L | | none |
| GAP-011 | bff | `/ws/events` unauthenticated, `CheckOrigin` true | major | S | | none |
| GAP-012 | catalog, customer, party | Bearer tokens stored in outbox rows | major | M | | none |
| GAP-013 | all outbox workers | No `SKIP LOCKED` (fixed in #462; pocv retry semantics aligned) | minor | M | | none |
| GAP-014 | qualification | Event published without outbox | major | M | | none |
| GAP-015 | pocv | `AutoMigrate`; SQL migrations and audit never run | major | M | | none |
| GAP-016 | catalog, qualification, pocv | No `app.current_user` audit attribution | major | M | GAP-015 | none |
| GAP-017 | pocv, qualification | Transaction ownership / `GetTx` not per standard | minor | M | | none |
| GAP-018 | customer, party, cart, pocv | gorm tags / imports in domain | minor | L | | partly `go-format-lint-baseline-followups` |
| GAP-019 | all DB services | No connection pool settings | minor | S | | none |
| GAP-020 | bff, catalog, qualification, cart, pocv | No health endpoints/probes | major | M | | none |
| GAP-021 | all | Tracing/metrics only in 2 services; documented metrics absent | minor | L | | none |
| GAP-022 | pocv, catalog, bff | `log.*` instead of `slog` | minor | S | | none |
| GAP-023 | pricing | No Pricing service; cart not reactive; no tax | major | XL | needs decision (Q2) | none |
| GAP-024 | catalog | Entrypoint is not `cmd/server/main.go` | minor | S | | none |
| GAP-025 | platform | Rest of the ODA landscape not built | major | XL | needs decision (Q1) | none |
| GAP-026 | interfaces | Contract drift vs `docs/interfaces/*.json` | minor | S | | none |
| GAP-027 | docs | Documentation drift | minor | S | | covers CS-F10 |
| GAP-028 | cluster | Mock providers absent from tmf-gitops/charts | major | M | GAP-003 | none |
| GAP-029 | qualification | Anonymous session readable without ownership check | minor | S | GAP-010 | none |
| GAP-030 | charts | No resources, HPA, PDB, NetworkPolicy | minor | M | | none |
| GAP-031 | repo | Dead code and committed artefacts | minor | S | | none |
| GAP-032 | build | Dockerfile Go tag newer than `go.mod` | minor | S | | none |
| GAP-033 | pkg | Coverage 44.8% | major | L | | `coverage-100-pkg` |
| GAP-034 | customer-mgmt | Coverage 87.3% | minor | M | | `coverage-100-customer-management` |
| GAP-035 | bff | Coverage 87.6% | minor | M | | `coverage-100-bff` |
| GAP-036 | party-mgmt | Coverage 86.6% | minor | M | | `coverage-100-party-management` |
| GAP-037 | pocv | Coverage 81.0% | major | M | | `coverage-100-pocv` |
| GAP-038 | catalog | Coverage 90.5% | minor | S | | `coverage-100-product-catalog-management` |
| GAP-039 | qualification | Coverage 86.7% | minor | M | | `coverage-100-qualification` |
| GAP-040 | cart | Coverage 89.6% | minor | S | | `coverage-100-shopping-cart` |
| GAP-041 | tests/e2e | Coverage not measured; Test3 fails on main | major | M | | `coverage-100-e2e`, `go-format-lint-baseline-followups` |
| GAP-042 | CI | No lint/test/coverage gate in CI | major | M | | `ci-quality-gates` |
| GAP-043 | tests | No cross-service contract tests | major | M | | none |
| GAP-044 | self-service | Storybook build broken (PR #114) | major | S | | `ui-component-storybook-repair` |
| GAP-045 | dev env | Testcontainers reaper disabled, possible leaks | minor | S | | none |

Plus covered-only rows (in-flight, not new, section 5): GAP-046 smoke environment (compose build, db-init
bind mount, RabbitMQ topology and startup races, F3) and GAP-047 UI findings UI-F3..UI-F16.

Severity totals are in section 6.

## 4. Gaps in detail

Each gap: **Area**, **Expected** (doc), **Actual** (code), **Impact**, **Severity / Size / Depends**, **Status**,
**Recommendation**.

### Order capture saga (POCV)

#### GAP-001 Saga id mismatch between BFF and POCV (CS-F1)
- **Expected:** `docs/design/04_order_capture_saga.md` s.3-4: the saga is identified by `sagaId` on every command/event; the SPA status page polls the saga it started (`docs/plans/FINAL_IMPLEMENTATION_PLAN.md` 4.1).
- **Actual:** the BFF generates `sagaId` and adds it to the command (`services/self-service/bff/internal/transport/http/order_handlers.go:317-320`); `SubmitOrderCommand` has only `cartId`, `customerId`, `items` (`services/pocv/internal/core/domain/models.go:39-43`); POCV creates its own UUID (`services/pocv/internal/usecase/saga_lifecycle.go:45`). `GetSagaStatus` queries `{"id": sagaId}` (`order_handlers.go:357`) but the POCV handler decodes `sagaId` (`services/pocv/internal/adapter/handler/rpc_handler.go:30-33`).
- **Impact:** `GET /api/orders/saga/{sagaId}` can never resolve the saga that was started, so the checkout status page is dead even if the saga ran.
- **Severity:** blocker. **Size:** S. **Depends:** none. **Status:** verified (code read; not run).
- **Recommendation:** choose one id owner (BFF-generated or POCV-generated plus a cart-id lookup), fix the request key (`id` vs `sagaId`), and add a test that crosses BFF and POCV (GAP-043).

#### GAP-002 Order management step is unimplemented (CS-F2)
- **Expected:** `docs/design/04_order_capture_saga.md` s.2 (Order Mgmt participant replies `evt.order.management.created`; "Saga Complete"); `docs/ANALYSIS.md` s.2.3 Product Ordering Management; `docs/ANALYSIS_BROADBAND.md` s.4.2 / s.5.1 (`Call TMF622 Submit`).
- **Actual:** `grep` for `order.management` over non-test Go/YAML finds only the constants (`pkg/rabbitmq/topics.go:13,23`) and POCV's own emit/handle (`saga_lifecycle.go`, `rabbitmq_handler.go:39`); nothing consumes `cmd.order.management.create` nor emits `evt.order.management.created`. `HandleOrderCreated` (`rabbitmq_handler.go:126`) is reachable only from tests.
- **Impact:** a saga can never be COMPLETED; no order record exists after checkout.
- **Severity:** blocker. **Size:** XL (new service or an explicit decision to fold order creation into POCV). **Depends:** Q1 (scope). **Status:** verified.
- **Recommendation:** decide scope (Q1); if the demo keeps three saga steps, a minimal Order Management service (or a mock like `mock-billing`) answering `cmd.order.management.create` is the smallest change that completes design 04.

#### GAP-003 `mock-billing` is not deployable (CS-F2)
- **Expected:** `docs/interfaces/billing.json`, `docs/plans/FINAL_IMPLEMENTATION_PLAN.md` 1.3: a payment participant answers `cmd.payment.transaction.authorize`; the compose stack is the documented smoke environment (`.claude/harness.json` smoke).
- **Actual:** `services/pocv/cmd/mock-billing/main.go` exists; `docker-compose.yml` has `mock-inventory` (`:185`) but no billing service; `services/pocv/Dockerfile:8` builds only `./cmd/server/main.go` and takes no `CMD_PATH` build arg (qualification's does, `docker-compose.yml:190`); no chart. Only the e2e suite builds it (`tests/e2e/e2e_test.go:123-135`, carried from CS s.6.4).
- **Impact:** in compose the saga stalls at PAYMENT; payment-declined compensation cannot be exercised outside `go test`.
- **Severity:** blocker. **Size:** M (Dockerfile build arg, compose service, chart or documented non-deployment). **Depends:** none. **Status:** verified.
- **Recommendation:** mirror qualification's `CMD_PATH` pattern; add `mock-billing` to compose.

#### GAP-004 Compensation never completes
- **Expected:** `docs/design/04` s.2/4.3 (declined payment -> `cmd.inventory.resource.release`, inventory unlocked); `services/pocv/docs/ARCHITECTURE.md:56-58` (`COMPENSATING_STOCK --> FAILED` once the release is sent).
- **Actual:** `HandlePaymentDeclined` sets COMPENSATING and queues the release (`saga_lifecycle.go:152-177`); `mock-inventory` binds only `reserve` (CS s.4.2); nothing sets FAILED afterwards.
- **Impact:** a declined checkout leaves the saga in COMPENSATING forever and the reserved port is never released in the mock. This is a plausible cause of the e2e Test3 timeout `Timeout waiting for compensation` (`tests/e2e/e2e_test.go:409`) but the root cause was **not investigated** (owned by `go-format-lint-baseline-followups`).
- **Severity:** major. **Size:** M. **Depends:** GAP-003. **Status:** verified (code); link to Test3 unverified.

#### GAP-005 No saga timeout monitor
- **Expected:** `docs/design/04` s.6 (PENDING > 5 min -> TIMED_OUT + compensate); `services/pocv/docs/ARCHITECTURE.md:84,119` (`timeout_monitor.go`, `TimeoutMonitor`); `services/pocv/docs/ANALYSIS.md:51-54`.
- **Actual:** no monitor and no `TIMED_OUT` status in `services/pocv/internal` (grep for `TIMED_OUT|TimedOut|timeout_monitor` finds none outside docs).
- **Impact:** a lost reply (e.g. GAP-003) leaves sagas in progress forever; no user notification.
- **Severity:** major. **Size:** M. **Depends:** GAP-001. **Status:** verified.

#### GAP-007 Saga handlers are not uniformly idempotent
- **Expected:** `docs/design/04` s.5 ("All Saga event handlers must be idempotent"); `docs/ANALYSIS.md` s.7.2 idempotent consumer.
- **Actual:** `HandleInventoryReserved` and `HandlePaymentAuthorized` guard on `CurrentStep` (`saga_lifecycle.go:81-83`, `:131-133`); `HandleInventoryFailed` (`:112`), `HandlePaymentDeclined` (`:152`) and `HandleOrderCreated` (`:179`) set status without a step/status check, so a redelivered `declined` queues a second release command.
- **Impact:** duplicate compensation commands under at-least-once delivery.
- **Severity:** minor. **Size:** S. **Depends:** none. **Status:** verified (`HandlePaymentDeclined` body not re-read past the status write; guard absence for the others read at the lines cited).

### Messaging and platform

#### GAP-006 No dead-letter or retry policy for consumer queues (CS-F7)
- **Expected:** `docs/design/01_architecture_eda.md` s.5.1 ("Every consumer queue MUST have a corresponding DLQ", `x-dead-letter-exchange`), s.5.2 (3 retries with backoff for transient errors, immediate DLQ for permanent); `services/pocv/docs/ARCHITECTURE.md:113-115`.
- **Actual:** `pkg/rabbitmq/consumer.go` `Nack(false,false)`s on any handler error (`:198-201`) and declares queues with no arguments; the only `x-dead-letter-exchange` in Go is party-management (`listener.go:110`); in `tmf-gitops/clusters/dev/release/rabbitmq/*/queues.yaml` only customer-management (2 matches) and party-management (2) carry it, while bff, pocv, catalog, qualification and cart queues (11 `Queue` objects) have none. No retry/backoff exists in the consumer.
- **Impact:** a handler error silently drops the message (for POCV this strands the saga, cf. GAP-005); comments in POCV say "Retry" but nothing retries.
- **Severity:** major. **Size:** L (library change + topology in two repos). **Depends:** none. **Status:** verified (consumer.go and gitops grep); tmf-gitops change is outside this repo.
- **Recommendation:** add DLX/DLQ + bounded retry to `pkg/rabbitmq` (the shared lib is a shared area) and matching `Queue` arguments in tmf-gitops.

#### GAP-008 Catalog events do not match the cart's handler (CS-F4)
- **Expected:** `docs/design/03_cart_pricing_flow.md` s.5 / plan 3.2 (a consumer maintains price data from `evt.catalog.offering.*`).
- **Actual:** the cart reads `{"id", "price": {"amount","currency"}}` (`services/shopping-cart/internal/adapter/handler/rabbitmq_handler.go:65-76`); the catalog publishes `{"productOffering": {...}}` (`services/product-catalog-management/internal/core/domain/events.go:58-60`, serialised in `internal/adapter/publisher/outbox_publisher.go:15-22`). `SyncOffering(ctx, "", 0, "")` would be called.
- **Impact:** the cart's local price table is probably never populated from the catalog; the cart works today only because prices come from the qualification session (`manage_items.go:95`, CS s.5.5).
- **Severity:** major. **Size:** S. **Depends:** none. **Status:** verified statically; not reproduced at runtime.

#### GAP-009 `query.customer.get` has no binding in tmf-gitops (CS-F5)
- **Expected:** `docs/ARCHITECTURE.md` s.3.2 (queries via RPC over RabbitMQ), topology defined per service in gitops.
- **Actual:** the BFF sends `query.customer.get` to `tmf.customer` (`services/self-service/bff/internal/transport/http/customer_handlers.go:20,131`). `tmf-gitops/clusters/dev/release/rabbitmq/customer-management/bindings.yaml` binds `cmd.customer.{onboard,update,patch,delete,interaction.log}` and `query.customer.search` from `tmf.customer`; `query.customer.get` is bound only from `customer.events` to `customer_rpc_queue` (`:164`). **Mitigation found today:** customer-management itself binds `query.customer.get` on `tmf.customer` at startup (`services/customer-management/internal/transport/rabbitmq/listener.go:66-82`), and the production user script grants `write=".*"` (`scripts/rabbitmq-setup-prod.sh:43-49`), which RabbitMQ requires for a queue bind, so the binding probably gets created at runtime. **Caveat:** the same script sets `configure=""` (`scripts/rabbitmq-setup-prod.sh:43-49`) while the listener also declares its queue at startup (`listener.go:66-82`). The listener uses `QueueDeclarePassive` (`listener.go:67`, error "failed to declare queue"), which needs the queue to pre-exist and, as far as I know, no configure permission; the `QueueBind` that follows needs write on the queue and read on the exchange, which `.*` grants. I did not confirm this against a broker, so whether the self-binding works under `configure=""` is **unverified**.
- **Impact:** if that runtime bind is refused or the queue is recreated from gitops only, customer fetch and provisioning lookups fail. Declared topology and runtime topology disagree either way.
- **Severity:** major (kept major because the runtime bind is unverified under `configure=""`; downgrade to minor only if it is confirmed against the live cluster). **Size:** S (one Binding in the gitops repo). **Depends:** none. **Status:** **unverified** at runtime (no cluster access).

#### GAP-013 Outbox workers lack `SKIP LOCKED` (CS-F8) - fixed
- **Expected:** `docs/design/04` s.5 and `docs/ANALYSIS.md` s.7.2 (at-least-once, idempotent), implying safe multi-replica operation.
- **Actual (after #462 and its follow-up):** all six outbox relays claim rows so replicas take disjoint ones. Party (`services/party-management/internal/infrastructure/postgres/outbox_repo.go:52`, `Relay`), customer-management (`.../customer-management/internal/infrastructure/postgres/outbox_repo.go:47`, `Relay`), shopping-cart (`services/shopping-cart/internal/adapter/worker/outbox_worker.go:85`), catalog (`services/product-catalog-management/internal/adapter/worker/outbox_worker.go:155`) and pocv (`services/pocv/internal/adapter/worker/outbox_worker.go:133`) select the batch with `FOR UPDATE SKIP LOCKED` in a transaction and save each publish result in it, so the row locks are held until the status is committed. Qualification (`services/qualification/internal/infrastructure/postgres/outbox_worker.go:87`, #251) uses `FOR UPDATE SKIP LOCKED` in a claim `UPDATE` that sets a lease (`IN_FLIGHT`) and publishes with no lock held. Each has a deterministic two-worker test (`*_claim_test.go`, `outbox_relay_test.go`, qualification `outbox_test.go:692`).
- **Failure semantics still differ:** catalog and pocv retry a failed publish with exponential backoff (`attempts`, `next_attempt_at`) and mark the row `DEAD` after 8 failures, with a periodic `outbox has DEAD events` error log; party, customer and cart leave a failed row `PENDING` (polled again at once); qualification releases it to `PENDING`. pocv used to save a failed publish as terminal `FAILED`, which lost every message still unpublished when a shutdown cancelled the context mid-batch; migration 000010 and the worker now retry, and a cancelled context stops the batch with the rest left claimable.
- **Impact:** none open. Every chart is still `replicaCount: 1` (`releases/charts/*/values.yaml:1`), so the multi-replica path is exercised by tests only.
- **Severity:** minor. **Size:** M (five workers plus the pocv follow-up). **Depends:** none. **Status:** **fixed**, verified against the code.

#### GAP-014 Qualification publishes without a transactional outbox
- **Expected:** `docs/ARCHITECTURE.md` s.3.1, `docs/architecture/POSTGRES_STANDARDS.md` s.3 ("All state changes MUST be accompanied by an Outbox Event in the same transaction").
- **Actual:** the session is written (`services/qualification/internal/usecase/check_eligibility.go:200`) and then the event is published directly (`:215-224` through `uc.publisher.PublishEligibilityChecked`); there is no `outbox_events` table in its migrations (CS s.8). Session-save errors for the failure path are discarded (`:122`, `_, _ =`).
- **Impact:** a crash between save and publish loses `evt.qual.checked` (and the session read by the BFF is still there, so the user flow survives; downstream consumers would not see the event).
- **Severity:** major (documented MUST). **Size:** M. **Depends:** none. **Status:** verified.

#### GAP-012 Bearer tokens persisted in outbox rows and forwarded in AMQP headers
- **Expected:** `docs/design/01` s.4.2 requires `Authorization` forwarding as "security context for downstream"; `docs/architecture/POSTGRES_STANDARDS.md` s.5 "Credentials: never hardcode"; persisting user tokens is not addressed by any doc (no doc statement either way).
- **Actual:** the catalog outbox publisher copies `Authorization` into the row's `Headers` (`services/product-catalog-management/internal/adapter/publisher/outbox_publisher.go:26-45`, written at `:48-56`); customer and party workers do the same (carried, CS s.8).
- **Impact:** user JWTs sit at rest in `outbox_events` until cleanup; replay by an attacker with DB access is possible while the token is valid (short-lived Auth0 access tokens reduce this). Rated on static reading only.
- **Severity:** major (security). **Size:** M. **Depends:** GAP-010 (what downstream actually needs). **Status:** verified for catalog, customer and party (task `gap-012-outbox-token-storage` re-checked all three: each copied `Authorization` into the row's headers). Fixed by that task: rows store the acting user only, existing rows are stripped by a migration per service, the contract is in `docs/design/01` s.4.2. Impact reasoning is the analyst's.

### Security

#### GAP-010 Only the BFF validates JWTs; no role, scope or ownership checks (CS-F6)
- **Expected:** `services/customer-management/docs/PRODUCTION_GAP_ANALYSIS.md:33` ("AuthN/AuthZ: Implemented. JWT Middleware added for RabbitMQ consumers"); `docs/design/01` s.4.2. No doc defines roles.
- **Actual:** customer-management and party-management only require that an `Authorization` header exists (`services/customer-management/internal/transport/rabbitmq/middleware.go:57-84`, carried CS s.5.1; party same); other services check nothing; the BFF has no role/scope check (CS s.5.7); the SPA shows `/debug` to every authenticated user (`Sidebar.tsx:123-131`).
- **Impact:** any authenticated user can run all CRUD, delete parties and read the debug stream (which contains PII, CS s.5.7). The doc claim at `PRODUCTION_GAP_ANALYSIS.md:33` is stronger than the code.
- **Severity:** major. **Size:** L. **Depends:** none. **Status:** carried (reviewers verified); no role model exists in the docs, so the target is undefined (Q3).

#### GAP-011 `/ws/events` is unauthenticated and both WebSocket upgraders accept any origin (CS-F6)
- **Expected:** `docs/ARCHITECTURE.md` s.3.2 (BFF to frontend over HTTP/WebSockets); `docs/design/01` s.3.2 (`ws://api/events`). No doc defines WebSocket auth.
- **Actual:** `CheckOrigin` returns true in both upgraders (`services/self-service/bff/cmd/server/main.go:25-27`; `internal/transport/http/websocket.go:20-22`); `/ws/events` (`main.go:93`) upgrades without auth, takes the client id from the `id` query parameter (`:101-106`) and carries `// TODO: Extract proper CorrelationID or UserID from Token` (`:101`).
- **Impact:** cross-site WebSocket hijacking and any client can subscribe to catalog events by choosing an id; today the payload is catalog data (low sensitivity); `/ws/debug` does validate a JWT (`websocket.go:128-140`).
- **Severity:** major. **Size:** S. **Depends:** none. **Status:** verified (reviewers and CS s.8).

#### GAP-029 Anonymous qualification session readable by id without ownership check
- **Expected:** `docs/plans/07_anonymous_access.md` (anonymous route allowlist); no doc requires ownership.
- **Actual:** `GET /api/qualification/session/{id}` is public (`services/self-service/bff/internal/auth/middleware.go:88-101`); no check ties the session to a caller (CS s.6.5, static).
- **Impact:** low (UUID guess), exposes address and offer data of the session if the id leaks.
- **Severity:** minor. **Size:** S. **Depends:** GAP-010. **Status:** carried, static.

### Persistence and data standards

#### GAP-015 POCV uses `gorm.AutoMigrate`; its SQL migrations and audit schema never run
- **Expected:** `docs/architecture/POSTGRES_STANDARDS.md` s.1 ("Never use `gorm.AutoMigrate()`", golang-migrate, run at startup) and s.5 (audit schema everywhere).
- **Actual:** `services/pocv/internal/app/app.go:47` `db.AutoMigrate(&repository.SagaTable{}, &repository.OutboxTable{})`; `services/pocv/internal/infrastructure/postgres/migrations/000001_init_schema.up.sql` and `000002_add_audit.up.sql` exist but no production code runs them and the Dockerfile does not copy them (CS s.5.6). `golang-migrate` is in `services/pocv/go.mod` but no non-test code imports it: `grep -rl golang-migrate services/pocv --include=*.go` finds only `internal/app/app_test.go:12` and `internal/adapter/repository/postgres_repo_integration_test.go:12`. So those tests apply the SQL migrations while production uses `AutoMigrate` (`app.go:47`); the tests do not exercise the production schema path.
- **Impact:** schema is driven by struct tags, drift from the checked-in SQL is invisible; the audit trigger never exists in `tmf_pocv_db`.
- **Severity:** major. **Size:** M. **Depends:** none. **Status:** verified.

#### GAP-016 `app.current_user` audit attribution missing in three services
- **Expected:** `docs/architecture/POSTGRES_STANDARDS.md` s.5 ("The Repository MUST execute `SELECT set_config('app.current_user', ?, true)` at the start of every transaction").
- **Actual:** present only in customer-management (`internal/infrastructure/postgres/tx_manager.go:22`), party-management (`party_repository.go:602`) and cart (`internal/adapter/repository/postgres_repo.go:39`); `grep -rln app.current_user services/` shows no other file. Catalog, qualification and POCV have audit migrations (catalog `000004/000005`, qualification `000002/000003`, pocv `000002`) but nothing sets the user.
- **Impact:** `audit.logged_actions` rows for those services have no user (and for POCV the trigger does not exist, GAP-015).
- **Severity:** major. **Size:** M. **Depends:** GAP-015. **Status:** verified.

#### GAP-017 Transaction ownership and `GetTx` helper not per standard in POCV and qualification
- **Expected:** `POSTGRES_STANDARDS.md` s.2 (transactions managed by the use case/service layer, injected into context, retrieved with `GetTx`).
- **Actual:** POCV's repository opens the transaction itself (`services/pocv/internal/adapter/repository/postgres_repo.go:59,87`) and the use case calls `repo.Create(ctx, saga, events)`; qualification has no `GetTx` or transaction manager (grep for `func GetTx` lists customer, party, cart, catalog only). Other services use `GetTx` (catalog `transaction_manager.go:44`, party `:39`, customer `utils.go:12`, cart `postgres_repo.go:24`).
- **Impact:** inconsistent pattern; harder to compose multi-step use cases atomically.
- **Severity:** minor. **Size:** M. **Depends:** none. **Status:** verified for the cited files.

#### GAP-018 gorm tags and infrastructure imports in domain packages
- **Expected:** `POSTGRES_STANDARDS.md` s.2 ("No `gorm` tags allowed" in `internal/core/domain`), `docs/ARCHITECTURE.md` s.2.2 ("Domain logic must never import `gorm`, `amqp`, or `gin`").
- **Actual:** `gorm:"..."` tags in `services/customer-management/internal/domain/{customer,outbox}.go`, `services/party-management/internal/domain/{party,outbox}.go`, `services/shopping-cart/internal/core/domain/cart.go`, `services/pocv/internal/core/domain/{models,saga}.go`; customer-management's `customer.go` also imports `gorm.io/gorm` and `tmf/pkg/rabbitmq` (`:9,11`). Catalog and qualification domains have none.
- **Impact:** domain is coupled to the ORM; no runtime impact. The `pkg/rabbitmq` import is already tracked in `task/go-format-lint-baseline-followups.json` (first item) and not re-reported.
- **Severity:** minor. **Size:** L (four services, DAO + mapper each). **Depends:** none. **Status:** verified.

#### GAP-019 No connection pool configuration
- **Expected:** `POSTGRES_STANDARDS.md` s.4 (`SetMaxIdleConns`, `SetMaxOpenConns`); `docs/ARCHITECTURE.md` s.1.3.
- **Actual:** `grep -rn "SetMaxOpenConns\|SetMaxIdleConns"` over `services/` and `pkg/` finds nothing in non-test code (verified). `gorm.Open`/`sql.Open` are called with defaults (`services/*/cmd/...`, `pocv/internal/app/app.go:42`, `qualification/cmd/server/main.go:64`).
- **Impact:** unbounded open connections under load; Postgres `max_connections` can be exhausted when replicas scale.
- **Severity:** minor. **Size:** S. **Depends:** none. **Status:** verified.

### Operations and observability

#### GAP-020 No health endpoints or probes for five services
- **Expected:** `docs/ARCHITECTURE.md` s.1.3 (resilience) does not mandate probes; `docs/KUBERNETES.md` (96 lines) does not mention probes. **No doc requires it**; the gap is the analyst's recommendation, and customer/party already set the pattern.
- **Actual:** `/health` only in customer-management and party-management (`cmd/server/main.go`, `internal/transport/http/health.go`); charts with probes: customer, party, self-service only (`releases/charts/*/templates/deployment.yaml`); the BFF, catalog, qualification, cart and pocv have no health handler (grep for `health` finds none outside tests).
- **Impact:** Kubernetes cannot detect a hung consumer or a lost RabbitMQ connection; rollouts proceed on process start only.
- **Severity:** major (operability). **Size:** M. **Depends:** none. **Status:** verified.

#### GAP-021 Tracing/metrics only in two services; documented metrics absent
- **Expected:** `docs/architecture/GENERAL_STANDARDS.md` s.4 (propagate `X-Correlation-ID`, `X-User-ID` across boundaries); `docs/ANALYSIS_BROADBAND.md` s.6.1-6.2 (`pocv_checkout_latency_seconds`, `qualification_success_count`, `decomposition_error_count`; `orderId/customerId/cartId` in every log line).
- **Actual:** OpenTelemetry and `/metrics` exist in customer-management and party-management only (`internal/infrastructure/telemetry/otel.go`, `middleware.go`); their tracing middleware is commented out (`listener.go:137,174`, carried). No metric named in the broadband doc exists (`grep -rn pocv_checkout_latency` finds none). Correlation id propagation over AMQP is implemented (`pkg/rabbitmq/headers.go:4-7`).
- **Impact:** no latency/error metrics for the order path; correlation by logs only.
- **Severity:** minor. **Size:** L. **Depends:** GAP-020 (shared HTTP listener). **Status:** verified.

#### GAP-022 `log.*` calls instead of `slog`
- **Expected:** `GENERAL_STANDARDS.md` s.4, `docs/ARCHITECTURE.md` s.1.4.
- **Actual:** 22 `log.Print*/Fatal*` calls in the BFF (e.g. `cmd/server/main.go` 10, `internal/transport/http/websocket.go` 6), 8 in POCV (`adapter/handler/rabbitmq_handler.go` 7, `adapter/worker/outbox_worker.go` 1), 8 in catalog (`adapter/worker/outbox_worker.go` 6, `adapter/publisher/rabbitmq_publisher.go` 2). Counts from grep today.
- **Impact:** unstructured lines without trace attributes in otherwise JSON logs.
- **Severity:** minor. **Size:** S. **Depends:** none. **Status:** verified.

#### GAP-030 Charts lack resources, HPA, PDB and NetworkPolicy
- **Expected:** none stated in `docs/KUBERNETES.md`; analyst recommendation.
- **Actual:** `resources: {}` in service charts (`releases/charts/{bff,customer-management,self-service,party-management,pocv}/values.yaml`); no HPA/NetworkPolicy/PDB templates (CS s.7.3).
- **Impact:** no requests/limits (scheduler and quota behaviour), no isolation of RabbitMQ/Postgres traffic.
- **Severity:** minor. **Size:** M. **Depends:** none. **Status:** verified for the listed values files, carried for the templates. `releases/charts/tmf-platform/` is a shared area.

### Design drift and scope

#### GAP-023 No Pricing service; cart is not reactive; no tax calculation
- **Expected:** `docs/design/03_cart_pricing_flow.md` s.1-5 (cart does not price; Pricing reacts to `evt.cart.session.updated` and answers `cmd.cart.price.update`, versions, tax, campaigns); `docs/plans/FINAL_IMPLEMENTATION_PLAN.md` 3.2 (`services/pricing`); `docs/design/01` s.2.2.
- **Actual:** no `services/pricing`; cart takes the price from the qualification session (`manage_items.go:95-130`); `cmd.cart.price.update` and `evt.cart.session.priced` have no real consumer/producer (CS s.4.2, s.5.5); `TaxIncluded` always false with `// TODO: Add tax calculation` (`services/qualification/internal/usecase/pricing.go:67`); customer-tier discounts live in qualification (`pricing.go:27-83`). *(Since moved to `services/pricing` in `gap-023-tier-discounts-to-pricing`; baseline text left as written.)*
- **Impact:** pricing logic is in the wrong place relative to the design, no tax, no race-version protection at pricing time.
- **Severity:** major (scope decision). **Size:** XL. **Depends:** Q2. **Status:** verified.

#### GAP-024 Catalog entrypoint is not `cmd/server/main.go`
- **Expected:** `GENERAL_STANDARDS.md` s.2 ("MUST have a `cmd/server/main.go`").
- **Actual:** `services/product-catalog-management/cmd/server/main.go` (was `cmd/`+`main.go` when found; moved by the GAP-024 task).
- **Impact:** convention only.
- **Severity:** minor. **Size:** S. **Depends:** none. **Status:** verified.

#### GAP-025 Rest of the ODA landscape and order-to-cash scope is not built
- **Expected:** `docs/ANALYSIS.md` s.2 (about 40 components: Quote, Configurator, Recommendation, Product Ordering, Product/Service/Resource Inventory, Service/Resource Ordering, Billing, Agreement, Trouble Ticket, WFM, ...); `docs/ANALYSIS_BROADBAND.md` s.1.1 lists Order Decomposition, Service Order, Resource Allocation, Credit Check, Quote, Rating/Invoicing/Payment Capture as **in scope**.
- **Actual:** 6 domain services plus mocks (GIS, inventory, billing). No inventory, billing, order management, quote, configurator, decomposition, trouble ticket service exists (CS s.2 notes).
- **Impact:** the implemented system is a vertical slice (qualify, cart, partial checkout); the docs describe order-to-cash. Whether the broadband doc is a target or a long-term vision is not stated; `FINAL_IMPLEMENTATION_PLAN.md` (APPROVED) stops at Phase 5 checkout.
- **Severity:** major (scope decision, no code defect). **Size:** XL. **Depends:** Q1. **Status:** verified as absence; intent unknown.

#### GAP-026 Contract drift vs `docs/interfaces/*.json` and design docs
- **Expected:** `docs/interfaces/billing.json` (`amount` as `{value,currency}`, `paymentMethodToken`, `description`); `docs/design/02_qualification_flow.md` s.3.3 and plan 2.2 name `evt.qual.eligibility.checked`; `docs/design/01` s.2.2 lists `evt.order.checkout.failed`.
- **Actual:** POCV sends `amount` as a bare number and a hard-coded token `tok_visa_mock` (`services/pocv/internal/usecase/saga_lifecycle.go:93-98`); mock-billing decodes `amount` as `float64` (`cmd/mock-billing/main.go:50`); the event is `evt.qual.checked`; no `evt.order.checkout.failed` anywhere in Go (grep empty). The GIS contract matches the mock fields (`inFootprint`, `zoneId`, `technology`, `cmd/mock-gis/main.go:92-94`); capacity returns `free` only (`cmd/mock-inventory/main.go:80`, contract has `total/used/reserved/free`; partial).
- **Impact:** consumers written to the JSON contracts would fail against the real producers; no real payment token flow.
- **Severity:** minor. **Size:** S (fix docs or code, one direction). **Depends:** none. **Status:** verified.

#### GAP-027 Documentation drift (CS-F10)
- **Expected:** docs describe the system; `docs/plans/FINAL_IMPLEMENTATION_PLAN.md` is "Canonical Roadmap".
- **Actual:** plan "APPROVED" with every box unchecked and a `services/pricing` that does not exist; `releases/README.md` references a missing `releases/flux/`; `docs/design/04` shows an Order Mgmt participant that does not exist; `POSTGRES_STANDARDS.md` s.1 names migration files `V1__init_schema.up.sql` while all services use `000001_*.up.sql` (golang-migrate's numeric convention; verified by `find ... -name '*.up.sql'`); `services/customer-management/docs/PRODUCTION_GAP_ANALYSIS.md:33` overstates JWT (GAP-010); `ARCHITECTURE.md` (UI) lists Radix/Virtual/useReducer not used (UI-F9).
- **Impact:** misleads new contributors and the agents that read these docs as the standard.
- **Severity:** minor. **Size:** S. **Depends:** GAP-002, GAP-023 (decisions change the target docs). **Status:** verified. `docs/ARCHITECTURE.md` and `docs/ANALYSIS.md` are shared areas; any edit needs an owner decision. **Resolved by `gap-027-documentation-drift`:** plan boxes checked against the code, `releases/README.md` no longer describes `releases/flux/` (it lives in tmf-gitops), POSTGRES_STANDARDS s.1 names the `000001_*` convention, the customer-management JWT claim says presence-check only, the UI architecture doc matches the code, and `docs/design/04` keeps Order Mgmt as a delivered participant. This report's findings above stay as the dated snapshot.

#### GAP-028 Mock providers are absent from the cluster deployment
- **Expected:** `docs/plans/FINAL_IMPLEMENTATION_PLAN.md` 2.3 (mock-inventory, mock-gis); `docs/interfaces/*.json` (providers must exist for qualification and the saga).
- **Actual:** no chart in `releases/charts/` and no entry in tmf-gitops for mock-gis, mock-inventory or mock-billing (CS s.7.4).
- **Impact:** in the dev cluster Check Availability's GIS/inventory RPCs and the saga's inventory/payment steps have no responder unless something outside both repositories provides one.
- **Severity:** major. **Size:** M. **Depends:** GAP-003. **Status:** **unverified** for the live cluster; absence from both repos is verified.

#### GAP-031 Dead code and committed artefacts
- **Expected:** none stated; hygiene. 100% coverage rule makes dead code expensive.
- **Actual:** cart `AddItemUseCase` and `CartRepository.AddItem` (`adapter/repository/cart_repo.go:19-48`; both since deleted, the shopping-cart part of `gap-031-dead-code-cleanup-general` is done, only `HandleUpdatePrice` remains), `HandleUpdatePrice` (`rabbitmq_handler.go:55`), POCV `ports.OrderRepository/EventPublisher/OrderUseCase` (removed with the unused `domain.Order*` types by `gap-031-dead-code-cleanup-general`), `cmd.customer.patch` bound without handler (binding removed from `listener.go` and `scripts/rabbitmq/definitions.json` by the same task; the gitops binding `tmf-gitops/clusters/dev/release/rabbitmq/customer-management/bindings.yaml` is left to a tmf-gitops board task), `tests/e2e/test_output.log` (removed by #430) and `antigravity_context.md` at the repo root (deleted and git-ignored by `gap-031-dead-code-cleanup-general`). `staticcheck -checks U1000` over all 9 modules reports nothing (it ignores exported identifiers).
- **Impact:** noise; dead paths count in coverage gaps.
- **Severity:** minor. **Size:** S. **Depends:** GAP-023. **Status:** carried, partly verified (the repo-side `cmd.customer.patch` binding is removed; only the gitops Binding remains).

#### GAP-032 Dockerfile Go tag newer than `go.mod`
- **Expected:** `.claude/harness.json` setup states Go 1.26.3 workspace.
- **Actual:** `go 1.26.2` in `go.work`/`go.mod`; Dockerfiles used `golang:1.27.0` when this was found (since fixed: they now build with `golang:1.26.7`, see `scripts/check-dockerfile-go-version.sh`).
- **Impact:** images are built with a newer toolchain than development and CI-less local checks.
- **Severity:** minor. **Size:** S. **Depends:** none. **Status:** verified (tag exists); no failure observed.

### Tests, coverage and CI

#### GAP-033..GAP-040 Go coverage below 100% (rule: 100% on all code)
- **Expected:** `.claude/harness.json` `coverage.threshold: 100`; `GENERAL_STANDARDS`-level rule `docs/ARCHITECTURE.md` s.1.5 (all functionality covered by unit and integration tests).
- **Actual** (`TESTCONTAINERS_HOST_OVERRIDE=host.containers.internal scripts/coverage-gate.sh go`, CS s.9.2; I re-ran `pkg` today: 44.8%):

| Gap | Module | Coverage | Largest holes (from CS s.9.2 and `go tool cover -func`) | Sev | Size | Task |
|---|---|---|---|---|---|---|
| GAP-033 | `pkg` | 45.1% (44.8% re-run) | `consumer.go` (`NewConsumer`, `Subscribe`, `Close` 0%), `publisher.go` (all 0%), `rpc.go` `acquire/release/Publish*/publishFireAndForget` 0% | major | L | `coverage-100-pkg` |
| GAP-034 | customer-management | 87.3% | `cmd` main/run, `runMigrations` 42.9%, listener `Start` 70.7% | minor | M | `coverage-100-customer-management` |
| GAP-035 | bff | 87.6% | `main` 66.1%, `me_handlers.go` Provision 67.4%, `auth/middleware.go` Validate 0% | minor | M | `coverage-100-bff` |
| GAP-036 | party-management | 86.6% | not itemised | minor | M | `coverage-100-party-management` |
| GAP-037 | pocv | 81.0% | lowest service | major | M | `coverage-100-pocv` |
| GAP-038 | catalog | 90.5% | not itemised | minor | S | `coverage-100-product-catalog-management` |
| GAP-039 | qualification | 86.7% | not itemised | minor | M | `coverage-100-qualification` |
| GAP-040 | cart | 89.6% | not itemised | minor | S | `coverage-100-shopping-cart` |

- **Impact:** the Go gate fails on every module; the ratchet in `.claude/harness.json` lets PRs proceed meanwhile. The UI is at 100% on all four metrics and enforced in `services/self-service/ui/vitest.config.ts` (no UI gap).
- **Depends:** GAP-033 first (every service imports `pkg`; a covered shared library simplifies service mocks). Tests for dead code (GAP-031) are wasted effort; remove first.
- **Status:** carried (two reviewers) plus `pkg` re-run today. The note in the task context that integration-tagged tests are excluded is not true of this tree (Section 1); the holes are untested code, not excluded tests.

#### GAP-041 `tests/e2e`: no coverage figure and Test3 fails on main
- **Expected:** `coverage.run` gate lists `tests/e2e` as a module; `docs/ARCHITECTURE.md` s.1.5 "Zero regressions".
- **Actual:** the gate prints `tests/e2e (tests)`; `TestE2ESuite/Test3_UnhappyPath_PaymentDeclined` fails with `e2e_test.go:409: Timeout waiting for compensation` after 61 s (CS s.9.2/9.4, reproduced twice by the analyst of that report; not re-run for this report). Cause not investigated (see GAP-004 for a hypothesis).
- **Impact:** a red main test suite hides regressions; coverage of `tests/e2e` itself is `n/a` by construction.
- **Severity:** major. **Size:** M. **Depends:** GAP-004. **Status:** carried. Investigation already owned by `task/go-format-lint-baseline-followups.json` (5th item); the coverage side by `coverage-100-e2e`.

#### GAP-042 CI has no lint, test or coverage gate (CS-F9, UI-F10)
- **Expected:** `docs/ARCHITECTURE.md` s.1.5 ("No code shall be merged without passing tests"); `.claude/harness.json` checks and coverage run.
- **Actual:** `.github/workflows/_service-ci-template.yml`, seven service workflows and `self-service-ci.yml` only build images and run semantic-release; no `go test`, `golangci-lint`, `yarn lint`, `vitest` or `helm lint`; triggers are pushes to `main`/`feature/**` etc., not pull requests (CS s.7.5, re-read via grep of workflow names today: 8 workflow files).
- **Impact:** gates run only on developers' machines; a red `main` (GAP-041) is unnoticed.
- **Severity:** major. **Size:** M. **Depends:** GAP-033..GAP-040 for the coverage gate to be green (the existing task proposes enabling it only after the coverage-100 tasks close). **Status:** verified. `.github/workflows/` is a human-merge path.
- **Task:** `task/ci-quality-gates.json` (covers it fully; not duplicated).

#### GAP-043 No cross-service contract tests
- **Expected:** `docs/ARCHITECTURE.md` s.1.5 (integration tests for event flows); `docs/design/04` s.4 (topics and payloads as contracts).
- **Actual:** CS-F1 (id mismatch), CS-F4 (payload shape) and GAP-026 all survived a green per-service test suite because each side tests against its own mock (BFF unit tests "use mocks and do not cross-check", CS s.6.4; "no test crosses the two services", CS s.5.5). The e2e suite is the only cross-service test and has its own failure (GAP-041).
- **Impact:** drift between producers and consumers is found late (or never).
- **Severity:** major. **Size:** M. **Depends:** GAP-001, GAP-008 (first two contracts to pin). **Status:** carried plus verified examples.
- **Recommendation:** shared payload structs in `pkg` or JSON-schema fixtures exercised by both sides.

#### GAP-044 Storybook build is broken (UI-F2)
- **Expected:** `services/self-service/docs/ARCHITECTURE.md` (Storybook as the component workbench); `.claude/skills/ui-architecture-review` concern G.
- **Actual:** `yarn build-storybook` fails (`SyntaxError ... 'storybook/internal/mocking-utils' does not provide an export named 'babelParser'`) since Dependabot PR #114 (commit `bffbcd9`) moved `storybook` and `@storybook/addon-vitest` to 11.x while `@storybook/react-vite`, `@storybook/builder-vite`, `@storybook/addon-a11y`, `@storybook/addon-docs` stayed on 10.x (UI_ANALYSIS F2, verified by the UI analyst and its reviewer). I did not rebuild it for this report.
- **Impact:** the tool meant for reusable components (the 12 `ui-component-*` tasks from PR #212 build components there; `ui-component-storybook-repair` owns the fix) is unusable; no CI step catches it (GAP-042).
- **Severity:** major. **Size:** S. **Depends:** none (touches `services/self-service/ui/package.json`, a shared area). **Status:** carried.

#### GAP-045 Testcontainers reaper disabled; Go tests may leak containers
- **Expected:** none in docs; hygiene.
- **Actual:** `TESTCONTAINERS_RYUK_DISABLED=true` in `/workspaces/tmf-solution/.devcontainer/devcontainer.json:78` (rootless Podman cannot run the privileged reaper, comment `:74-75`). Whether specific tests leak containers is **not reproduced** (my `pkg` run left none). The four `org.testcontainers.lang=go` containers seen running during this task (created 23:03 UTC, one session id) belong to another run.
- **Impact:** stale containers accumulate on the shared Podman host after failed or interrupted runs.
- **Severity:** minor. **Size:** S. **Depends:** none. **Status:** config verified, leak **unverified**.
- **Recommendation:** a `TestMain` that terminates its containers via `t.Cleanup`/`defer` and a documented cleanup command using the label `org.testcontainers.lang=go`.

## 5. Covered by in-flight work (not new)

| Item | Where | Owner |
|---|---|---|---|
| GAP-046 Smoke environment: compose build under Podman, `scripts/db-init.sql` bind mount, RabbitMQ topology not provisioned at compose up and startup races, `RABBITMQ_AUTO_DECLARE` read only by party-management (CS-F3) | `docker-compose.yml`, services | `task/go-format-lint-baseline-followups.json` (items 2-4). CS-F3 fact: `grep AUTO_DECLARE` finds only `party-management/internal/config/config.go:23` (re-verified). Severity if unowned: major. | - |
| customer-management domain imports `pkg/rabbitmq` | `internal/domain/customer.go:11` | same task, item 1 (see GAP-018 for the rest of the domain-purity gap) |
| e2e Test3 investigation | `tests/e2e/e2e_test.go:409` | same task, item 5 (GAP-041) |
| GAP-047 UI findings UI-F3..UI-F16 (duplicated layout shell, unused documented stack, hand-rolled polling, auth-token race, no error boundary/404, native dialogs, hard-coded "API online", `/ws` not proxied by nginx, two lockfiles, orphan files, large components) and component extraction | `services/self-service/ui` | `task/analysis-ui-issues.json` (will create tasks), `task/analysis-reusable-components.json`, and the 12 `ui-component-*` tasks on `main` (`ui-component-app-shell`, `-button`, `-confirm-dialog`, `-deletion-polling`, `-detail-section`, `-form-field`, `-lazy-route`, `-list-scaffold`, `-page-header`, `-state-cards`, `-status-badge`, `-storybook-repair`; listed from `task/` on `9d0dba4`). UI test coverage is already 100%. Severity per UI_ANALYSIS: UI-F3 High, UI-F4..F10 Medium, UI-F1, F11-F16 Low. | - |
| Coverage-100 per module | see GAP-033..GAP-040 | `task/coverage-100-*.json` |
| CI gates | GAP-042 | `task/ci-quality-gates.json` |
| Follow-ups of analyses | stale line refs in CURRENT_STATE/UI_ANALYSIS | `task/analysis-current-state-followups.json`, `task/analysis-ui-followups.json`, `task/coverage-100-demo-ui-followups.json` |

## 6. Counts and dependency order

Tally of the 45 numbered gaps in the index (GAP-001..GAP-045; GAP-046/047 are covered-only rows):

- Blockers: 3 (GAP-001, 002, 003).
- Majors: GAP-004, 005, 006, 008, 009, 010, 011, 012, 014, 015, 016, 020, 023, 025, 028, 033, 037, 041, 042, 043, 044 = 21.
- Minors: GAP-007, 013, 017, 018, 019, 021, 022, 024, 026, 027, 029, 030, 031, 032, 034, 035, 036, 038, 039, 040, 045 = 21.

(3 + 21 + 21 = 45.)

Suggested order (analyst's recommendation, derived from the Depends columns):

1. Decisions Q1-Q3 (below).
2. GAP-001 and GAP-003 (small, unblock the saga), then GAP-004, GAP-005, GAP-007; GAP-002 per Q1.
3. GAP-033 (`pkg`), GAP-006 (DLQ/retry in `pkg`), then the per-service coverage tasks; GAP-042 enables CI once coverage is reachable.
4. Security group GAP-010, 011, 012, 029 together.
5. Persistence group GAP-015, 016, 014, 017, 019 per service.
6. Operability group GAP-020, 021, 022, 030, 028.
7. GAP-023/025 only after scope decisions; docs GAP-027 last, after the decisions land.

## 7. Open questions for the owners (not assumed)

- **Q1 (answered 2026-12-21: D, the landscape is a real target; Phase 5 is the first slice; Order Management becomes a real TMF622 service; see `gap-025-order-to-cash-scope`):** Is the order-to-cash landscape in `docs/ANALYSIS.md` and `docs/ANALYSIS_BROADBAND.md` (which lists Order Decomposition, Billing, Quote and others as *in scope*) a target for this repository, or a long-term vision with `FINAL_IMPLEMENTATION_PLAN.md` as the real scope? This decides GAP-002 and GAP-025.
- **Q2 (answered 2026-12-21: A, a separate pricing service; see `gap-023-pricing-scope-decision`):** Should pricing move to a separate Pricing service (design 03, plan 3.2) or is "price from the qualification session" the accepted design? This decides GAP-023 and which doc to correct (GAP-027).
- **Q3 (answered 2026-12-21: A, five roles (anonymous, customer, catalog_manager, customer_agent, admin) with fine-grained scopes from an Auth0 custom claim; see `gap-010-jwt-roles-scopes-authorization`, split into that BFF/UI task and `gap-010-backend-scope-enforcement`):** What roles/scopes exist and who may call which BFF route, delete parties or read `/ws/debug`? No doc defines it (GAP-010).
- **Q4 (answered 2026-12-21: the gitops changes are tracked on the tmf-gitops board, not this one; tracked as `gap-006-dlq-queue-topology-gitops`, `gap-009-customer-get-binding-gitops` and `gap-028-mock-provider-gitops` on the tmf-gitops board, imported by tmf-gitops PR #2 (branch `task/import-tmf-ai-demo-gitops-gaps`), after this repository's PR #253 removed them from this board):** Are the tmf-gitops topology changes (GAP-006, GAP-009) tasked in the tmf-gitops board or in this one? That repository was read-only for this analysis.
- **Q5 (answered 2026-12-21: B, a local token issuer for dev and tests, real Auth0 users optional; see `dev-local-token-issuer`):** How do agents and tests get logged-in tokens without Auth0 credentials?
- **Q6 (answered 2026-12-21: tests clean up their own containers, and Ryuk is tried too; see `gap-045-testcontainers-cleanup`):** How are leaked test containers avoided on the shared host?

## 8. Unverified items

1. CS-F1, F2, F4, F5 were conclusions from code and manifests; for this report I re-read the code for F1, F2 (blockers) and F4, F5, but nothing ran against a live stack.
2. GAP-009: whether customer-management's startup queue declare and `QueueBind` succeed under the production user permissions (`configure=""`, `write`/`read` `.*`), and the real topology in the cluster.
3. GAP-028 and the whole cluster state: no cluster access; `flux build` not run.
4. GAP-004 as the cause of the e2e Test3 timeout; GAP-041 not re-run today.
5. GAP-045 leaks.
6. GAP-012, GAP-013 for the customer-management/party/cart/pocv workers and GAP-010/029 details are carried from CURRENT_STATE and not re-read.
7. Per-service `docs/*.md` claims were only checked for the items cited (pocv timeouts/compensation/retry, customer-management JWT, cart/qualification structure); the remaining claims in `services/*/docs/` and `services/self-service/docs/ANALYSIS_ORDERING.md` (1187 lines) were not compared with code.
8. No dead-code tool was run (GAP-031).

## 9. Appendix: commands used

```
git grep -n "go:build"                                   # empty: no build tags in the repo
cd pkg && TESTCONTAINERS_HOST_OVERRIDE=host.containers.internal go test -coverprofile=... ./... && go tool cover -func=...
grep -rn "AutoMigrate|SetMaxOpenConns|SetMaxIdleConns|app.current_user|x-dead-letter|AUTO_DECLARE" services pkg
grep -rln 'gorm:"' services/*/internal/**/domain ; grep -rn "log\.Print|log\.Fatal" services
grep -rn "order.management|TIMED_OUT|checkout.failed|pocv_checkout" --include=*.go .
docker manifest inspect golang:1.26.7
tmf-gitops: grep -n routingKey bindings.yaml ; grep x-dead-letter */queues.yaml   # read-only
```

## 10. GAP -> task mapping

Created by `task/analysis-gap-tasks.json`. Milestone M2 = blocker/major, M3 = minor. "Blocked (Qn)" = the task carries an
unanswered `questions` entry for owner question Qn (section 7) and is not ready until the user answers; a task that only
`depends_on` a blocked task is blocked transitively. Gaps owned by an existing task get no new task. No existing task was edited
(`go-format-lint-baseline-followups` and `ui-component-storybook-repair` are in flight/untouched), so where the owner's checklist does not
name the gap, that is stated here.

| Gap | Task(s) | State / note | `depends_on` (generated from the task JSON) |
|---|---|---|---|
| GAP-001 | `gap-001-saga-id-mismatch` | ready (M2) | - |
| GAP-002 | `gap-002-order-management-step` | Q1 answered (option D, recorded on `gap-025-order-to-cash-scope`); also after `gap-023-pricing-service` (compose/go.work ordering) | `gap-025-order-to-cash-scope`, `gap-007-saga-handler-idempotency`, `gap-023-pricing-service` |
| GAP-003 | `gap-003-mock-billing-deployable` | after `go-format-lint-baseline-followups` (shares `docker-compose.yml`) | `go-format-lint-baseline-followups`, `gap-024-catalog-entrypoint` |
| GAP-004 | `gap-004-saga-compensation-completes` | after GAP-001, GAP-003; its e2e re-run overlaps item 5 of `go-format-lint-baseline-followups` | `gap-001-saga-id-mismatch`, `gap-003-mock-billing-deployable` |
| GAP-005 | `gap-005-saga-timeout-monitor` | after GAP-001, GAP-004 | `gap-001-saga-id-mismatch`, `gap-004-saga-compensation-completes` |
| GAP-006 | `gap-006-rabbitmq-dlq-retry-lib` (after `coverage-100-pkg`); `gap-006-dlq-queue-topology-gitops` (tmf-gitops board) | library part ready after pkg coverage; the gitops task moved to the tmf-gitops board (Q4, PR #253), where its `depends_on` is empty and the ordering after the library part is in its description | gap-006-rabbitmq-dlq-retry-lib: `coverage-100-pkg`; gap-006-dlq-queue-topology-gitops: - (tmf-gitops board) |
| GAP-007 | `gap-007-saga-handler-idempotency` | after GAP-005 (same file) | `gap-005-saga-timeout-monitor` |
| GAP-008 | `gap-008-catalog-cart-offering-payload` | ready (M2) | - |
| GAP-009 | `gap-009-customer-get-binding-gitops` (tmf-gitops board) | moved to the tmf-gitops board (Q4, PR #253); includes the unverified runtime-bind check | gap-009-customer-get-binding-gitops: - (tmf-gitops board) |
| GAP-010 | `gap-010-jwt-roles-scopes-authorization` (BFF/UI), `gap-010-backend-scope-enforcement` (backends) | Q3 answered; split (was L); after the pkg chain (`gap-045`, `gap-021-otel`), `ui-component-lazy-route`, GAP-012 and `dev-local-token-issuer` (tokens per role, Q5); the backend task follows the BFF/UI task (it reuses its scope names); role model documented in service docs, not `docs/ARCHITECTURE.md` | gap-010-jwt-roles-scopes-authorization: `gap-045-testcontainers-cleanup`, `gap-021-otel-tracing-metrics-all-services`, `ui-component-lazy-route`, `gap-012-outbox-token-storage`, `dev-local-token-issuer`; gap-010-backend-scope-enforcement: `gap-010-jwt-roles-scopes-authorization`, `gap-012-outbox-token-storage`, `gap-045-testcontainers-cleanup`, `gap-021-otel-tracing-metrics-all-services`, `dev-local-token-issuer` |
| GAP-011 | `gap-011-ws-events-auth-origin` | ready (M2) | - |
| GAP-012 | `gap-012-outbox-token-storage` | after GAP-013; no longer waits on GAP-010 (GAP-010 now follows GAP-012) | `gap-013-outbox-skip-locked` |
| GAP-013 | `gap-013-outbox-skip-locked` | after GAP-022 (same worker files) | `gap-022-slog-migration` |
| GAP-014 | `gap-014-qualification-outbox` | ready (M2) | - |
| GAP-015 | `gap-015-pocv-golang-migrate` | ready (M2) | - |
| GAP-016 | `gap-016-audit-current-user` | after GAP-015, GAP-014 | `gap-015-pocv-golang-migrate`, `gap-014-qualification-outbox` |
| GAP-017 | `gap-017-tx-ownership-gettx` | after GAP-016 | `gap-016-audit-current-user` |
| GAP-018 | `gap-018-domain-purity-customer-management`, `gap-018-domain-purity-party-management`, `gap-018-domain-purity-shopping-cart`, `gap-018-domain-purity-pocv` | split per service, each after its `coverage-100-*` task; customer-management also after `go-format-lint-baseline-followups` (item 1 is the `pkg/rabbitmq` import, not repeated) | gap-018-domain-purity-customer-management: `go-format-lint-baseline-followups`, `coverage-100-customer-management`; gap-018-domain-purity-party-management: `coverage-100-party-management`; gap-018-domain-purity-shopping-cart: `coverage-100-shopping-cart`; gap-018-domain-purity-pocv: `coverage-100-pocv`, `gap-017-tx-ownership-gettx` |
| GAP-019 | `gap-019-db-pool-settings` | after GAP-024, GAP-015 | `gap-024-catalog-entrypoint`, `gap-015-pocv-golang-migrate` |
| GAP-020 | `gap-020-health-endpoints-probes` | after GAP-024, 019, 022 and `gap-028-mock-provider-charts` (shared main.go / umbrella chart) | `gap-024-catalog-entrypoint`, `gap-019-db-pool-settings`, `gap-022-slog-migration`, `gap-028-mock-provider-charts` |
| GAP-021 | `gap-021-otel-tracing-metrics-all-services`, `gap-021-business-metrics-log-fields` | split (L); after GAP-020 and the pkg chain | gap-021-otel-tracing-metrics-all-services: `gap-020-health-endpoints-probes`, `gap-045-testcontainers-cleanup`; gap-021-business-metrics-log-fields: `gap-021-otel-tracing-metrics-all-services` |
| GAP-022 | `gap-022-slog-migration` | after GAP-011 (BFF files) | `gap-011-ws-events-auth-origin` |
| GAP-023 | `gap-023-pricing-scope-decision` (closed; Q2 answered: separate service), `gap-023-pricing-service`, `gap-023-tax-calculation` | service and tax follow the decision (service also after GAP-032); if the answer is "keep qualification pricing" they are closed as not needed | gap-023-pricing-service: `gap-023-pricing-scope-decision`, `gap-003-mock-billing-deployable`, `gap-028-mock-provider-charts`, `gap-030-chart-resources-hpa-pdb-netpol`, `gap-032-dockerfile-go-version`; gap-023-tax-calculation: `gap-023-pricing-service` |
| GAP-024 | `gap-024-catalog-entrypoint` | ready (M3) | - |
| GAP-025 | `gap-025-order-to-cash-scope` | closed; Q1 answered (option D), follow-on tasks `gap-025-*` created | - |
| GAP-026 | `gap-026-interface-contract-drift` | after GAP-003, GAP-007 | `gap-003-mock-billing-deployable`, `gap-007-saga-handler-idempotency` |
| GAP-027 | `gap-027-documentation-drift` | after GAP-002, `gap-023-pricing-scope-decision`, GAP-025 (Q1 and Q2 are answered). Existing `analysis-current-state-followups` does not name CS-F10, so it is not an owner | `gap-002-order-management-step`, `gap-023-pricing-scope-decision`, `gap-025-order-to-cash-scope` |
| GAP-028 | `gap-028-mock-provider-charts`; `gap-028-mock-provider-gitops` (tmf-gitops board) | charts after GAP-003; the gitops task moved to the tmf-gitops board (Q4, PR #253) | gap-028-mock-provider-charts: `gap-003-mock-billing-deployable`; gap-028-mock-provider-gitops: - (tmf-gitops board) |
| GAP-029 | `gap-029-anonymous-session-ownership` | after GAP-010 (BFF/UI task; Q3 answered) | `gap-010-jwt-roles-scopes-authorization` |
| GAP-030 | `gap-030-chart-resources-hpa-pdb-netpol` | after GAP-020 | `gap-020-health-endpoints-probes` |
| GAP-031 | `gap-031-dead-code-cleanup-general` (ready); `gap-031-dead-code-cleanup` (only `HandleUpdatePrice`) | general part ready; the `HandleUpdatePrice` part is after `gap-023-pricing-scope-decision` (Q2 answered: separate pricing service, so the handler is kept or re-wired; the task verifies) | gap-031-dead-code-cleanup-general: -; gap-031-dead-code-cleanup: `gap-023-pricing-scope-decision` |
| GAP-032 | `gap-032-dockerfile-go-version` | after GAP-003 (pocv Dockerfile); `gap-023-pricing-service` follows it (go.work) | `gap-003-mock-billing-deployable` |
| GAP-033 | existing `coverage-100-pkg` | no new task; `gap-006-rabbitmq-dlq-retry-lib`, `gap-043`, `gap-045` wait for it | - |
| GAP-034 | existing `coverage-100-customer-management` | no new task | - |
| GAP-035 | existing `coverage-100-bff` | no new task | - |
| GAP-036 | existing `coverage-100-party-management` | no new task | - |
| GAP-037 | existing `coverage-100-pocv` | no new task | - |
| GAP-038 | existing `coverage-100-product-catalog-management` | no new task | - |
| GAP-039 | existing `coverage-100-qualification` | no new task | - |
| GAP-040 | existing `coverage-100-shopping-cart` | no new task | - |
| GAP-041 | existing `coverage-100-e2e` (coverage) and `go-format-lint-baseline-followups` item 5 (Test3 investigation) | no new task; the likely cause is GAP-004, whose task re-runs Test3. Neither owner's checklist names GAP-004/GAP-041, noted here only | - |
| GAP-042 | existing `ci-quality-gates` | no new task; covers it fully | - |
| GAP-043 | `gap-043-cross-service-contract-tests` | after GAP-001, GAP-008, `gap-006-rabbitmq-dlq-retry-lib` | `gap-001-saga-id-mismatch`, `gap-008-catalog-cart-offering-payload`, `gap-006-rabbitmq-dlq-retry-lib` |
| GAP-044 | existing `ui-component-storybook-repair` | no new task | - |
| GAP-045 | `gap-045-testcontainers-cleanup` | after `coverage-100-pkg`, GAP-043 | `coverage-100-pkg`, `gap-043-cross-service-contract-tests` |
| GAP-046 | existing `go-format-lint-baseline-followups` (items 2-4) | covered-only row | - |
| GAP-047 | existing `analysis-ui-issues`, `analysis-reusable-components`, `ui-component-*` | covered-only row | - |

Owner questions on the board: Q1 on `gap-025-order-to-cash-scope` (`gap-002-order-management-step` takes its answer, and carries no copy of the question); Q2 on
`gap-023-pricing-scope-decision`; Q3 on `gap-010-jwt-roles-scopes-authorization` and `gap-029-anonymous-session-ownership`; Q4 on the three gitops tasks
(`gap-006-dlq-queue-topology-gitops`, `gap-009-customer-get-binding-gitops`, `gap-028-mock-provider-gitops`). All were answered on 2026-12-21 (Q1-Q3 on those tasks; Q4 moved those three tasks to the tmf-gitops board, see PR #253 and tmf-gitops PR #2).
