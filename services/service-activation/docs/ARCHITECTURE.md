# Architecture: Service Activation and Test Service

## Overview
Service Activation and Configuration (TMF640) and Service Test (TMF653) are the tail of fulfilment in
the order-to-cash scope (`docs/ANALYSIS.md` s.2.4, s.4.2; owner answer D to Q1 on
`gap-025-order-to-cash-scope`): after the resources of a service order are allocated, each resource
facing service (RFS) is **configured on the network** and **tested**; only a passing test means the
service works.

This is the **first slice**: one command per RFS item, a **mock NMS** (or the real adapter of section 10) behind a port, the post-activation
test, the result published through the transactional outbox, and a read-only API. It is **wired into
fulfilment** (section 6): Service Ordering sends the command after resource allocation and completes the
service order only on a passing result. Hexagonal layout like the other Postgres services (`internal/core`,
`internal/usecase`, `internal/adapter`), PostgreSQL via GORM, embedded golang-migrate migrations.

```
ex.domain.service  cmd.service.activation.create -> q.service.activation -> store (requested)
                   -> NMS.Apply (outside any transaction) -> service test -> [failed test: NMS.Rollback]
                   -> result + outbox row (one tx, under the activation's row lock)
                   (dead letters: q.service.activation.dlx -> q.service.activation.dlq)
ex.domain.service  cmd.service.deactivation.create -> q.service.activation -> store a deactivation (requested)
                   -> NMS.Rollback of the original activation's configuration -> result + outbox row (s.9)
outbox relay       -> ex.domain.service   evt.service.activation.completed | evt.service.activation.failed
                   -> ex.domain.service   evt.service.deactivation.completed | evt.service.deactivation.failed
REST (read only)   GET monitor, GET serviceTest
```

## 1. The command (`cmd.service.activation.create`)
Published on `ex.domain.service` (the exchange of the service order's commands and events) and consumed
from `q.service.activation` (dead-letter exchange `q.service.activation.dlx`, queue `q.service.activation.dlq`;
`scripts/rabbitmq/definitions.json`, pinned by `cmd/server/topology_test.go`). Body and rules:
`docs/interfaces/service-activation.json`.

* **Idempotent on `externalId`** (`<service order id>:<item id>`, the same key shape as the resource orders): one
  activation per key (unique column). A redelivery after the result returns the stored activation, asks
  the network nothing and announces nothing.
* **Invalid is dead-lettered, transient is retried.** A body that is not JSON or fails
  `ActivationRequest.Validate` (a missing id, an id over 128 characters, over 50 characteristics) is
  `rabbitmq.Permanent` and goes to the dead-letter queue. Anything else, the network not answering or a
  database failure included, is returned and the consumer redelivers with its backoff.
* One command per **RFS item**. Which items need activation is the sender's decision (the first slice
  accepts any specification id; the mock configures all of them).

## 2. Flow and the post-activation test (`usecase.Service.Activate`)
1. Store the activation `requested` (transaction 1).
2. `Network.Apply` with no transaction open (a real NMS call can be slow, and a held transaction would
   pin a connection and a row lock for it). The network answers a reference to the configuration, or
   refuses with an error wrapping `domain.ErrRejected`: that is a **result** (the activation `failed`,
   reason `activation rejected by the network: <detail>`, nothing applied, no test). Any other error
   means the network could not be asked: the command is retried and the activation stays `requested`.
3. `ServiceTester.Test` on the configuration. A test that ran and failed is a result: the configuration
   is taken back (`Network.Rollback`, best effort: when it fails the error is logged and the result says
   `rolledBack: false`, so an operator finds the configuration that stays) and the activation `failed`
   (`post-activation test failed: <detail>`). A test that could not run is retried and does **not** roll
   back (the outcome is unknown).
4. Record the result and the outbox row in **one transaction under the activation's row lock**
   (`FOR UPDATE`, re-checked). Two replicas that handled the same command (a redelivery while the first
   delivery runs) both configure and test (the network calls are idempotent on the external id) but
   exactly one records and announces; the other finds the result recorded and returns it. A replica that was
  overtaken and had applied a configuration the recorded result does not keep (the winner failed the test and
  rolled it back while this one was still applying and re-created it, same reference) **rolls it back again**: the
  rollback-versus-second-apply race. It relies on `Rollback` being idempotent (`ports.Network`).
   `internal/adapter/publisher/race_test.go` holds the first replica after its test, lets the second
   finish, and asserts one event and one activation.

**Why not one transaction around all of it:** the network call is outside any database transaction, so
the requested row is committed first; the cost is that a crash between steps leaves a `requested`
activation, and the redelivered command finishes it.

