# Current State of tmf-ai-demo

Knowledge base for the gap analysis. Task: `task/analysis-current-state.json`.

- **Baseline:** `origin/main` at `45a2b9e` (PR #209, UI coverage at 100% enforced in `vitest.config.ts`),
  which includes `8350cc0` (PR #206, gofmt/vet/golangci-lint green on all 9 Go modules). This document
  describes `main` at that commit. The branch is rebased on `9e20aba` (PR #210), which only adds
  `docs/analysis/UI_ANALYSIS.md` and task files, so no code described here changed. The body below
  still describes that baseline; merges since then are listed in "Changes since the baseline" below and
  are not folded into the sections.
- **Sibling repo:** `/workspaces/tmf-solution/tmf-gitops` (Flux manifests) was read only, at commit
  `061bcf9` on branch `chore/harness-setup`.
- **Evidence convention:** `path:line` is relative to the tmf-ai-demo repo root unless it starts with
  `tmf-gitops/`. "Static" means derived from reading code or manifests only; nothing in this
  document was observed running against a live stack unless it says so (see section 11). Anything not
  verified is tagged **[unverified]**.
- **Not covered:** `docs/ARCHITECTURE.md` and `docs/ANALYSIS.md` are shared areas and were only
  cited, not edited. Run-time behaviour on a live compose stack or cluster was not exercised.

> **Changes since the baseline (`45a2b9e` to `0e0fd26`): read before trusting sections 3, 5, 6, 8, 9.**
> Refreshed after `go-format-lint-baseline-followups` merged (#213). The stale findings named below were
> re-checked against `8b4f9d5` and marked inline in their sections (marked "stale after #NNN"); the remaining
> claims in sections 5 to 9 were not re-verified, see the last bullet.
>
> - #213: compose smoke environment fixed (db-init and RabbitMQ topology baked into images, `scripts/rabbitmq/definitions.json`), customer-management `AuthContextKey` moved out of the domain package, stale `go.mod`/`go.sum` tidied so images build, e2e Test3 fixed (offering price seeded on `catalog_events`). The Test3 failure in 6.4 and 9.2/9.4 no longer holds on main.
> - #215: Storybook build repaired (5.8, `UI_ANALYSIS.md` F2).
> - #245: BFF/POCV saga id mismatch fixed, so checkout status resolves (6.4 F1 no longer holds).
> - #247: `pkg` coverage raised to 100% (the `pkg` row of 9.2 is outdated). #249: DLX/DLQ and bounded retry for `pkg/rabbitmq` consumers; this invalidates F7 (section 1 and 3) and the F7 mentions in 5.6 and 8; #257 then added the local RabbitMQ definitions for the DLX/DLQ queues (`scripts/rabbitmq/definitions.json`). #251: qualification events published through a transactional outbox, with `FOR UPDATE SKIP LOCKED`; this invalidates the "no outbox in qualification" claim in 8 and 5.4, and F8 no longer covers qualification.
> - #244, #246, #248, #250, #252: shared demo-ui components extracted (app shell, `StatusBadge`, `LoadingState`/`ErrorState`, `PageHeader`, `SearchBar`/`DataTable`); UI paths and counts in 5.8 may differ.
> - #212, #214, #216, #253, #255, #256: analysis, gap and decision docs and board tasks (no code).
> - Not re-verified: a full pass over sections 4 to 9 (file/line numbers, coverage, per-service claims) against current main is larger than one PR and is tracked by the board task `analysis-current-state-reverify`. Until it lands, treat line numbers in those sections as approximate.

## Contents

1. Summary of findings
2. Inventory (modules, services, charts)
3. Shared library `pkg/rabbitmq`
4. Messaging topology (exchanges, queues, routing keys)
5. Per-service sections (customer-management, party-management, product-catalog-management,
   qualification, shopping-cart, pocv, demo-ui BFF, demo-ui UI)
6. End-to-end flows mapped to code
7. Deployment path (docker-compose, Dockerfiles, Helm, tmf-gitops, CI)
8. Observability, auth and security posture
9. Tests, coverage and quality gates
10. TODO/FIXME, dead code and doc drift
11. Unverified items and how they were checked
12. Appendix: commands used

---

## 1. Summary of findings

What works end to end, by static reading and by the existing test suites:

- Anonymous "Check Availability": BFF publishes `cmd.qual.eligibility.check`, qualification
  runs a GIS + inventory + catalog scatter-gather, persists a session and the BFF polls it
  (`services/demo-ui/bff/internal/transport/http/order_handlers.go:68`, `services/qualification/internal/usecase/check_eligibility.go:72`).
- Login and customer provisioning: `GET /api/me/customer` and `POST /api/me/provision` find or
  create a Party then a Customer, keyed by email (`services/demo-ui/bff/internal/transport/http/me_handlers.go:82`, `:122`).
- Party, Customer and Catalog CRUD through the BFF over RabbitMQ RPC (section 5).
- Cart add/remove with price taken from a qualification session (`services/shopping-cart/internal/usecase/manage_items.go:95`).

What is broken, missing or inconsistent (each is detailed in the cited section):

| # | Finding | Section |
|---|---------|---------|
| F1 | Checkout/saga status cannot work through the BFF: the BFF generates a `sagaId` that POCV ignores (POCV creates its own UUID), and the BFF queries POCV with `{"id": ...}` while POCV reads `sagaId`. Static finding. | 6.4 |
| F2 | The saga can never reach COMPLETED in this repo: nothing consumes `cmd.order.management.create` or emits `evt.order.management.created` (no order-management service). Payment is simulated by `pocv/cmd/mock-billing`, which is not in docker-compose, has no Dockerfile target (verified: `services/pocv/Dockerfile:8` builds only `./cmd/server/main.go` and has no build arg, unlike qualification's `CMD_PATH`) and no chart; compose checkout therefore stalls at PAYMENT. | 6.4 |
| F3 | `RABBITMQ_AUTO_DECLARE` is set to `true` for 9 compose services but only party-management reads it. customer-management always uses passive declares, so it needs pre-provisioned topology. | 4.3 |
| F4 | Catalog events carry `{"productOffering": {...}}` but the cart's catalog sync reads top-level `id` and `price.amount`, so the cart price table is probably never populated from catalog events. Static finding. | 5.5 |
| F5 | In the dev cluster, `query.customer.get` on exchange `tmf.customer` (what the BFF sends) has no binding in `tmf-gitops`; only `customer.events -> customer_rpc_queue` is bound. Static finding. | 4.4 |
| F6 | JWT handling: only the BFF validates JWTs. customer-management and party-management only check that an `Authorization` header is present, other services check nothing. The BFF has no role/scope authorization: any authenticated user can run all CRUD. `/ws/events` has no authentication and `CheckOrigin` accepts every origin (both **verified**, section 8). | 8 |
| F7 | **Stale after #249 (and #257):** `pkg/rabbitmq` consumers now declare their queues with `x-dead-letter-exchange` (`consumer.go:204`), retry transient errors with backoff and dead-letter the rest; see section 3. The gitops queue state below was read at `061bcf9` and not re-checked. Baseline text: `pkg/rabbitmq` consumer `Nack(false,false)`s on any handler error and declares its queues with no arguments, hence no `x-dead-letter-exchange` (verified in `consumer.go:92-94`); "return err // Retry" comments in POCV are therefore misleading. A DLX argument exists only for party (compose auto-declare, `listener.go:110`) and in `tmf-gitops` only for the 4 customer/party queues (`customer.commands`, `customer.events`, `party.commands`, `party.events`); the bff, pocv, catalog, qualification and cart queues in gitops carry none. Customer-management's own queue is passive-declared and relies on that topology. | 3 |
| F8 | Partly stale after #251 (the new qualification worker uses `SKIP LOCKED`): the other outbox workers poll without `SKIP LOCKED` (grep finds the keyword only in the qualification worker and two comments); more than one replica can publish an event twice. | 8 |
| F9 | Go coverage is 45-91% per module (gate target is 100%); the UI is at 100/100/100/100 (109 files, 629 tests) with thresholds enforced in `vitest.config.ts`; CI runs no lint, test or coverage gate. | 9 |
| F10 | Documentation drift: `releases/README.md` describes a `releases/flux/` that does not exist; `docs/plans/FINAL_IMPLEMENTATION_PLAN.md` is "APPROVED" with every box unchecked and describes a separate Pricing service that does not exist. | 10 |

---

## 2. Inventory

Derived from `go.work` (9 modules), `services/`, `releases/charts/`, `.github/workflows/`.

| Module / artefact | Path | Go module | Entry point(s) | Own DB | Image / chart |
|---|---|---|---|---|---|
| Shared lib | `pkg/` | `tmf/pkg` | none (library) | no | no |
| Customer Management | `services/customer-management` | `tmf/services/customer-management` | `cmd/server/main.go` | `tmf_customer_db` | Dockerfile, chart |
| Party Management | `services/party-management` | `tmf/services/party-management` | `cmd/server/main.go` | `tmf_party_db` | Dockerfile, chart |
| Product Catalog | `services/product-catalog-management` | `tmf/services/product-catalog-management` | `cmd/main.go` | `tmf_catalog_db` | Dockerfile, chart |
| Qualification | `services/qualification` | `tmf/services/qualification` | `cmd/server`, `cmd/mock-gis`, `cmd/mock-inventory` | `tmf_qualification_db` + Redis/Valkey | one Dockerfile (`CMD_PATH` arg), chart (server only) |
| Shopping Cart | `services/shopping-cart` | `tmf/services/shopping-cart` | `cmd/server/main.go` | `tmf_cart_db` | Dockerfile, chart |
| POCV (saga) | `services/pocv` | `tmf/services/pocv` | `cmd/server`, `cmd/mock-billing` | `tmf_pocv_db` | Dockerfile (server only), chart |
| Demo UI BFF | `services/demo-ui/bff` | `tmf/services/demo-ui/bff` | `cmd/server/main.go` | none | Dockerfile, chart `bff` |
| Demo UI SPA | `services/demo-ui/ui` | (Node, Yarn 4) | Vite app | none | Dockerfile (nginx), chart `demo-ui` |
| E2E tests | `tests/e2e` | `tmf/tests/e2e` | `e2e_test.go` | testcontainers | none |

Evidence: `go.work:1-12`, `docker-compose.yml`, `services/*/Dockerfile`, `releases/charts/*/Chart.yaml`.

Notes:

- The 8 "services" in the task description are customer-management, party-management,
  product-catalog-management, qualification, shopping-cart, pocv, bff and demo-ui (SPA). Three
  mock providers (`mock-gis`, `mock-inventory`, `mock-billing`) are additional binaries.
- No Inventory, GIS, Billing, Order-Management or Pricing service exists; they are mocked or absent
  (see 6.4 and `docs/design/01_architecture_eda.md`, `docs/interfaces/{gis,inventory,billing}.json`).
- All Go modules declare `go 1.26.2` (`go.work:1`, each `go.mod`). Dockerfiles build with
  `golang:1.27.0` (e.g. `services/customer-management/Dockerfile:2`); the devcontainer has go1.26.3
  (`go version`). Whether the `golang:1.27.0` tag exists was **[unverified]** (not pulled).
- Approximate non-test Go size: pkg 1.8k lines total incl. tests; services 3.3k to 10k lines each
  including tests (`find ... | xargs wc -l`).

### 2.1 Service transport model

None of the 7 Go back-end services exposes a business HTTP API. They are RabbitMQ consumers/RPC
servers. customer-management and party-management also serve `/health` and `/metrics` over HTTP
(`services/customer-management/cmd/server/main.go:172-190`, `services/party-management/cmd/server/main.go:126-139`).
The only business HTTP API is the BFF (section 5.7). "TMF API implemented" below therefore means
"routing keys handled", with the TMF resource they model.

---

## 3. Shared library `pkg/rabbitmq`

Files: `consumer.go` (271 lines), `publisher.go` (119), `rpc.go` (391), `context.go`, `headers.go`,
`keys.go`, `topics.go`.

- **Topics registry** (`pkg/rabbitmq/topics.go:4-24`): 19 constants used by qualification, cart, POCV, mocks and the e2e tests.
  Customer, party and catalog keys are NOT in the registry; they are string literals or per-service constants.
- **Consumer** (`consumer.go:53-111`): declares a durable topic exchange and durable queue, unless
  `RABBITMQ_PASSIVE_DECLARE=true` (`:80`, `:91`), in which case it only checks existence. `Subscribe`
  binds the queue and starts one consume loop per queue (`:114`). Per-message timeout via `WithMessageTimeout`.
  Unmatched routing key: logged and `Ack`ed (`:160-164`). Handler error: stale after #249. The
  consumer now retries a transient error up to `DefaultMaxRetries` (3) times with doubling backoff from 500 ms,
  then `Nack(false, false)`s; a `Permanent(err)` is nacked on the first failure (`consumer.go:31-50,74-80,271-296`).
  Non-passive declaration creates the queue with `x-dead-letter-exchange` = `<queue>.dlx` (override with
  `WithDeadLetterExchange`) (`:188-204`); in passive mode the DLX topology must be provisioned externally (`:174`),
  locally via `scripts/rabbitmq/definitions.json` (#257).
- **Publisher** (`publisher.go`): `Publish(ctx, exchange, key, body)`, `PublishToQueue` (used for RPC replies),
  `DeclareTopicExchange` (passive when `RABBITMQ_PASSIVE_DECLARE=true`, `:55-62`).
- **RPC client** (`rpc.go:82-391`): Direct Reply-To (`amq.rabbitmq.reply-to`, `:18`), channel pool for
  fire-and-forget publishes, pending map by correlation id, reconnect loop (`:203`).
  Plan `docs/plans/05_rpc_client_hardening.md` ("Status: IMPLEMENTED") describes this.
- **Context propagation** (`context.go`): `X-Correlation-ID`, `X-User-ID`, `user`, `Authorization` are copied
  between `context.Context` and AMQP headers. The raw JWT travels as an AMQP header between services.
- **Tests:** `rpc_integration_test.go` (749 lines), routing and context tests. Coverage 45.1% in my baseline run (section 9); stale after #247, which raised `pkg` to 100%.

---

## 4. Messaging topology

### 4.1 Exchanges used in code

| Exchange | Type | Used by (evidence) |
|---|---|---|
| `tmf.party` | topic | party commands/queries (`services/party-management/internal/transport/rabbitmq/handlers.go:22`); BFF; customer-management (cancel/finalize deletion `handlers.go:583`) |
| `tmf.customer` | topic | customer commands/queries (`services/customer-management/internal/transport/rabbitmq/constants.go:4`); BFF; party-management customer check (`internal/infrastructure/rabbitmq/customer_checker.go:13`) |
| `tmf.events` | topic | party and customer domain events (`constants.go:5`; `party-management/.../outbox_worker.go:64`) |
| `tmf.dlx` | fanout (party) | dead-letter exchange (party `listener.go:52`; customer `constants.go:6`) |
| `customer.events` | topic | customer RPC `query.customer.get` for pricing (customer-management `cmd/server/main.go:48`; qualification `cmd/server/main.go` customer pricing RPC client) |
| `catalog_events` | topic | all catalog commands, queries, RPC, events (`product-catalog-management/cmd/main.go`); cart catalog sync; BFF event hub; qualification catalog RPC |
| `ex.domain.market` | topic | qualification commands/events/RPC and GIS/inventory queries (`qualification/cmd/server/main.go`, mocks) |
| `ex.domain.commerce` | topic | cart commands/events/RPC (`shopping-cart/cmd/server/main.go`); POCV cart RPC (`pocv/internal/app/app.go:59`) |
| `ex.domain.order` | topic | checkout command, saga commands/events, POCV RPC (`pocv/internal/app/app.go:33`), mock billing and inventory |

### 4.2 Routing keys per service (handled / produced)

| Service | Consumes (exchange: key) | Produces |
|---|---|---|
| customer-management | `tmf.customer`: `cmd.customer.{onboard,update,delete,interaction.log}`, `query.customer.{get,search}` (`listener.go:21-36`, `:66-77`); `customer.events`: `query.customer.get` (`rpc_handler.go:110`); `tmf.events`: `evt.party.{updated,deleted,deletion_initiated}` (`listener.go:91-95`) | `evt.customer.{created,updated,deleted}` via outbox (`handlers.go:264,363,439`); `cmd.party.{finalize_deletion,cancel_deletion}` (`handlers.go:588,593`) |
| party-management | `tmf.party`: `cmd.party.{create,update,patch,delete,finalize_deletion,cancel_deletion,purge}`, `query.party.{get,search}` (`listener.go:63-81`); `tmf.events`: `evt.customer.created` (`listener.go:144`, `:186`) | `evt.party.{created,updated,deleted,stateChange,deletion_initiated}` via outbox (`handlers.go:333-900`) |
| product-catalog | `catalog_events`: `cmd.catalog.{catalog,category,specification,offering}.{create,update,delete}` (12), `query.catalog.{catalog,category,specification,offering}.{list,get}` (8) (`handler/rabbitmq_handler.go:88-135`), `query.catalog.offering.#` incl. `by_category` (`catalog_rpc_handler.go:142`, `:157-161`) | `evt.catalog.{catalog,category,specification,offering}.{created,updated,deleted}` (12) via outbox (`publisher/outbox_publisher.go:59-104`) |
| qualification | `ex.domain.market`: `cmd.qual.eligibility.check` (`cmd/server/main.go:142`), `query.qual.session.get` (`rpc_handler.go:86`) | `evt.qual.checked` (`adapter/publisher/rabbitmq_publisher.go:22`); RPC out: `query.gis.geography.check`, `query.inventory.resource.capacity`, `query.catalog.offering.get`, `query.catalog.offering.by_category`, `query.customer.get` (`internal/adapter/rpc/*.go`) |
| shopping-cart | `ex.domain.commerce`: `cmd.cart.item.add`, `cmd.cart.item.remove` (`cmd/server/main.go:106,110`), `query.cart.session.get`, `query.cart.get` (`:132,136`); `catalog_events`: `evt.catalog.offering.#` (`:121`) | `evt.cart.session.updated` (`usecase/manage_items.go:80,172`) via outbox; `evt.cart.session.priced` only from the unused price-update use case (`update_price.go:65`); RPC out `query.qual.session.get` (`adapter/rpc/qualification_client.go:67`) |
| pocv | `ex.domain.order`: `#` dispatched on `cmd.order.checkout.submit`, `evt.inventory.resource.{reserved,failed}`, `evt.payment.transaction.{authorized,declined}`, `evt.order.management.created` (`adapter/handler/rabbitmq_handler.go:26-40`); `query.pocv.saga.get` on queue `q.pocv.rpc` (`rpc_handler.go:79`) | `cmd.inventory.resource.reserve`, `cmd.payment.transaction.authorize`, `cmd.order.management.create`, `cmd.inventory.resource.release` via outbox (`usecase/saga_lifecycle.go:56,103,143,170`); RPC out cart query (`adapter/rpc/cart_client.go`) |
| BFF | RPC client for all of the above; consumes `catalog_events` (`q.bff.events`, `cmd/server/main.go:72`); debug consumer over 5 exchanges (`internal/transport/rabbitmq/debug_consumer.go:44-52`) | commands to `ex.domain.market`, `ex.domain.commerce`, `ex.domain.order`, `tmf.party`, `tmf.customer`, `catalog_events` |
| mock-gis | `ex.domain.market`: `query.gis.geography.check`; answers "not in polygon" only when city is `Nowhere` (`cmd/mock-gis/main.go:87`) | reply |
| mock-inventory | `ex.domain.market`: `query.inventory.resource.capacity` (returns `free: 100`, `main.go:80`); `ex.domain.order`: `cmd.inventory.resource.reserve` always succeeds (`main.go:105-135`) | `evt.inventory.resource.reserved` |
| mock-billing | `ex.domain.order`: `cmd.payment.transaction.authorize` (`pocv/cmd/mock-billing/main.go:68`); declines when `amount > 1000` (`:56-58`) | `evt.payment.transaction.{authorized,declined}` |

Defined but with no consumer anywhere: `cmd.cart.price.update` (`pkg/rabbitmq/topics.go:10`), `cmd.customer.patch`
(bound but has no handler, see 5.1), `evt.cart.updated` (emitted only by a dead repository path, see 5.5).
Emitted with no consumer in the repo: `cmd.order.management.create`, `cmd.inventory.resource.release`
(no one consumes release, `mock-inventory` binds only reserve), `evt.customer.*` other than `created`,
`evt.cart.session.updated`, `evt.qual.checked` (only the e2e tests and the BFF debug stream listen).

### 4.3 Declaration behaviour (compose vs production)

| Component | Declares topology? | Evidence |
|---|---|---|
| `pkg/rabbitmq` consumers | yes, unless `RABBITMQ_PASSIVE_DECLARE=true` | `consumer.go:80-95` |
| party-management listener | yes only if `RABBITMQ_AUTO_DECLARE=true` (default false), else passive | `internal/config/config.go:23`, `listener.go:23-37,94` |
| customer-management listener | never; always `QueueDeclarePassive` | `listener.go:51,61,87` |
| BFF debug consumer | declares an exclusive auto-delete queue | `debug_consumer.go:61` |
| compose | sets `RABBITMQ_AUTO_DECLARE=true` on 9 services (`docker-compose.yml:72,91,109,125,141,157,179,195,209`) | but see below |

`RABBITMQ_AUTO_DECLARE` is read in exactly one place (`grep -rn AUTO_DECLARE --include=*.go`:
`services/party-management/internal/config/config.go:23`). On a fresh compose broker
customer-management therefore fails at `listener.Start` ("failed to declare DLQ") unless something else already created
`customer.dlq`, `customer.commands` and `customer.events`. This matches the smoke-environment problem reported for
the parallel task (RabbitMQ topology not provisioned at startup; evidence archive
`_artifacts/go-format-lint-baseline-pr206/` in the worktree parent). I did not re-run compose.

### 4.4 Production topology vs code (tmf-gitops)

`tmf-gitops/clusters/dev/release/rabbitmq/<service>/{exchanges,queues,bindings}.yaml` define the topology
via the RabbitMQ Messaging Topology Operator; every app runs with `RABBITMQ_PASSIVE_DECLARE=true`
(`tmf-gitops/clusters/dev/release/apps/tmf-platform.yaml`, 8 occurrences). Cross-check of binding keys against code:

- Matches: qualification (`cmd.qual.eligibility.check`, `query.qual.session.get`), cart (`cmd.cart.item.add/remove`,
  `evt.catalog.offering.#`, `query.cart.session.get`, `query.cart.get`), pocv (`#`, `query.pocv.saga.get`),
  catalog, party, BFF (`evt.#` on `catalog_events`).
- **F5 gap:** BFF sends `query.customer.get` to `tmf.customer` (`services/demo-ui/bff/internal/transport/http/customer_handlers.go:16,20,131`).
  `tmf-gitops/clusters/dev/release/rabbitmq/customer-management/bindings.yaml` binds only
  `cmd.customer.{onboard,update,patch,delete,interaction.log}` and `query.customer.search` from `tmf.customer`
  to `customer.commands`; `query.customer.get` is bound only from `customer.events` to `customer_rpc_queue` (`bindings.yaml:153-164`).
  Conclusion by static comparison: `GET /api/customers/{id}` and the customer lookups used by provisioning would
  have no queue in the dev cluster. Not observed on a cluster **[unverified]**.
- The topology audit `tmf-gitops/clusters/dev/release/rabbitmq/ANALYSIS.md` (dated 2026-06-04, Status IMPLEMENTED)
  is the earlier audit; it predates and does not mention F5.
- `scripts/rabbitmq-setup-prod.sh` creates 7 per-service users with `configure=""` (services cannot create
  exchanges/queues); compose uses `guest/guest` (`docker-compose.yml:9-10`).

---

## 5. Per-service sections

### 5.1 customer-management

- **Purpose:** TMF629 Customer Management on a Party; owns customers, accounts, credit profile, contact mediums,
  characteristics, privacy consents, payment methods, related parties, market segments, interactions.
- **Endpoints:** none over HTTP except `/health`, `/metrics` (`cmd/server/main.go:172-190`). Handled routing keys in 4.2.
  `GetHandler` maps six keys (`transport/rabbitmq/listener.go:21-36`). **Dead binding:** `cmd.customer.patch`
  is bound (`listener.go:69`) and in gitops, but `GetHandler` has no case for it, so a patch message hits
  "unknown routing key" and is nacked (`listener.go:165-170`). The BFF has no patch route to customers.
- **Domain/persistence:** GORM + golang-migrate; 10 migrations (`internal/infrastructure/postgres/migrations/000001-000010`),
  tables `customers`, `customer_accounts`, `credit_profiles`, `contact_mediums`, `customer_characteristics`,
  `tax_exemptions` (later removed, migration 8), `privacy_consents`, `related_parties`, `payment_methods`, `market_segments`,
  `customer_interactions`, `applied_billing_rates` (removed, migration 7), `outbox_events`, `audit.logged_actions`.
  Migrations path is relative (`cmd/server/main.go:215`) and the Dockerfile copies it to `./internal/...`
  (`Dockerfile:12`).
- **Outbox:** `outbox_events` polled every 500 ms (`outbox_worker.go:28`); events published to `tmf.events`.
- **Saga participation:** party deletion. Reacts to `evt.party.deletion_initiated` by checking and then
  sending `cmd.party.finalize_deletion` or `cmd.party.cancel_deletion` (`handlers.go:563-596`).
  Onboarding checks the party exists through an RPC to party-management (`infrastructure/rabbitmq/party_checker.go`);
  if the RPC client cannot be created, the check is silently disabled (`cmd/server/main.go:128-134`).
- **Pricing RPC:** `query.customer.get` on `customer.events` returns tier and segment from characteristics/market segments
  (`rpc_handler.go:30-105`); consumed by qualification.
- **Auth:** `AuthMiddleware` copies the `user` header into context; `JWTMiddleware` only requires a non-empty
  `Authorization` header and does not verify it (`middleware.go:57-84`, doc comment says "checks for a valid JWT").
  Applied to commands and to party events (`listener.go:136-139`, `:173-176`).
- **Config:** `POSTGRES_URL`, `RABBITMQ_URL`, `HTTP_PORT` (default 8081) (`cmd/server/main.go:79-84,189`).
  Dockerfile `EXPOSE 8080` (`Dockerfile:12`) does not match the default port; compose maps 8081.
- **Observability:** OpenTelemetry tracer/metrics init (`internal/infrastructure/telemetry/otel.go`); tracing middleware is
  commented out in the listener (`listener.go:137,174`).
- **Tests:** unit + testcontainers integration tests (`transport/rabbitmq/integration_test.go` 742 lines, postgres repo tests).
  Coverage 87.3% (section 9). **Docs:** `services/customer-management/docs/{ANALYSIS,ARCHITECTURE,PRODUCTION_GAP_ANALYSIS}.md`, `README.md`.
- **TODO:** none in code. **Chart:** `releases/charts/customer-management` (port 8081, has probes).

### 5.2 party-management

- **Purpose:** TMF632 Party (Individual and Organization): parties, individuals, organizations, contact mediums,
  identifications, related parties, characteristics, external references, tax exemptions, attachments.
- **Endpoints:** routing keys in 4.2; `/health`, `/metrics` HTTP (`cmd/server/main.go:126-139`).
  `handlers.go` is 1,229 lines, the largest non-test file in the repo.
- **Persistence:** 12 migrations (`internal/infrastructure/postgres/migrations/000001-000012`), tables `parties`, `individuals`,
  `organizations`, `party_contact_mediums`, `identifications`, `related_parties`, `party_characteristics`, `external_references`,
  `party_tax_exemptions`, `attachment_contents`, `party_attachments`, `outbox_events`, `audit.logged_actions`;
  unique email constraint (migration 12). Database `tmf_party_db` is created by `POSTGRES_DB` in compose, the other four DBs by `scripts/db-init.sql`.
- **Outbox:** `outbox_events` -> `tmf.events` (`outbox_worker.go:64`). `// TODO: Add SKIP LOCKED for concurrency` (`outbox_repo.go:25`).
- **Saga:** party deletion orchestration: `cmd.party.delete` publishes `evt.party.deletion_initiated`, awaits
  `cmd.party.finalize_deletion` / `cancel_deletion` from customer-management; `cmd.party.purge` hard-deletes (`handlers.go:735-900`).
  On `evt.customer.created` it handles `HandleCustomerCreated` (`listener.go:186`).
- **Auth:** same presence-only `JWTMiddleware` (`middleware.go:73-78`).
- **Config:** `RABBITMQ_URL`, `POSTGRES_URL`, `HTTP_PORT` (8080), `RABBITMQ_AUTO_DECLARE` (`internal/config/config.go`).
- **Tests:** the largest suite (about 10k lines incl. `coverage_*_test.go` files). Coverage 86.6%. **Docs:** `services/party-management/docs/`.

### 5.3 product-catalog-management

- **Purpose:** TMF620 Product Catalog: Catalog, Category, ProductSpecification, ProductOffering (with prices,
  attachments, lifecycle validation).
- **Endpoints:** 12 command keys, 8 query keys, plus RPC dispatcher `query.catalog.offering.#` (4.2). Three consumer queues on
  `catalog_events`: `catalog_commands`, `catalog_queries`, `catalog_rpc_queue` (`cmd/main.go:164-197`).
  The query queue binds `query.catalog.offering.{get,list}` and the RPC queue binds `query.catalog.offering.#`, so
  a `get`/`list` request is delivered to both queues; both handlers reply (`rabbitmq_handler.go:127`, `catalog_rpc_handler.go:142-161`).
  Duplicate replies are possible **[unverified at runtime]**; gitops binds `query.catalog.offering.#` to both as well.
- **Architecture:** cleanest hexagonal layout in the repo: `core/domain`, `core/ports`, one use-case package per entity,
  adapters for handler, repository, publisher, worker (`internal/`).
- **Persistence:** 5 migrations; tables `catalogs`, `categories`, `product_specifications`, `product_offerings`, `outbox_events`, `audit.logged_actions`
  (`internal/adapter/repository/migrations`). No seed data in code or migrations (grep for seed found none); the e2e tests seed rows directly.
- **Outbox:** worker with a comment about SKIP LOCKED but no implementation (`adapter/worker/outbox_worker.go:52`).
- **Auth:** none checked; the outbox copies `user`/`Authorization` from context into headers (`publisher/outbox_publisher.go:26-37`).
- **Tests:** unit tests per use case, handler tests with testcontainers. Coverage 90.5%.

### 5.4 qualification

- **Purpose:** serviceability check (Check Availability). Scatter-gather over GIS, Inventory and Catalog using
  `errgroup` (`internal/usecase/check_eligibility.go:72-115`); decision `qualified` iff inside polygon and ports > 0 (`core/domain/rules.go:4-12`).
  Persists a `qualification_sessions` row valid 24 h (`check_eligibility.go:99,168`) and publishes `evt.qual.checked` (stale after #251: the session and an outbox row are written in one transaction in `saveResult`, `check_eligibility.go:212-250`, and `internal/infrastructure/postgres/outbox_worker.go` relays the event; the Authorization header is deliberately not stored in the outbox).
  Error results are persisted as `StatusError` sessions as well (`:88-99`).
- **Pricing:** `CalculateGenericPrice` for anonymous users (catalog base price); `CalculatePrice` with customer tier discounts
  VIP 20%, Premium 10%, Standard 0% (`internal/usecase/pricing.go:27-83`). `TaxIncluded` always false, `// TODO: Add tax calculation` (`:67`).
- **Persistence:** `qualification_sessions` and `audit.logged_actions`; migration 4 makes `customer_id` nullable for anonymous sessions
  (`migrations/000004_customer_id_nullable.up.sql`). Raw `database/sql`, no GORM. Redis/Valkey cache for GIS results
  (`adapter/rpc/cached_gis_client.go`); the service continues without Redis if unavailable (`cmd/server/main.go:86`).
- **Config:** `POSTGRES_URL`, `RABBITMQ_URL`, `REDIS_ADDR`, `REDIS_USER`, `REDIS_PASSWORD` (`cmd/server/main.go:57-84`).
  Not honoured: `RABBITMQ_AUTO_DECLARE` (compose sets it). Helm chart accepts `redisAddr`; gitops pins `192.168.10.254:6379` (`tmf-gitops/.../tmf-platform.yaml`).
- **Mocks:** `cmd/mock-gis`, `cmd/mock-inventory` (in compose via `CMD_PATH` build arg, `docker-compose.yml:130-160`). No chart for the mocks.
- **Auth:** none.
- **Tests:** use case, RPC client and repo tests; coverage 86.7%.

### 5.5 shopping-cart

- **Purpose:** cart sessions with optimistic `version`, items priced from a qualification session, totals.
- **Flow:** `cmd.cart.item.add` -> `ManageItems.AddItem` -> fetch the qualification session over RPC and take the offering price
  (`manage_items.go:95-130`); fallback to the local `product_prices` table (`:133-145`); writes `evt.cart.session.updated` to the outbox.
  `cmd.cart.item.remove` recomputes the total (`:39-93`). RPC `query.cart.session.get` and `query.cart.get` both return the cart (`HandleGetCart`).
- **Persistence:** `carts`, `cart_items`, `outbox_events`, `product_prices`, `audit.logged_actions` (2 migrations,
  `internal/infrastructure/postgres/migrations`). GORM repo in `adapter/repository`.
- **F4, catalog price sync:** `HandleCatalogEvent` expects `{"id", "price": {"amount","currency"}}` (`adapter/handler/rabbitmq_handler.go:65-77`).
  The catalog publishes `{"productOffering": {... "productOfferingPrice": [{"price": {"value","unit"}}]}}`
  (`product-catalog-management/internal/core/domain/events.go:58-60`, `offering.go:24,41-47`, serialised at `publisher/outbox_publisher.go:21`).
  Static mismatch: the handler would call `SyncOffering("", 0, "")`. **[unverified at runtime]**; no test crosses the two services.
- **Dead code:** `AddItemUseCase` (`usecase/add_item.go`) and `CartRepository.AddItem` which emits `evt.cart.updated` (`adapter/repository/cart_repo.go:19-48`) have no caller outside tests;
  `HandleUpdatePrice` is marked "(Deprecated/Internal)" and not subscribed (`rabbitmq_handler.go:55`; `cmd.cart.price.update` has no consumer);
  `qualification_client.go:112` carries a `// Deprecated:` helper. The plan's separate Pricing service (`docs/plans/FINAL_IMPLEMENTATION_PLAN.md` Phase 3.2) was not built; pricing comes from the qualification session.
- **Auth:** none. **Tests:** handler, use-case, repository, RPC client tests; coverage 89.6%.

### 5.6 pocv (Process Order Capture and Validation saga orchestrator)

- **State machine** (`internal/core/domain/saga.go`): statuses PENDING, IN_PROGRESS, COMPLETED, FAILED, COMPENSATING; steps INIT, INVENTORY, PAYMENT, ORDER_CREATION.
  Transitions in `internal/usecase/saga_lifecycle.go`: StartSaga (fetch cart, outbox `cmd.inventory.resource.reserve`, `:29-72`), InventoryReserved ->
  PAYMENT with `cmd.payment.transaction.authorize` carrying `amount = cart.totalPriceAmount` (`:75-110`), InventoryFailed -> FAILED (`:112`),
  PaymentAuthorized -> ORDER_CREATION with `cmd.order.management.create` (`:125-150`), PaymentDeclined -> COMPENSATING with
  `cmd.inventory.resource.release` (`:152-177`), OrderCreated -> COMPLETED (`:179`).
  Notably, status stays COMPENSATING after the release command: nothing moves it to FAILED/COMPENSATED. **[static]**
- **Idempotency:** one saga per cart (`cart_id` unique, `domain/saga.go:29`; `StartSaga` returns early if one exists, `:31-36`).
- **Persistence:** tables `saga_instances` and `outbox_events` created by `db.AutoMigrate` (`internal/app/app.go:47`), not by golang-migrate.
  SQL files exist in `internal/infrastructure/postgres/migrations/` (`000001_init_schema.up.sql`, `000002_add_audit...`) but the Dockerfile does not copy them
  and no code runs them: they are dead. The audit schema is therefore not applied in this service **[static]**.
- **Outbox worker:** 200 ms poll (`adapter/worker/outbox_worker.go:30`), publishes to `ex.domain.order`.
- **Consumers:** queue `q.pocv.saga` bound to `#` on `ex.domain.order` (`app.go:77-84`), queue `q.pocv.rpc` for `query.pocv.saga.get`.
  Stale after #249: `pkg/rabbitmq` now retries transient handler errors with backoff before dead-lettering (F7), so POCV's "Retry" comments (`rabbitmq_handler.go:63`) are no longer misleading, though line numbers may have moved. Baseline text: handler errors are nacked without requeue by `pkg/rabbitmq`, although POCV comments say "Retry" (`rabbitmq_handler.go:55,114-117`).
- **Unused ports:** `ports.OrderRepository`, `EventPublisher`, `OrderUseCase` (`internal/core/ports/ports.go:9-24`) and `domain.Order*` events
  are defined and used nowhere outside tests (grep). Leftover from the earlier design.
- **Config:** `DATABASE_URL`, `RABBITMQ_URL` (`cmd/server/main.go`); exchange/queue names hard-coded in `DefaultConfig` (`app.go:30-36`).
- **Tests:** use case 448 lines, handlers, outbox, repo integration tests; coverage 81.0% (lowest of the services).

### 5.7 demo-ui BFF

- **Purpose:** HTTP/JSON facade for the SPA; translates to RabbitMQ RPC/commands (`internal/transport/rabbitmq/client.go`), validates Auth0 JWTs, serves WebSockets.
- **HTTP routes** (Go 1.22 mux patterns, `internal/transport/http/*_handlers.go`):
  - Catalog (`catalog_handlers.go:60-85`): `/api/{catalogs,categories,specifications,offerings}` GET/POST and `/{id}` GET/PUT/DELETE.
  - Customers (`customer_handlers.go:52-57`): `/api/customers`, `/{id}`, `POST /{id}/interactions`.
  - Parties (`party_handlers.go:38-44`): `/api/parties`, `/{id}` GET/PUT/PATCH/DELETE, `DELETE /{id}/purge`.
  - Me (`me_handlers.go:55-56`): `GET /api/me/customer`, `POST /api/me/provision`.
  - Ordering (`order_handlers.go:53-63`): `POST /api/qualification/check`, `GET /api/qualification/session/{sessionId}`, `POST /api/cart/items`, `GET /api/cart/{cartId}`,
    `DELETE /api/cart/{cartId}/items/{itemId}`, `POST /api/orders/checkout`, `GET /api/orders/saga/{sagaId}`.
  - WebSockets: `/ws/debug` (JWT passed as `Sec-WebSocket-Protocol: access_token.<jwt>`, validated in `internal/transport/http/websocket.go:128-140`) and `/ws/events` (`cmd/server/main.go:93`).
- **Auth** (`internal/auth/middleware.go`): Auth0 JWT validator (`NewAuth0Validator`, `:131`), `EnsureValidToken` for every `/api` route, `OptionalToken` for the two public qualification routes
  (`IsPublicRoute`, `:88-101`). Paths outside `/api` skip auth (`cmd/server/main.go:127-129`). Email comes from the namespaced claim
  `https://tmf.rohekood.com/email` (`config.go:21`, `middleware.go:47`). There is no role, scope or ownership check anywhere in the BFF (grep for role/permission/scope found nothing in non-test code).
- **Provisioning** (`me_handlers.go:122-195`): requires a verified email, idempotent find-or-create Party then Customer, re-resolves on unique-email conflict.
- **Qualification** (`order_handlers.go:68-165`): generates `sessionId`, publishes the command and polls `query.qual.session.get` every 300 ms (`qualPollInterval`) until the session exists or 30 s elapse.
- **Debug:** `DebugConsumer` binds a temporary queue to 5 exchanges and streams every message to authenticated `/ws/debug` clients. It includes request/response bodies, i.e. PII, and the SPA sidebar links to `/debug` (`src/components/layout/Sidebar.tsx:127`); the link is shown to any authenticated user, with no role condition (`Sidebar.tsx:123-131`, `isAuthenticated &&` only; **verified**).
- **Open items:** `// TODO: Extract proper CorrelationID or UserID from Token` (`cmd/server/main.go:101`); `/ws/events` accepts any `id` query parameter and any origin (`:25-27`).
- **Config:** `RABBITMQ_URL`, `AUTH0_DOMAIN`, `AUTH0_AUDIENCE`, `EMAIL_CLAIM_KEY`, `PORT` (`internal/config/config.go`).
- **Tests:** about 20 test files; coverage 87.6%; `me_handlers.go` Provision 67%, `main` 66%.

### 5.8 demo-ui SPA (`services/demo-ui/ui`)

- **Stack:** React 19, Vite 8, TypeScript 6, react-router 7, TanStack Query/Table/Virtual, Auth0 React, Radix UI, axios, Storybook 11 (the build was broken at the baseline by mixed 10.x/11.x packages from Dependabot PR #114, `UI_ANALYSIS.md` F2; repaired by #215), Vitest 4
  (`services/demo-ui/ui/package.json`). Yarn 4.0.2 (`packageManager`); both `yarn.lock` and `package-lock.json` are checked in (`ls`).
- **Routes** (`src/router.tsx`): public `/order/qualify` only; `RequireAuth` then `ProvisioningGate` for `/parties*`, `/customers*`, `/catalog/{catalogs,categories,specifications,offerings}*`, `/order/{cart,checkout,status/:sagaId,confirmation/:orderId}`, `/debug`;
  `/complete-profile` is authenticated but outside the provisioning gate. All pages are lazy loaded.
- **Features:** `src/features/{auth,catalog,customers,debug,ordering,parties,provisioning}`, a `design-system`, 109 test files (`find src -name '*.test.*'`) and 10 stories.
- **Runtime config:** `window.__APP_CONFIG__` generated at container start by `docker-entrypoint.d/40-generate-config.sh` (Auth0 domain/client/audience, API URL), fallback to `VITE_*` (`src/config/runtime.ts`).
- **Serving:** nginx proxies `/api/` to `${BFF_HOST}:8080` only (`nginx.conf`); `/ws` is not proxied. The debug WebSocket URL is built from `API_BASE_URL`/`API_URL` host (`src/features/debug/useDebugWebSocket.ts:23-29`, `getWebSocketUrl`), so in compose it needs `API_URL` to point directly at the BFF port (8080 is published). In the cluster the ingress routes `/ws` to the BFF (`tmf-gitops/clusters/dev/release/apps/tmf-platform-ingress.yaml:29-33`); the optional Emissary mapping only routes `/api/` and `/` (`releases/charts/tmf-platform/values.yaml`, `templates/emissary.yaml`).
- **Tests on main (my run):** 109 files, 629 tests passed; coverage 100% statements (1904/1904), branches (1537/1537), functions (769/769) and lines (1749/1749) over `src/**/*.{ts,tsx}` (section 9.3). Thresholds of 100 are enforced by `vitest.config.ts` itself.
- **Debug socket:** `useDebugWebSocket` retries with capped exponential backoff (1 s doubling to 30 s, `MAX_RECONNECT_ATTEMPTS = 6`, then status `offline` and a manual `reconnect()`); on unmount the effect cleanup clears the timers and detaches `ws.onclose` before closing, so no reconnect fires after unmount (`:125-140`; fixed in #209).

---

## 6. End-to-end flows mapped to code

### 6.1 Qualification (anonymous and authenticated) - works (static + e2e suite)

1. SPA `QualifyPage` -> `POST /api/qualification/check` (public route, optional JWT) (`auth/middleware.go:88-93`).
2. BFF creates `sessionId`, publishes `cmd.qual.eligibility.check` to `ex.domain.market` (`order_handlers.go:68-95`).
3. qualification `HandleCheckCommand` -> `CheckEligibility.Execute` (GIS RPC, inventory RPC, catalog RPC by category in parallel) -> evaluate -> price (generic when no customer, tier-based otherwise) -> save session -> publish `evt.qual.checked` (`check_eligibility.go`).
4. BFF polls `query.qual.session.get` until the session exists; returns `qualifiedOffers[]` with prices.
5. e2e coverage: `Test2_UnhappyPath_QualificationFailed`, `Test4-7` pricing by tier (`tests/e2e/e2e_test.go:352,413,475,537,599`).
   Mock behaviour: unqualified only when city is `Nowhere`.

### 6.2 Cart and pricing - works for add/remove/get

`POST /api/cart/items` -> `cmd.cart.item.add` (fire and forget, BFF returns after publish, `order_handlers.go:196-237`) -> cart prices the item from the qualification session -> outbox `evt.cart.session.updated`. `GET /api/cart/{id}` -> RPC `query.cart.get`. Catalog price sync is questionable (F4).

### 6.3 Login and provisioning - works (static + unit tests)

Auth0 login in SPA (`src/auth/client.tsx`) -> `RequireAuth` -> `ProvisioningGate` calls `GET /api/me/customer` (`src/features/provisioning/api.ts:23`);
status `needs_party`/`needs_customer`/`ready`; if not ready the SPA shows `/complete-profile`, which calls `POST /api/me/provision`.
BFF performs `query.party.search` by email, `cmd.party.create`, `query.customer.search` by party id, `cmd.customer.onboard` (`me_handlers.go:197-283`).
Plan: `docs/plans/08_login_customer_provisioning.md`. Dev-cluster routing of the customer lookup is subject to F5.

### 6.4 Order capture saga - partially implemented, does not complete (F1, F2)

Intended: `docs/design/04_order_capture_saga.md` (Inventory -> Payment -> Order, compensation on payment decline).
Implemented: `POST /api/orders/checkout` (`order_handlers.go:298-348`) publishes `cmd.order.checkout.submit` to `ex.domain.order` and returns 202 with a generated `sagaId`;
POCV starts a saga and walks INVENTORY -> PAYMENT -> ORDER_CREATION via mocks (`mock-inventory` reserves, `mock-billing` authorizes unless amount > 1000).

Gaps found by reading code:

- **F1 (identifier mismatch), stale after #245:** the BFF still adds `sagaId` (`order_handlers.go:342`), `SubmitOrderCommand` now carries `SagaID` (`pocv/internal/core/domain/models.go:40-42`, adopted in `saga_lifecycle.go`), and `GetSagaStatus` queries `{"sagaId": ...}` (`order_handlers.go:373`), matching the POCV RPC handler (`rpc_handler.go:32`). Baseline text: `payload["sagaId"] = sagaID` is added by the BFF (`order_handlers.go:319-320`) but `domain.SubmitOrderCommand` has only `cartId`, `customerId`, `items` (`pocv/internal/core/domain/models.go:39-43`);
  POCV generates a new UUID (`saga_lifecycle.go:45`). `GetSagaStatus` then queries `{"id": sagaId}` (`order_handlers.go:357`) while the POCV handler decodes `sagaId` (`pocv/.../rpc_handler.go:30-33`).
  The status page can therefore not resolve the saga that was started. The BFF unit tests use mocks and do not cross-check. **[static; not run]**
- **F2 (no order management):** no producer of `evt.order.management.created`; `HandleOrderCreated` is only reachable from tests.
  In compose and in the cluster `mock-billing` is not deployed (`docker-compose.yml` has no such service; `pocv/Dockerfile:8` builds only `./cmd/server/main.go`; no chart), so even PAYMENT is not reached. Only the e2e suite starts it via `go build` (`tests/e2e/e2e_test.go:123-135`).
- `cmd.inventory.resource.release` has no consumer; the saga ends COMPENSATING (5.6).
- Stale after #213: `Test3_UnhappyPath_PaymentDeclined` no longer fails (the offering price is seeded, `tests/e2e/e2e_test.go:259`). Baseline text: it fails on main (confirmed in my own run, section 9.2; the committed log `tests/e2e/test_output.log` is from 2026-02-07 and is stale: it shows Test1 and Test4-7 failing and Test3 passing).

### 6.5 Anonymous access - implemented as a route allowlist

`docs/plans/07_anonymous_access.md`. Code: `IsPublicRoute` allows only `POST /api/qualification/check` and `GET /api/qualification/session/{id}` (`auth/middleware.go:88-101`); SPA allows only `/order/qualify` without login (`router.tsx`). Anyone who knows or guesses a session id can read the session (no ownership check) **[static]**.

### 6.6 Party deletion saga (customer + party) - implemented

`cmd.party.delete` -> `evt.party.deletion_initiated` -> customer-management checks dependants -> `cmd.party.finalize_deletion` or `cancel_deletion` -> `evt.party.deleted` (`party handlers.go:735-800`, `customer handlers.go:563-596`). Not exposed in the plan docs I read; covered by integration tests in both services.

---

## 7. Deployment path

### 7.1 docker-compose (`docker-compose.yml`, 231 lines)

Services: rabbitmq 3.12-management, postgres 15 (host port 5433), valkey 8, the 7 apps, `mock-gis`, `mock-inventory`, demo-ui (port 80), bff (8080),
customer-management (8081), party-management (8082 -> 8080). `scripts/db-init.sql` creates `tmf_customer_db`, `tmf_catalog_db`, `tmf_cart_db`, `tmf_pocv_db`, `tmf_qualification_db`; `tmf_party_db` comes from `POSTGRES_DB`.
Gaps: no mock-billing (F2); `RABBITMQ_AUTO_DECLARE` mostly ignored (F3); demo-ui build args require `VITE_*` variables from the environment; the `bff` service reads `${AUTH0_DOMAIN}` while the demo-ui reads `${VITE_AUTH0_DOMAIN}` (two variable sets, `docker-compose.yml:36-47,62-64`).
Known environment issues on the remote Podman host (BuildKit, init-script bind mount, topology) are tracked by a parallel task and are not re-measured here.

### 7.2 Dockerfiles

Multi-stage Go builds into `gcr.io/distroless/static-debian12`, non-root (`services/*/Dockerfile`); UI is node:26-slim -> nginx:stable (`services/demo-ui/ui/Dockerfile:2,19`).
Go builder tag `golang:1.27.0` is newer than the workspace `go 1.26.2`.

### 7.3 Helm (`releases/charts/`)

9 charts: 8 service charts plus umbrella `tmf-platform` 0.3.3 with `file://` dependencies (`tmf-platform/Chart.yaml`). All 9 pass `helm lint` (run in this worktree, 0 failed).
Charts read secrets (`RABBITMQ_URL`, DB URLs) from Kubernetes Secrets and accept `env.extra`. Only customer-management, party-management and demo-ui have probes (`grep -c Probe`); bff, pocv, catalog, qualification, cart have none.
Optional Emissary `Host`/`Mapping` (disabled by default). No `HorizontalPodAutoscaler`, `NetworkPolicy` or `PodDisruptionBudget` templates.
`releases/README.md` lists `releases/flux/` which does not exist in the tree (F10); Flux manifests live in tmf-gitops.

### 7.4 tmf-gitops (read only, `061bcf9`)

- `clusters/dev/kustomization.yaml` lists image repositories/policies for the 8 images, `release/release.yaml` (GitRepository `tmf-ai-demo`, branch `main`, ssh), infra (ingress-nginx, MetalLB pool, RabbitMQ operator), apps (HelmRelease `tmf-platform`, ingress, TLS) and `release/rabbitmq/`.
- The HelmRelease deploys the umbrella chart from this repo's `main` (`tmf-platform.yaml`, `chart: ./releases/charts/tmf-platform`) with image tags managed by Flux image automation (`# {"$imagepolicy": ...}` markers), currently e.g. bff `demo-ui-v0.24.0-bff`, pocv `pocv-v0.5.3`.
  Because the chart is taken from this repo's `main`, a chart change on `main` is deployed without a gitops commit.
- Ingress routes `/api` and `/ws` to the BFF and `/` to the SPA for hosts `tmf.home.arpa` and `tmf.rohekood.com` (`tmf-platform-ingress.yaml`).
- Qualification's Redis address is a fixed LAN IP `192.168.10.254:6379`; the devcontainer has no cluster access so nothing was applied or rendered with `flux build` **[unverified: manifests not built]**.
- No gitops entry for mock-gis, mock-inventory or mock-billing: in the cluster qualification's GIS/inventory RPC and the saga's inventory/payment steps have no responder, unless provided outside both repositories **[unverified]**.
- `release/rabbitmq/ANALYSIS.md` documents an earlier audit (Status IMPLEMENTED).

### 7.5 CI (`.github/workflows/`)

`_service-ci-template.yml` plus 7 per-service workflows and a bespoke `demo-ui-ci.yml` (129 lines). Triggers: push to `main`, `feature/**`, `feat/**`, `fix/**` filtered by `services/<svc>/**` and `pkg/**` (`customer-management-ci.yml`), plus `workflow_dispatch`. Jobs: QEMU, Buildx, GHCR login, semantic-release-monorepo version computation, multi-arch image build/push (`linux/amd64,linux/arm64`). `grep` finds no `go test`, `golangci-lint`, `yarn lint`, `vitest` or `helm lint` in any workflow: **CI has no quality gate**; pull requests are not a trigger. `.github/dependabot.yml` covers actions and the gomod directories. `tests/e2e` and `pkg` have no workflow of their own (`pkg/**` changes rebuild every service image). Workflow edits need a token with the `workflow` scope and are a human-merge path per `.claude/harness.json`.

---

## 8. Observability, auth and security posture

- **Logging:** `log/slog` JSON in most services; POCV handlers and the BFF mix `log.Printf`; `pkg/rabbitmq` consumer logs `[DEBUG]` lines for every message and binding at Info level (`consumer.go:115,126`).
- **Tracing/metrics:** OpenTelemetry init exists in customer-management and party-management (`internal/infrastructure/telemetry/otel.go`), `/metrics` on both. TracingMiddleware is commented out in both listeners. No other service has tracing or metrics. No collector is deployed in compose or charts **[static]**. Correlation ids propagate over AMQP headers (`pkg/rabbitmq/context.go`).
- **Health:** `/health` on customer and party only; charts probe only those (7.3).
- **AuthN/Z:** see F6. Raw bearer tokens are forwarded to backends in an AMQP header and stored in outbox rows (`Authorization` header copied by `publisher/outbox_publisher.go:26-37` in catalog, and the customer/party outbox workers), i.e. credentials at rest in the database **[static]**.
- **Secrets:** compose uses `guest/guest` and `postgres/password`; production approach in `docs/PRODUCTION_SECRETS.md`, `scripts/rabbitmq-setup-prod.sh`, `scripts/valkey-setup-prod.sh`.
- **Reliability:** transactional outbox in customer, party, catalog, cart, pocv (qualification too since #251; the "none in qualification, event published directly after the DB write" claim in the baseline is stale). F7 (no DLX for `pkg` queues) is stale after #249; F8 (no SKIP LOCKED) still applies to party and catalog, not to qualification, whose worker uses `FOR UPDATE SKIP LOCKED` (`qualification/.../outbox_worker.go:45`).
- **CORS/WebSocket:** **verified** by reading both bodies: `CheckOrigin` is `return true` ("Allow all origins for demo") in the `/ws/events` upgrader (`bff/cmd/server/main.go:25-27`) and in the `/ws/debug` upgrader (`internal/transport/http/websocket.go:20-22`). `/ws/events` (`main.go:93`) is **verified unauthenticated**: the handler upgrades the connection directly; auth middleware only wraps paths starting with `/api`, and the handler takes the client id from the `id` query parameter (`:101-106`). `/ws/debug` validates a JWT in the sub-protocol header (`websocket.go:128-140`).

---

## 9. Tests, coverage and quality gates

### 9.1 Gates (`.claude/harness.json`)

Checks: gofmt, go vet, golangci-lint, go build over all modules, UI lint and build, `helm lint`. Coverage: `scripts/coverage-gate.sh` demands 100% statements per Go module and for the UI, with a ratchet while the `coverage-100-*` tasks are open.
Recent merges that made lint green: #204 UI eslint, #205 Node 26 `localStorage` test setup, #206 Go gofmt/vet/golangci-lint plus the customer-management `Authorization` context key fix (as stated by the task context; commit titles in `git log`).

### 9.2 Measured Go coverage on main

`TESTCONTAINERS_HOST_OVERRIDE=host.containers.internal scripts/coverage-gate.sh go` in this worktree (no `-tags integration`), 2026-12-20:

| Module | Statements covered | Note |
|---|---|---|
| `pkg` | 45.1% | consumer, publisher and most of `rpc.go` have 0% in the non-integration run; the integration tests need `-tags integration` (not passed by the gate) |
| `services/customer-management` | 87.3% | `cmd` main/run, `runMigrations` 42.9%, listener `Start` 70.7% |
| `services/demo-ui/bff` | 87.6% | `main` 66.1%, `me_handlers.go` Provision 67.4%, `auth/middleware.go` Validate 0% |
| `services/party-management` | 86.6% | |
| `services/pocv` | 81.0% | lowest service |
| `services/product-catalog-management` | 90.5% | highest |
| `services/qualification` | 86.7% | |
| `services/shopping-cart` | 89.6% | |
| `tests/e2e` | n/a | `Test3_UnhappyPath_PaymentDeclined` failed in my run: `e2e_test.go:409: Timeout waiting for compensation` after 61 s; the other tests of the suite did not fail |

The coordinator's figures (pkg 44.8%, bff 87.7%) differ from my run by 0.1-0.3 points; the others are identical. Raw output was kept in the session scratchpad and is not committed.

Every module is below the 100% bar, so the Go gate fails on main.

The run was repeated on the branch rebased onto `45a2b9e`: every module figure and the Test3 failure reproduced identically (`TestE2ESuite/Test3_UnhappyPath_PaymentDeclined`, `e2e_test.go:409`, 61 s; the other e2e tests passed). The gate summary line lists every Go module plus `tests/e2e (tests)`.

### 9.3 UI

`yarn vitest --run --coverage` in `services/demo-ui/ui` (Node 26, 2026-12-20, on the rebased branch = `45a2b9e` content): 109 test files / 629 tests passed; statements 100% (1904/1904), branches 100% (1537/1537), functions 100% (769/769), lines 100% (1749/1749). `vitest.config.ts` has a `coverage` section (provider v8, `include: src/**/*.{ts,tsx}`, excluding tests, stories, `src/test/**` and `.d.ts`) with 100 thresholds for all four metrics, so the UI gate passes. Only the Go gate fails.

### 9.4 E2E

`tests/e2e` (testcontainers, builds each service from source, 7 ordered tests). Run twice as part of the Go gate (9.2; the second run after the rebase onto `45a2b9e`): both times only Test3 failed (`Timeout waiting for compensation`), so it is reproducible; the cause was not investigated. The committed `test_output.log` (2026-02-07) is a stale artefact in the repo.

---

## 10. TODO/FIXME, dead code and doc drift

`grep -rnE "TODO|FIXME|XXX|HACK|Deprecated"` over Go, TS, shell, YAML, SQL (excluding node_modules):

| Location | Note |
|---|---|
| `services/demo-ui/bff/cmd/server/main.go:101` | TODO: derive correlation/user id from token for `/ws/events` |
| `services/qualification/internal/usecase/pricing.go:67` | TODO: tax calculation (`TaxIncluded` always false, also `:38`) |
| `services/party-management/internal/infrastructure/postgres/outbox_repo.go:25` | TODO: SKIP LOCKED |
| `services/product-catalog-management/internal/adapter/worker/outbox_worker.go:52` | comment mentions SKIP LOCKED, no implementation |
| `services/shopping-cart/internal/adapter/handler/rabbitmq_handler.go:55` | `HandleUpdatePrice` deprecated, unsubscribed |
| `services/shopping-cart/internal/adapter/rpc/qualification_client.go:112` | `Deprecated:` helper |

Dead or unreachable code found by reading (no tool-based dead-code scan was run **[unverified: no `deadcode`/`staticcheck -U1000` run]**):

- customer-management: `cmd.customer.patch` binding without handler (5.1); tracing middleware disabled.
- shopping-cart: `AddItemUseCase`, `CartRepository.AddItem` + `evt.cart.updated`, `HandleUpdatePrice`/`UpdatePriceUseCase` wiring (`cmd/server/main.go:91` builds it, nothing calls it), topics `CmdCartPriceUpdate`, `EvtCartSessionPriced`.
- pocv: unused `OrderRepository`/`EventPublisher`/`OrderUseCase` ports and `Order*` domain events; SQL migrations never run; `HandleOrderCreated` unreachable in production.
- `tests/e2e/test_output.log` and `antigravity_context.md` (an AI-tool context dump at the repo root) are committed artefacts.
- `services/demo-ui/ui`: re-derived after #209. `src/App.tsx` and `src/App.css` no longer exist (`git ls-files | grep 'App\.'` is empty; `src/` has only `main.tsx` and `router.tsx` as entry files), so they are not dead code any more. With every `src/**/*.{ts,tsx}` file at 100% coverage no source file is unreferenced by tests, but this does not prove it is reachable from `main.tsx`; no `knip`/`ts-prune` run **[unverified]**. It has both `yarn.lock` and `package-lock.json`; `scripts/check-dead-classes.mjs` backs the `lint:classes` script (`package.json`), not part of `yarn lint`.

Doc drift:

- `releases/README.md` -> non-existent `releases/flux/`.
- `docs/plans/FINAL_IMPLEMENTATION_PLAN.md` ("Status: APPROVED") has all checkboxes unchecked although most is implemented; it names `evt.qual.eligibility.checked` (code: `evt.qual.checked`) and a `services/pricing` service (absent).
- `docs/design/04_order_capture_saga.md` shows an Order Management participant that does not exist.
- Each service has its own `docs/` (`ANALYSIS.md`, `ARCHITECTURE.md`); I read headings only, not every claim **[unverified]**.
- Customer-management `JWTMiddleware` doc comment claims validation it does not do (`middleware.go:71`).

---

## 11. Unverified items and how they were checked

Verified by running something:

- `helm lint` on all 9 charts (`releases/charts/*/`), re-run after the rebase: 9 x "1 chart(s) linted, 0 chart(s) failed".
- Go coverage per module and two e2e runs (identical results): `scripts/coverage-gate.sh go` (section 9.2).
- UI: `yarn install --immutable` and `yarn vitest --run --coverage`: 109 files / 629 tests pass, 100% on all four metrics.
- Repo-wide greps cited inline.
- Read in code or manifests on the rebased branch (round 2): both `CheckOrigin` bodies return true; `/ws/events` is unauthenticated; no `x-dead-letter-exchange` argument in `pkg/rabbitmq` (F7), and in `tmf-gitops@061bcf9` only the customer and party queues have it; `services/pocv/Dockerfile` cannot build `mock-billing` (F2).

Not verified (static reading only, or not done):

1. Compose stack behaviour, RabbitMQ topology at startup (F3), any browser flow; the smoke environment is being repaired by a parallel task.
2. F1, F2, F4, F5 are conclusions from code and manifests; none was reproduced on a running stack.
3. `golang:1.27.0` image availability; Flux rendering of tmf-gitops (`flux build` not run, no cluster credentials); the state of the live dev cluster.
4. Whether duplicate replies occur on `query.catalog.offering.get` (5.3).
5. Root cause of the e2e Test3 failure (observed twice, not investigated).
6. (Resolved) The sidebar `/debug` link is conditional only on `isAuthenticated`, not on a role (`Sidebar.tsx:123-131`); no role exists in the BFF, so the API side is open to any authenticated user.
7. Dead-code analysis was manual; no tool run.
8. Claims in per-service `docs/*.md` and `docs/design/*.md` were not individually checked against code, except where cited above.

---

## 12. Appendix: commands used

```
git log --oneline -5                       # baseline 45a2b9e
find services pkg tests -name '*.go' | xargs wc -l
grep -rn "AUTO_DECLARE\|PASSIVE_DECLARE" --include=*.go --include=*.yml .
grep -rnE "TODO|FIXME|XXX|HACK|Deprecated" ...
for c in releases/charts/*/; do helm lint "$c"; done
TESTCONTAINERS_HOST_OVERRIDE=host.containers.internal scripts/coverage-gate.sh go
cd services/demo-ui/ui && corepack yarn install --immutable && corepack yarn vitest --run --coverage
```
