# Architecture: Service Ordering Service

## Overview
Service Ordering Management (TMF641) is the service-domain step of the order-to-cash scope
(`docs/ANALYSIS.md` s.2.4 and s.5, `docs/ANALYSIS_BROADBAND.md` s.5.2; owner answer D to Q1 on
`gap-025-order-to-cash-scope`). Order Decomposition turns an accepted product order into a TMF641
service order and commands it; this service **owns** that service order from then on: it stores it,
keeps its state machine, and announces every state. The fulfilment components (resource allocation,
service activation and test) plug in later and drive the state (`gap-025-resource-allocation-saga`,
`gap-025-service-activation-and-test`).

This is the **first slice**: the ServiceOrder and its state machine over REST and over the
decomposition's command, with the state changes as events. Hexagonal layout like the other Postgres
services (`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM,
golang-migrate migrations, the transactional outbox for publishing, a RabbitMQ consumer for the
command.

```
ex.domain.service  cmd.service.order.create -> q.service.ordering -> store (acknowledged) + outbox row (one tx)
                   (dead letters: q.service.ordering.dlx -> q.service.ordering.dlq)
REST               POST serviceOrder (the same use case), PATCH serviceOrder/{id} (state), POST cancelServiceOrder
outbox relay       -> ex.domain.service  evt.service.order.state.changed
```

## 1. How the decomposition output reaches this service (decision)
By the **command Order Decomposition already publishes**: `cmd.service.order.create` on
`ex.domain.service` (`docs/interfaces/order-decomposition.json`). This service binds its own queue
`q.service.ordering` (dead-letter exchange `q.service.ordering.dlx`, queue `q.service.ordering.dlq`)
to that key in `scripts/rabbitmq/definitions.json` and consumes it. Nothing changes in the
decomposition: its relay publishes the command *mandatory*, so a row that was held PENDING because
no queue was bound is delivered, at the latest 10 seconds later, once this service's queue exists
(and the `UPDATE outbox_events ... status = 'PENDING'` replay in its ARCHITECTURE.md s.1 covers
commands marked PUBLISHED before that).

* **The body is the ServiceOrder itself** (`externalId`, `orderId`, `sagaId`, `customerId`,
  `serviceOrderItem[]`), so `POST /serviceOrder` and the command carry the same document and go
  through the same use case (`CreateOrder`).
* **Idempotent on `externalId`** (the product order id): one service order per external id (unique
  key), so the relay's at-least-once publishing, a replay or a duplicate stores and announces
  nothing again, and the stored order keeps whatever state it has reached (the answer to a repeated
  request is the stored order, REST 200).
* **Invalid is dead-lettered, transient is retried.** A command that can never be processed (not
  JSON, `Validate` fails: no externalId, no or too many items, duplicate item ids, an action other
  than `add`, a relationship to an item that is not in the order, over-long text) is
  `rabbitmq.Permanent` and goes to `q.service.ordering.dlq`; a database failure is returned and
  retried with the consumer's backoff.
* Rejected: a second command carrying only ids (the receiver would call the decomposition back: an
  HTTP dependency and an API the decomposition does not have); an event (`evt.service.order.created`)
  published by the decomposition (the decomposition would then own the ServiceOrder, and TMF641
  gives SOM that role); consuming `evt.order.management.completed` and decomposing here (duplicates
  the decomposition).

## 2. Model (`internal/core/domain`)
* **Order** (`service_orders`): `externalId`, the product `orderId`, `sagaId`, `customerId` (opaque
  ids, may be empty), `state`, `reason` (why it failed), `cancellationReason`, the dates
  (`orderDate`, `startDate`, `completionDate`, `cancellationDate`).
* **Item** (`service_order_items`): `id` as numbered by the decomposition (`<product order item
  id>.<n>`), `action` (`add`), `productOrderItemId`, `offeringId`, the service specification (id and
  `@referredType`, customer or resource facing), `serviceCharacteristic[]` (name, value: the s.5.2
  matrix) and `orderItemRelationship[]` (`reliesOn` another item of the order), stored as jsonb.
  The item state **follows the order's**: the first slice has no fulfilment component reporting per
  item.
* Validation (`OrderRequest.Validate`): `externalId` 1-128 characters; 1-50 items; item ids unique,
  at most 128 characters; at most 50 characteristics and relationships per item; every relationship
  `reliesOn` and naming another item of the order.

## 3. State machine
```
acknowledged --> inProgress --> completed
     |               |
     |               +--------> failed
     +--> failed
     +--> cancelled
```
(`domain.CanTransition`, `Order.Transition`.) `completed`, `failed` and `cancelled` are final.

* **acknowledged** when stored. **inProgress** when fulfilment starts. **completed** / **failed**
  when it ends (a failed order needs a reason, at most 256 characters). `acknowledged -> failed`
  lets the service refuse an order it can not start (no capacity found before starting).
* **Cancel is cheap and is in, before the start only** (`acknowledged -> cancelled`). Once an order
  is `inProgress` it holds work in the resource and activation domains; undoing it is their
  compensation (`cmd.resource.order.cancel`, deactivation), which belongs to the saga and
  activation tasks, not to a state flip here. Over REST a cancel of an in-progress order is a 409.
* **Idempotent**: a request for the state the order is in changes nothing and records no event
  (REST 200), so a redelivered "start" or "complete" from a fulfilment component is harmless.
  A move the machine does not allow is `ErrInvalidTransition` (409).
* **Concurrency**: `Transition` reads the order `FOR UPDATE` in the transaction that saves the new
  state and the outbox row, so two requests take turns and the second sees the first's state.
* **Who drives the states.** In this slice the REST API only (`PATCH serviceOrder/{id}` with
  `{"state": ...}`, and the TMF641 `cancelServiceOrder`): operators and tests. The fulfilment
  components will call the same `Transition` use case from their own events (the resource order's
  `evt.resource.order.completed|failed`, activation's result); no command for it is invented before
  there is a sender (YAGNI, and the shape depends on what activation reports).
  Rejected: starting automatically on creation (it would claim fulfilment began with nothing doing
  it; `acknowledged` is the honest state until a component takes the order).

## 4. Events (`internal/adapter/publisher`, `adapter/worker`)
One event, **`evt.service.order.state.changed`**, on `ex.domain.service` through the transactional
outbox, written in the transaction of every state change (including the creation: `acknowledged`
with no `previousState`). The relay and pruner are the same as `services/appointment`'s, with
`SERVICE_ORDERING_OUTBOX_RETENTION` (default 168h) for published rows. Payload
`{serviceOrder: {id, externalId, orderId, sagaId, customerId, state, previousState, reason,
cancellationReason, orderDate, startDate, completionDate, cancellationDate, serviceOrderItem[{id,
action, state, productOrderItemId, service{serviceSpecification{id, @referredType}}}]}}`: opaque
ids and states, no characteristics. Contract: `docs/interfaces/service-ordering.json`, pinned by
`adapter/handler/contract_test.go`.

* **One event with the state in it, not one routing key per state.** Same shape as
  `evt.order.saga.status.changed`: a consumer that wants the end of fulfilment binds one key and
  filters on `state`, and a new state needs no new key, binding or gitops object. Rejected: per-state
  keys (`evt.service.order.completed`, ...) like resource allocation's (they suit a three-outcome
  order; here five states and a growing machine).
* Order Management consumes it from its own queue `q.order.management.fulfilment` (s.5); the publisher is not
  mandatory, so an unrouted event is dropped by the broker (as `evt.resource.order.completed`).

## 5. Reporting back to Order Management
Done by `gap-025-service-order-state-to-order-management`: Order Management consumes the event (`externalId` = the product
order id) from `q.order.management.fulfilment` and records the service order's state as the product order's **fulfilment**,
beside its own state. The product order's `completed` keeps its meaning (the checkout saga completed) and its timing: it is
what triggers the decomposition that creates this service order, so it cannot wait for it. A failed service order is
recorded as fallout (`gap-025-assurance-sla-and-fallout` handles it). Events are applied idempotently on `(serviceOrder.id,
state)` and in the state machine's order, so this service needs nothing more than publishing each state once, forward.
Design, rejected alternatives and the new notification `evt.order.management.fulfilment.changed`:
`services/order-management/docs/ARCHITECTURE.md` s.1.4.

## 6. REST API (`internal/adapter/handler`)
Unauthenticated until `gap-025-service-ordering-api-auth`, like the other first-slice services.

| Method and path | |
| :--- | :--- |
| `POST /tmf-api/serviceOrdering/v4/serviceOrder` | store: 201 new (acknowledged), 200 stored order of that `externalId`, 400 invalid |
| `GET .../serviceOrder`, `GET .../serviceOrder/{id}` | `?externalId=&orderId=&state=&offset=&limit=`; `X-Total-Count`; an `{id}` that is not a canonical lower-case UUID is a 404 before any lookup |
| `PATCH .../serviceOrder/{id}` | `{state, reason?, cancellationReason?}`: 200, 400 unknown target state or a failure without reason, 404, 409 forbidden move |
| `POST .../cancelServiceOrder` | 201 with the CancelServiceOrder task, state `done` (the cancel is applied synchronously; the task is not stored, so it has no href or GET route; the order's `cancelled` state is on `GET serviceOrder/{id}`); `serviceOrder.id` or the `externalId` extension; 404, 400, 409 once in progress |

Probes on the same port: `/healthz` (liveness), `/readyz` and `/health` (database, broker connection,
consumer). Request bodies are capped at 1 MiB, unknown fields ignored. `X-User-ID` is the acting
user the audit trigger records (the system user for a command).

## 7. Persistence and operations
* Tables: `service_orders`, `service_order_items`, `outbox_events`; the first two have the audit
  trigger (`audit.logged_actions`), the outbox does not. Migrations are embedded and applied at
  startup.
* Configuration: `DB_URL`, `RABBITMQ_URL` (required), `HTTP_PORT` (8080), the `DB_*` pool settings of
  `pkg/dbpool`, `SERVICE_ORDERING_OUTBOX_RETENTION`.
* Compose: port 8096 (`SERVICE_ORDERING_PORT`), database `tmf_service_ordering_db` from
  `scripts/db-init.sql` (only on a fresh volume: `docker compose down -v`, or create it by hand).
* **Deployment items not done (tmf-gitops work is on hold, nothing is raised there):** the Helm chart
  and umbrella entry (`gap-025-service-ordering-chart`), and the gitops mirror of the topology this
  service added to `scripts/rabbitmq/definitions.json`: the fanout exchange `q.service.ordering.dlx`,
  the queue `q.service.ordering` (`x-dead-letter-exchange: q.service.ordering.dlx`), the queue
  `q.service.ordering.dlq`, the bindings `ex.domain.service -> q.service.ordering` for
  `cmd.service.order.create` and `q.service.ordering.dlx -> q.service.ordering.dlq` (the exchange
  `ex.domain.service` exists already), the database `tmf_service_ordering_db` with its role and the
  secret key. They are recorded in that task. Until the cluster runs this service, the decomposition
  there keeps holding its commands (it is unroutable and retried every 10s).

## 8. Not in this slice
Per-item states and fulfilment reports, the TMF641 `modify` and `delete` actions, service order
notifications over the TMF hub, driving the state from
resource allocation and activation, authentication, a chart.