## 3. The network port and the mock (`internal/adapter/nms`)
`ports.Network` (`Apply`, `Rollback`) and `ports.ServiceTester` (`Test`) are the secondary ports. The
only adapter is `nms.Mock`: **deterministic and configurable, and the service logs that it is a mock at
startup.** It applies every configuration (reference `mock-nms:<externalId>`, derived from the id so a
retry gets the same one) and passes every test, except those it is told to fail:
`SERVICE_ACTIVATION_MOCK_FAIL_APPLY` (refuse the configuration) and `SERVICE_ACTIVATION_MOCK_FAIL_TEST`
(fail the test) are comma-separated patterns; a command matches when its `externalId` or its
specification id contains one. Empty (the default) fails nothing. That is how tests and the smoke run
produce a failure on demand without a code path that exists only for tests.

The mock stays the default (and what the tests use), but with `APP_ENV=production` or `prod` the service refuses to start on it unless `SERVICE_ACTIVATION_ALLOW_MOCK_NMS=true` (then it logs a warning), and refuses the `SERVICE_ACTIVATION_MOCK_FAIL_*` hooks outright: a production deployment must not report activations as done while nothing was configured. `SERVICE_ACTIVATION_NMS_URL` selects the real adapter
(section 10).

## 4. The result event
`evt.service.activation.completed` (configured and the test passed) or `evt.service.activation.failed`
(refused, or the test failed), one per activation, written to `outbox_events` in the transaction that
records the result and relayed to `ex.domain.service` (same relay and pruner as `services/service-ordering`,
`SERVICE_ACTIVATION_OUTBOX_RETENTION`, default 168h, for published rows). Body
`{serviceActivation: {id, externalId, serviceOrderId, itemId, sagaId, state, reason, configurationRef,
rolledBack, serviceTest: {result, detail}, startDate, completionDate}}`: opaque ids and the outcome, **no
characteristics**. Contract: `docs/interfaces/service-activation.json`, pinned by
`internal/adapter/handler/handler_test.go`.

* **Two routing keys, like Resource Allocation's answers**, so a consumer binds the outcome it acts on.
* **Not published mandatory**: with no queue bound the broker drops the event; the activation and its test
  stay readable over REST. Service Ordering's queue `q.service.ordering.activation` is bound to both keys in
  `scripts/rabbitmq/definitions.json` (section 6).
* **Failures reach fallout through the service order**: this service does not open a ticket itself. Service
  Ordering turns the failed result into a failed service order (with the `reason`), and a failed service order
  opens an Assurance trouble ticket (`services/assurance`) and is recorded as fallout by Order Management.

## 5. REST API (`internal/adapter/handler`), read only
Authenticated (`gap-025-service-activation-api-auth`, `pkg/apiauth`, `docs/architecture/API_AUTH.md`): the
service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (checked before the database is opened).
Every path but the exact `GET /healthz`, `/readyz` and `/health` probes needs a bearer token, an unknown path
included (`401`). Operators only, no customer variant (an activation holds the network configuration
reference and the failure reason of a service order item and has no customer to match): the monitor needs
`serviceactivation:read:any`, the serviceTest `servicetest:read:any`. The scope is checked before the id or
query string is read (`403`, `WWW-Authenticate` names the scope). No service holds either scope: fulfilment
talks to this service over RabbitMQ, so no client credential is needed. Activations are created by the
command, never by REST (a `POST` would be a way to push configuration to a network): rejected for this slice.

| Path | |
| :--- | :--- |
| `GET /tmf-api/serviceActivationAndConfiguration/v4/monitor`, `.../monitor/{id}` | TMF640 monitor of each activation command: `state` `inProgress` (requested), `done`, `failed`; filters `serviceOrderId`, `state` (requested, completed, failed) |
| `GET /tmf-api/serviceTest/v1/serviceTest`, `.../serviceTest/{id}` | TMF653 service test of each activation (its id is the activation's): `planned` until the test ran, then `completed` (passed) or `terminatedWithError`, `testMeasure [{metricName: result, value, detail}]` |

`offset`, `limit` (1-500, default 100), `X-Total-Count`, `X-Result-Count`; an id that is not a canonical
UUID is a 404. The state vocabularies are the ones named above, a first-slice mapping documented here.
The API only reads, so there is no audit user to set; `X-User-ID` is ignored (a command is recorded as the
system user).

## 6. Wired into fulfilment (`gap-025-service-ordering-activation`)
`services/service-ordering` sends `cmd.service.activation.create` for each resource facing item when the last
resource order of a service order is allocated (mandatory publish on `ex.domain.service`, so it waits in
its outbox until `q.service.activation` is bound), keeps the order `inProgress`, and consumes the two results
from its own queue `q.service.ordering.activation` (bound on `ex.domain.service` to `evt.service.activation.completed`
and `.failed`, dead-letter chain `q.service.ordering.activation.dlx` -> `.dlq`). The order completes only when every
activation passed and fails with `service activation failed: <reason>` on the first failed one; the fulfilment
timeout and both cancel paths (REST and the product order cancel) cover an order waiting for results, and a result
that arrives after the order gave up on it is ignored (Service Ordering's ARCHITECTURE.md s.9, "Completion").
Two consequences for this service:
* **There is no cancel command**: an activation that is under way when its order is cancelled or times out still
  finishes and publishes its result; Service Ordering ignores it. A configuration that was applied and tested
  stays on the network until its product is terminated (section 9); Service Ordering logs that case at Warn.
* The command's `externalId` is the same `<service order id>:<item id>` as the item's resource order; its
  characteristics are the item's (names over 128 characters are left out by the sender, so the command is never
  dead-lettered for them).

## 9. Deactivation (`real-product-termination-order`)
When a product is terminated, Service Ordering takes each of its resource facing services down with `cmd.service.deactivation.create`
(`docs/interfaces/service-activation.json`; `services/service-ordering/docs/ARCHITECTURE.md`, Termination). The same queue
`q.service.activation` carries it (one more binding, pinned by `cmd/server/topology_test.go`); `HandleDeactivate` is the handler.
* **A separate aggregate.** A `Deactivation` and its table `deactivations` (migration `000004`, audited like the others), not a state of
  an activation: the activation's history stays what it was and a delete order's key (`<delete order id>:<item id>`) cannot collide with
  an activation's. Idempotent on `externalId`: a redelivery returns the stored result and announces nothing again.
* **Flow** (`usecase.Service.Deactivate`). Store the deactivation (`requested`); find the original activation by `activationExternalId`
  (`<original service order id>:<item id>`); take its `configurationRef` back with `Network.Rollback` (outside any transaction, the same
  port the post-activation test failure uses; the mock NMS implements it); record the result and the outbox row in one transaction under
  the deactivation's row lock. A network refusal (`ErrRejected`) is a **failed** result; any other error means the network could not be
  asked and is returned so the command is retried (the deactivation stays `requested`). An activation that does not exist or is not
  `completed` (nothing applied, or already rolled back) is a **failed** result too, so a service order never completes on a
  configuration that may still run.
* **Events.** `evt.service.deactivation.completed` or `.failed`, body `{serviceDeactivation: {id, externalId, serviceOrderId, itemId,
  sagaId?, activationExternalId, state, reason?, configurationRef?, startDate, completionDate}}`, on `ex.domain.service` through the outbox.
* **Mock NMS.** `SERVICE_ACTIVATION_MOCK_FAIL_ROLLBACK` is a comma-separated list of configuration-reference fragments whose rollback the mock
  refuses (a failed deactivation, for tests and smoke runs); empty by default.
* The take-back uses the same retry budget as an activation (section 10): a network that stays unreachable past it fails the
  deactivation (`network unavailable, gave up retrying: ...`) instead of leaving it requested.

## 10. The real NMS adapter, the retry budget and the resumer (`gap-025-service-activation-followups`)
* **`nms.HTTP`** (`internal/adapter/nms/http.go`) implements `Network` and `ServiceTester` over a REST API
  (wire protocol and status mapping: `docs/interfaces/external/nms.md` s.12). `SERVICE_ACTIVATION_NMS_URL` selects it,
  unset keeps the mock (the startup log says which). **Per-specification templates**: the JSON file at
  `SERVICE_ACTIVATION_NMS_TEMPLATES_FILE` maps a service specification id to the network's `profile` and renames
  characteristics to the network's parameter names (`{"RFS_GPON": {"profile": "gpon-residential", "parameters": {"vlan": "vlanId"}}}`).
  A specification without a template is refused (`ErrRejected`, no network call). Credential: `SERVICE_ACTIVATION_NMS_TOKEN`
  (bearer; a secret, delivered through gitops like every Secret, never logged).
* **Timeouts and attempts**: `SERVICE_ACTIVATION_NMS_APPLY_TIMEOUT` (10s), `_TEST_TIMEOUT` (10s), `_ROLLBACK_TIMEOUT` (8s) are
  per-call deadlines, retries included, and must add up to at most the 30s message timeout (startup fails otherwise);
  `SERVICE_ACTIVATION_NMS_ATTEMPTS` (3) tries per call on a connection error, 408, 429 or 5xx, with a doubling 200ms backoff
  inside the deadline. Every call is idempotent, so retrying inside it is safe.
* **Retry budget**: the consumer retries a command three times within seconds and then dead-letters it, which used to leave
  the activation `requested` for ever when the network stayed down. Now `SERVICE_ACTIVATION_RETRY_BUDGET` (default 6h) is how long
  a command is retried since it was stored: past it the activation **fails** (`network unavailable, gave up retrying: <cause>`,
  `evt.service.activation.failed`; a configuration applied before the test could not run is taken back, best effort) and a
  deactivation fails the same way. **The resumer** (`worker.RunResumer`, every `SERVICE_ACTIVATION_RESUME_INTERVAL`, 1m)
  handles the activations and deactivations still `requested` after `SERVICE_ACTIVATION_RESUME_AFTER` (2m) as a redelivery would
  (`Service.Resume`; a partial index, migration `000005`, keeps the scan small). Replicas may resume the same row: the row lock
  records one result. The budget applies to a network that cannot be asked; a database failure is retried by the consumer and
  the resumer without a limit.
* **Contract test**: `internal/adapter/nms/contract_test.go` runs `docs/interfaces/external/nms.md` s.10 against every adapter (the
  mock and `nms.HTTP` over an in-memory fake NMS): idempotent apply, refusal wraps `ErrRejected`, unreachable is transient within the
  deadline, a failed test is a result, rollback is idempotent, a cancelled context returns promptly. A vendor adapter adds itself there.
* **TMF653 serviceTest of an activation that failed before a test could run** (the network refused it, or stayed unreachable past the
  budget) is `cancelled` with an `endDateTime`, not `planned` for ever.
* **Not done** (decisions on the task): operator `POST`/modify of TMF640 stays rejected (an operator command is a way to push
  configuration to a network, and nothing asks for it); no pruning of old activation rows (they are the history of the network
  configuration and the audit trail; `outbox_events` is pruned); Assurance does not react to `evt.service.activation.failed`
  directly (it opens the ticket from the failed service order, section 4); chart wiring of the new settings and the `NMS` secret is a
  separate task (`gap-025-service-activation-chart-followups`).

## 7. Persistence and operations
* Table `activations` (audit trigger `audit.logged_actions`) and `outbox_events` (not audited); migrations
  are embedded and applied at startup.
* Configuration: `DB_URL`, `RABBITMQ_URL` (required), `HTTP_PORT` (8080), the `DB_*` pool settings of
  `pkg/dbpool`, `SERVICE_ACTIVATION_OUTBOX_RETENTION`, `SERVICE_ACTIVATION_MOCK_FAIL_APPLY`,
  `SERVICE_ACTIVATION_MOCK_FAIL_TEST`, and the settings of section 10.
* Probes on the HTTP port: `/healthz` (liveness), `/readyz` and `/health` (database, broker connection,
  consumer). Shutdown on SIGTERM stops the consumer's reconnection supervisor, the HTTP server and waits for the
  relay and pruner before the pool and publisher close.
* Compose: port 8102 (`SERVICE_ACTIVATION_PORT`), database `tmf_service_activation_db` from
  `scripts/db-init.sql` (only on a fresh volume: `docker compose down -v`, or create it by hand).
* **Deployment.** `releases/charts/service-activation` (off by default in the `tmf-platform` umbrella, which refuses to
  render it enabled without `env.authIssuerUrl` and `authAudience`). The gitops items (the fanout exchange
  `q.service.activation.dlx`, the queue `q.service.activation` with `x-dead-letter-exchange`, the queue
  `q.service.activation.dlq`, the bindings from `ex.domain.service` for `cmd.service.activation.create` and
  `cmd.service.deactivation.create` and from the dlx to the dlq, the database `tmf_service_activation_db` with its
  role and the `SERVICE_ACTIVATION_DB_URL` secret key) are tracked in `raise-gitops-service-activation-chart-items`
  (tmf-gitops work is on hold). The mock NMS is refused with `APP_ENV=production`/`prod` unless `SERVICE_ACTIVATION_ALLOW_MOCK_NMS=true` (the chart's `env.mockNms.allow`), and its `SERVICE_ACTIVATION_MOCK_FAIL_*` hooks are refused there always, as resource-allocation does for its stand-in inventory.

## 8. Tests
`internal/core/domain` (validation limits, outcomes, truncation), `internal/usecase` (pass, refusal, failed
test and rollback, a failed rollback, redelivery, retry after an unanswered network, a replica that finishes
second, every storage failure), `internal/adapter/nms` (the mock's patterns, the HTTP adapter against stub servers, and the contract test both pass), `internal/adapter/repository`
and `internal/adapter/publisher` (against PostgreSQL: idempotent create, audit user, locking, the events'
bodies and identity-only headers, and the deterministic two-replica race), `internal/adapter/worker`
(the relay), `internal/adapter/handler` (command handler, REST, contract against the interface doc),
`cmd/server` (`TestRun_EndToEnd` through a real broker: pass, refusal, failed test, duplicate, dead letters;
startup failures; probes and shutdown; consumer rebuilt after a connection loss; the topology against
`definitions.json`).
