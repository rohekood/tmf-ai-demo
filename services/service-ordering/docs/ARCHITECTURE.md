# Architecture: Service Ordering Service

## Overview
Service Ordering Management (TMF641) is the service-domain step of the order-to-cash scope
(`docs/ANALYSIS.md` s.2.4 and s.5, `docs/ANALYSIS_BROADBAND.md` s.5.2; owner answer D to Q1 on
`gap-025-order-to-cash-scope`). Order Decomposition turns an accepted product order into a TMF641
service order and commands it; this service **owns** that service order from then on: it stores it,
keeps its state machine, and announces every state. It also **requests the resources** of the order's
resource facing services from Resource Allocation and then has each of them **activated and tested** by
Service Activation (`gap-025-service-ordering-activation`); the order completes only when the post-activation
tests passed (section 9, "Completion").

This is the **first slice**: the ServiceOrder and its state machine over REST and over the
decomposition's command, with the state changes as events. Hexagonal layout like the other Postgres
services (`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM,
golang-migrate migrations, the transactional outbox for publishing, a RabbitMQ consumer for the
command.

```
ex.domain.service  cmd.service.order.create -> q.service.ordering -> store (acknowledged), start fulfilment: inProgress
                   + one resource request per RFS item + outbox rows (one tx)
                   (dead letters: q.service.ordering.dlx -> q.service.ordering.dlq)
ex.domain.resource evt.resource.order.completed | .failed -> q.service.ordering.resource -> apply the answer (one tx);
                   the last completed one queues cmd.service.activation.create per RFS item (stays inProgress)
ex.domain.service  evt.service.activation.completed | .failed -> q.service.ordering.activation -> apply the result (one tx):
                   all completed -> order completed; the first failed -> order failed with the reason
                   (dead letters: q.service.ordering.resource.dlx -> q.service.ordering.resource.dlq)
ex.domain.service  evt.service.deactivation.completed | .failed -> q.service.ordering.activation -> apply the take-down result
                   (a service order of delete items, see "Termination" below)
ex.domain.order    evt.order.management.cancelled -> q.service.ordering.cancel -> cancel the service order of that product order (one tx)
                   (dead letters: q.service.ordering.cancel.dlx -> q.service.ordering.cancel.dlq)
customer.events    evt.customer.deleted -> q.service-ordering.customer.erasure -> erase the customer's orders (one tx, section 10)
                   (dead letters: q.service-ordering.customer.erasure.dlx -> q.service-ordering.customer.erasure.dlq)
REST               POST serviceOrder (the same use case), PATCH serviceOrder/{id} (state), POST cancelServiceOrder
outbox relay       -> ex.domain.service   evt.service.order.state.changed
                   -> ex.domain.resource  cmd.resource.order.create | cmd.resource.order.cancel (mandatory)
                   -> ex.domain.service   cmd.service.activation.create (mandatory)
                   -> ex.domain.service   cmd.service.deactivation.create (mandatory, a delete order)
                   -> privacy.events      evt.privacy.customer.erased (the confirmation of an erase, section 10)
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
* **Cancel is in before the end** (`acknowledged -> cancelled`, `inProgress -> cancelled`). Cancelling
  an order in progress gives back what its resource orders hold: the state change queues
  `cmd.resource.order.cancel` for each of them in the same transaction (section 9). A `completed`,
  `failed` or `cancelled` order is final: a cancel of it is a 409. Undoing activation (deactivation)
  belongs to `gap-025-service-activation-followups`.
* **Idempotent**: a request for the state the order is in changes nothing and records no event
  (REST 200), so a redelivered "start" or "complete" from a fulfilment component is harmless.
  A move the machine does not allow is `ErrInvalidTransition` (409).
* **Concurrency**: `Transition` reads the order `FOR UPDATE` in the transaction that saves the new
  state and the outbox row, so two requests take turns and the second sees the first's state.
* **Who drives the states.** Creation starts fulfilment when the order has resource facing items
  that need resources (`acknowledged -> inProgress`, section 9); the answers of Resource Allocation
  end it (`completed` or `failed`); operators and tests use REST (`PATCH serviceOrder/{id}` with
  `{"state": ...}`, the TMF641 `cancelServiceOrder`). Activation's result will drive the last step
  later. An order with no item that needs a pool resource stays `acknowledged`: it starts when a
  component takes it, not before (starting it would claim fulfilment began with nothing doing it). With fulfilment on, its acknowledged
  event carries `nothingToFulfil: true` (`Order.NothingToFulfil`, set at creation for the announcement only, not stored), so Order Management
  does not make the product wait for a final state that will not come (`real-product-termination-without-fulfilment`). The order is
  deliberately **not** completed or cancelled for that: Service Inventory would create an active service for a `completed` order's items with
  nothing provisioned, and a cancel would say something nobody asked for.
* **PATCH is a state driver, not a general TMF641 update.** The state belongs to Service Ordering, so
  `PATCH serviceOrder/{id}` stays the operator and fulfilment-component way to move an order (gated by
  `serviceorder:update:any`, plus `serviceorder:cancel:any` for `cancelled`; a component that holds only
  the update scope cannot cancel) and is not removed once the components call `Transition` from their
  events: it remains the manual override. It accepts only `state`, `reason` and `cancellationReason`, and `state`
  is required. The TMF630 meta fields `@type`, `@baseType`, `@schemaLocation`, `href` and `id` are tolerated
  and ignored (an `id` must be the path id, else 400) so a standard client body is not refused; any other
  field in the body (for example `description` or `requestedStartDate`, also next to a
  `state`), a second JSON document after the body, and a body without `state` are each a 400 in the standard error body, never a silent drop (the
  create body, by contrast, tolerates unknown fields).
  The other TMF641 attributes are fixed when the order is created (they are not stored for later change).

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

* A second, rare event, **`evt.service.order.jeopardy.alert.created`**, announces a compensating deactivation that failed or
  was abandoned (s.9, "Compensating deactivations"); nothing is bound to it yet.
* **One event with the state in it, not one routing key per state.** Same shape as
  `evt.order.saga.status.changed`: a consumer that wants the end of fulfilment binds one key and
  filters on `state`, and a new state needs no new key, binding or gitops object. Rejected: per-state
  keys (`evt.service.order.completed`, ...) like resource allocation's (they suit a three-outcome
  order; here five states and a growing machine).
* Order Management consumes it from its own queue `q.order.management.fulfilment` (s.5) and Service Inventory
  from `q.service.inventory` (a `completed` order creates its services); the publisher is not
  mandatory, so an unrouted event is dropped by the broker (as `evt.resource.order.completed`).

## 5. Reporting back to Order Management
Done by `gap-025-service-order-state-to-order-management`: Order Management consumes the event (`orderId`, else `externalId` = the product
order id; a retry of a failed order has its own `externalId`, section 9 "Retry of a failed order") from `q.order.management.fulfilment` and records the service order's state as the product order's **fulfilment**,
beside its own state. The product order's `completed` keeps its meaning (the checkout saga completed) and its timing: it is
what triggers the decomposition that creates this service order, so it cannot wait for it. A failed service order is
recorded as fallout (`gap-025-assurance-sla-and-fallout` handles it). Events are applied idempotently on `(serviceOrder.id,
state)` and in the state machine's order, so this service needs nothing more than publishing each state once, forward.
Interaction with the saga of section 9: a new order with resource facing items is stored and started in one
transaction, so it writes two outbox rows (`acknowledged`, then `inProgress`, each `created_at` stamped by the
insert in that order; the relay publishes oldest first). Order Management does not depend on that order: it ranks
the states, so an `inProgress` that overtakes `acknowledged` is recorded and the `acknowledged` is then stale. It
accepts `cancelled` after `inProgress` (both are forward moves, `cancelled` final), and records `completed` as
"the service works": allocated, activated and tested (section 9, "Completion"). Design, rejected alternatives and the new notification `evt.order.management.fulfilment.changed`:
`services/order-management/docs/ARCHITECTURE.md` s.1.4.

## 6. REST API (`internal/adapter/handler`)
Bearer JWT through `pkg/apiauth` (`docs/architecture/API_AUTH.md`), secure by default (`gap-025-service-ordering-api-auth`):
* **The service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`** (and refuses a plain-http
  issuer with `APP_ENV=production` or in Kubernetes). The refusal comes before the database is opened.
  `handler.NewREST` takes the `Authenticator`, so a handler cannot be built without one.
* **Every path but the three probes needs a valid token**, including an unknown path and a wrong method
  (all `401` with `WWW-Authenticate: Bearer`, so the API is not mapped by its 404s). One mux serves both:
  `GET /healthz`, `/readyz` and `/health` are the only open entries.
* **Scopes**, all `:any` (a service order carries no ownership a customer could be matched on, so there is
  no customer variant): reads are operators only, the writes belong to the fulfilment service identity and
  operators.

| Route | Scope |
| --- | --- |
| `GET serviceOrder`, `GET serviceOrder/{id}` | `serviceorder:read:any` (operators) |
| `POST serviceOrder` | `serviceorder:create:any` |
| `PATCH serviceOrder/{id}` | `serviceorder:update:any`; a body `{"state":"cancelled"}` also needs `serviceorder:cancel:any` (checked once the body is read, before any change) |
| `POST cancelServiceOrder` | `serviceorder:cancel:any` |

  An idempotent `POST serviceOrder` for an `externalId` that has an order answers `200` with the stored order only
  to a holder of `serviceorder:read:any`; any other caller (the fulfilment identity holds create without read) gets
  `200` with `id`, `href`, `state` and `externalId` alone, so a repeat is not a way to read an order.
  A missing scope is `403` with `error="insufficient_scope"`, answered before the path id, the query or the
  body is looked at. The scopes are granted to the fulfilment client and the operators' role by an
  administrator (`gap-010-jwt-roles-scopes-authorization` defines the role model); a customer token holds none.
* **The audit user is the token's subject** (`sub`, or the client id of a calling service), never
  `X-User-ID`, which is ignored (and no longer logged). The command from the broker carries no HTTP token and
  keeps the system user.
* **No service calls the REST API**: fulfilment flows over RabbitMQ (the decomposition's command, Resource
  Allocation's answers, Service Activation's results, Order Management's cancel event), so no calling service
  needed a client-credentials token. Assurance's retry of a failed order does not call it either: it arrives
  as an event (section 9, "Retry of a failed order"). The first HTTP caller mints a token with
  `apiauth.ClientCredentials` and the scope it needs.

| Method and path | |
| :--- | :--- |
| `POST /tmf-api/serviceOrdering/v4/serviceOrder` | store: 201 new (acknowledged), 200 for an `externalId` that has an order (the stored order for `serviceorder:read:any`, else `id`, `href`, `state`, `externalId` only), 400 invalid |
| `GET .../serviceOrder`, `GET .../serviceOrder/{id}` | `?externalId=&orderId=&state=&offset=&limit=`; `X-Total-Count`; an `{id}` that is not a canonical lower-case UUID is a 404 before any lookup |
| `PATCH .../serviceOrder/{id}` | `{state, reason?, cancellationReason?}`: 200, 400 unknown target state or a failure without reason, 404, 409 forbidden move |
| `POST .../cancelServiceOrder` | 201 with the CancelServiceOrder task, state `done` (the cancel is applied synchronously; the task is not stored, so it has no href or GET route; the order's `cancelled` state is on `GET serviceOrder/{id}`); `serviceOrder.id` or the `externalId` extension; 404, 400, 409 once in progress |

Probes on the same port: `/healthz` (liveness), `/readyz` and `/health` (database, broker connection,
consumer), open without a token. Request bodies are capped at 1 MiB, unknown fields ignored. The token's
subject is the acting user the audit trigger records (the system user for a command).

## 7. Persistence and operations
* Tables: `service_orders`, `service_order_items`, `resource_requests`, `activation_requests`,
  `outbox_events`; the first four have the audit trigger (`audit.logged_actions`), the outbox does not. Migrations are embedded and applied at
  startup.
* Configuration: `DB_URL`, `RABBITMQ_URL`, `AUTH_ISSUER_URL`, `AUTH_AUDIENCE` (required), `HTTP_PORT` (8080), the `DB_*` pool settings of
  `pkg/dbpool`, `SERVICE_ORDERING_OUTBOX_RETENTION`, `SERVICE_ORDERING_RESOURCE_ALLOCATION` (default
  `true`; `false` leaves a new order `acknowledged` for REST to drive, as before section 9),
  `SERVICE_ORDERING_FULFILMENT_TIMEOUT` (default `30m`) and `SERVICE_ORDERING_FULFILMENT_INTERVAL`
  (default `30s`), the fulfilment timeout of section 9 (it covers the wait for activation results too),
  `SERVICE_ORDERING_INSTALLATION_TIMEOUT` (default `720h`) and `SERVICE_ORDERING_INSTALLATION_QUEUE` (unset: the installation consumer is off), "Installation gate".
  Activation has **no switch**: it is always on after allocation (see "Completion"). The erasure
  consumer (section 10) needs `ERASURE_REF_KEY` (the service does not start without it unless `APP_ENV` is
  `dev`, `development`, `test` or `local`) and reads the queue name from `SERVICE_ORDERING_ERASURE_QUEUE`
  (default `q.service-ordering.customer.erasure`).
* Compose: port 8096 (`SERVICE_ORDERING_PORT`), database `tmf_service_ordering_db` from
  `scripts/db-init.sql` (only on a fresh volume: `docker compose down -v`, or create it by hand).
* **Deployment items not done (tmf-gitops work is on hold, nothing is raised there):** the Helm chart
  and umbrella entry (`gap-025-service-ordering-chart`), and the gitops mirror of the topology this
  service added to `scripts/rabbitmq/definitions.json`: the fanout exchange `q.service.ordering.dlx`,
  the queue `q.service.ordering` (`x-dead-letter-exchange: q.service.ordering.dlx`), the queue
  `q.service.ordering.dlq`, the bindings `ex.domain.service -> q.service.ordering` for
  `cmd.service.order.create` and `q.service.ordering.dlx -> q.service.ordering.dlq` (the exchange
  `ex.domain.service` exists already), **the answer queue of section 9**: the fanout exchange
  `q.service.ordering.resource.dlx`, the queues `q.service.ordering.resource`
  (`x-dead-letter-exchange: q.service.ordering.resource.dlx`) and `q.service.ordering.resource.dlq`, the
  bindings `ex.domain.resource -> q.service.ordering.resource` for `evt.resource.order.completed` and
  `evt.resource.order.failed` and `q.service.ordering.resource.dlx -> q.service.ordering.resource.dlq`
  (and, from `gap-025-resource-allocation-chart`, Resource Allocation's own `q.resource.allocation`
  bindings for the two commands, which the relay publishes mandatory), **the activation result queue of
  section 9**: the fanout exchange `q.service.ordering.activation.dlx`, the queues `q.service.ordering.activation`
  (`x-dead-letter-exchange: q.service.ordering.activation.dlx`) and `q.service.ordering.activation.dlq`, the bindings
  `ex.domain.service -> q.service.ordering.activation` for `evt.service.activation.completed` and
  `evt.service.activation.failed` and `q.service.ordering.activation.dlx -> q.service.ordering.activation.dlq`
  (and Service Activation's own `q.service.activation` binding for `cmd.service.activation.create`, which the relay
  publishes mandatory), the database `tmf_service_ordering_db` with its role and the
  secret key. They are recorded in that task. Until the cluster runs this service, the decomposition
  there keeps holding its commands (it is unroutable and retried every 10s).

## 10. Customer erasure (`real-gdpr-erasure-service-ordering`)

A service order holds the customer id and, in the characteristics of its items, the place id of the
customer's premises (`SiteID`, derived by the decomposition from the product's `Place`, and `Place`;
`docs/architecture/PERSONAL_DATA.md` 3.12). The service consumes `evt.customer.deleted` (exchange
`customer.events`) from its own durable queue `q.service-ordering.customer.erasure`
(dead-letter exchange `q.service-ordering.customer.erasure.dlx`, queue `.dlq`; all in
`scripts/rabbitmq/definitions.json`) through the kit's `erasure.Handler`: a body that is not
`{"id": <1 to 255 characters>}` is dead-lettered without retries, any other failure is retried.

**Erase** (`usecase.EraseCustomer`, `repository.ErasureRepo.Erase`), one transaction run as
`system.service-ordering` whatever user the message carried, under the customer's advisory lock:

1. the outbox rows that name the customer (the state-changed events by `customerId`, and every event or
   command of one of the customer's orders by the order id: the resource and activation commands, the
   jeopardy alert; the activation command carries the place id) lose their headers and payload, and a
   row still waiting to be relayed becomes `DEAD` (`erasure.OutboxScrubStatement`; the service already
   has the status, no migration);
2. the place id characteristics are removed from the items of the customer's orders;
3. `service_orders.customer_id` of all the customer's orders becomes one fresh `erased-<uuid>` (the
   orders are kept, anonymised, as the supporting record of an invoiced product order, PERSONAL_DATA.md
   4.7); the customer's orders stored under another form of the same id (upper case or braced uuid,
   from before ids were canonicalised) are found too;
4. `audit.redact_subject` (migration `000011`, actor pseudonymisation on) redacts the audit rows: by
   `customer_id` for `service_orders` and by `service_order_id` for `service_order_items`; a
   `user_name` equal to the customer's id becomes the tombstone;
5. the customer goes into the tombstone ledger `erased_customers` (migration `000010`) and
   `evt.privacy.customer.erased` is queued in the outbox (the relay publishes it to `privacy.events`;
   outcome `nothing_found` for a second delivery or an unknown customer).

**Late writes** (PERSONAL_DATA.md 4.5). `CreateOrder` (the command, REST, and the retry of a failed
order) canonicalises the customer id and, under the same advisory lock, checks the ledger: an order for
an erased customer is stored under a fresh tombstone id without the place id characteristics, announced
like any other order (its event carries the tombstone), and written as `system.service-ordering`. Any
later write on an order whose customer id is a tombstone (a resource answer, an activation result, a
state change, the timeout, a compensation result) is attributed to the system user too, because the
user of the message that moves it on may be the customer (the identity propagates along the event chain),
and the outbox rows written in that transaction carry no `X-User-ID`.

The activation and resource request tables and `activation_compensations` hold order ids only, so the
erase leaves them (and their audit rows carry no personal data, only the actor rule above).
Tests: `internal/usecase/erase_test.go`, `internal/adapter/repository/erase_test.go` (the statements
against PostgreSQL, the migrations, the audit whitelist), `internal/adapter/publisher/erasure_test.go`,
`cmd/server/main_test.go` (`TestRun_ErasesTheOrdersOfADeletedCustomer` through a real broker) and
`cmd/server/topology_test.go`.

## 8. Not in this slice
Per-item states and fulfilment reports, the TMF641 `modify` and `delete` actions, service order
notifications over the TMF hub, a chart, deactivating a
service whose order was cancelled or timed out after its activation passed (Service Activation has no such command), and undoing a completed service order when its product order is
cancelled (a return or a `delete`; section 9, "Product order cancel"). The timeout for an order whose resource
answer never comes is section 9 (`gap-025-service-order-fulfilment-timeout`).

## 9. Resource allocation (`gap-025-resource-allocation-saga`)
### Decision: who requests the allocation, and when
**Service Ordering requests it, once per resource facing (RFS) item, when it stores the service
order** (the order moves `acknowledged -> inProgress` in that transaction), and finishes the order
from the answers. Rejected alternatives:

* **The checkout saga's inventory step** (`cmd.inventory.resource.reserve` answered by Resource
  Allocation). At checkout there is no RFS yet: Order Decomposition runs after the product order
  exists (the saga `COMPLETED`), and what a cart needs (a port, a VLAN id, an ONT per access service)
  is the decomposition's output, not the cart's. It would also put a call that may wait for the
  pool's last resource (up to **83.5s per delivery**, `services/resource-allocation/docs/ARCHITECTURE.md`
  s.3) inside the step that holds the customer's screen and whose timeout monitor compensates and
  voids: a slow allocation would time the saga out and a late answer would need its own compensation
  (the late-reply machinery of `docs/design/04_order_capture_saga.md` s.4.4). The saga's reserve stays
  what it is, a capacity hold at checkout (below).
* **A consumer of the decomposition's service order that is not Service Ordering** (a new component, or
  the decomposition itself). TMF641 gives the service order, and its fulfilment, to Service Ordering;
  a second consumer of `cmd.service.order.create` would have to track the order's state to know when it
  may complete it, which is this service's state machine.
* **Service Ordering on `acknowledged`/`inProgress` through REST** (an operator PATCH starts it). The
  state machine's `inProgress` means fulfilment is under way: starting it by the creation is what keeps
  `inProgress` truthful, and a flag (`SERVICE_ORDERING_RESOURCE_ALLOCATION=false`) keeps the manual way.

*Why the answer, not a wait.* The command goes through the transactional outbox and the answer is an
event consumed from a queue, so no HTTP request or saga step waits on the pool. The 83.5s worst case
becomes the time the service order stays `inProgress`, and the dead-lettered command of an allocation
that stayed contended is what an operator replays, and the fulfilment timeout below is what fails
an order whose answer never comes.

### What is requested
`domain.PlanResourceRequests`: one **resource request** per item whose specification needs pool
resources. `RFS_GPON` needs `RS_PORT`, `RS_VLAN` and `RS_ONT` (one resource order with three items);
the CFS and `RFS_CPE` (a device that is shipped, not taken from a pool) need none, and the mapping is
code, like the decomposition matrix (the catalogs hold neither side of it). The command is the TMF652
ResourceOrder (`docs/interfaces/resource-allocation.json`) with `externalId = <service order id>:<item id>`
(`domain.ResourceExternalID`; an item id that would exceed Resource Allocation's 128 characters is
replaced by its SHA-256). The key is **stable for the item**, unique across orders (item ids are not),
and the idempotency key on the other side: a redelivered `cmd.service.order.create` finds the stored
order and queues nothing; a redelivered `cmd.resource.order.create` allocates nothing again. The
requests are stored in `resource_requests` (`requested`, `completed`, `failed`, `released`).

The relay publishes `cmd.resource.*` to `ex.domain.resource` **mandatory**: when no queue is bound the
broker returns the message, the outbox row is retried with backoff (5s, 10s, ...) and is delivered once
Resource Allocation's queue exists, instead of vanishing (same as the decomposition's commands).

### The answers
`q.service.ordering.resource` is bound to `evt.resource.order.completed` and `.failed` only. Applying
an answer (`Service.ApplyResourceAnswer`) runs in one transaction under the **service order's row lock**,
so the answers of its several resource orders and a REST state change take turns:

| Answer | Request | Effect |
| :--- | :--- | :--- |
| completed | `requested` | `completed`; when every request is, the activations are requested and the order stays `inProgress` ("Completion") |
| completed | `completed` | nothing (redelivery) |
| completed | `released` | the order failed or was cancelled while the resources were being allocated: they are held now, so `cmd.resource.order.cancel` is queued again |
| failed | `requested` | `failed`; the order is `failed` with `resource allocation failed: <reason>`, and every other `requested` or `completed` request is released |
| failed | `failed`, `released` | nothing |
| either | not ours | ignored (Resource Allocation also serves REST callers) |

A malformed event (not JSON, no `externalId`) is dead-lettered; a database failure is retried, and
applying an answer is idempotent. Out-of-order answers are safe because the state is per request and the
order is moved only while `inProgress`.

### Compensation
* **A resource order fails** (a pool was empty): the service order fails and the *other* resource orders
  of it are released (the completed ones hold resources; the still-requested ones are cancelled behind
  their create on the same queue, and if one completes anyway its answer is released again, see the
  table). `cancelServiceOrder`, or `PATCH` to `failed` or `cancelled`, of an order in progress does the
  same release, in the transaction of the state change.
* **Payment failure and checkout cancel need no release here**: the decomposition starts after the saga
  is `COMPLETED`, so nothing is allocated before payment succeeds. The saga's `cmd.inventory.resource.release`
  compensates only the checkout hold.
* **A failed allocation after payment** is a paid order without service. The saga is terminal; the
  service order's `failed` event (with its `reason`) is what Order Management will turn into fallout
  (`gap-025-service-order-state-to-order-management`, `gap-025-assurance-sla-and-fallout`). Nothing
  refunds from here.
* The release is `cmd.resource.order.cancel` by `resourceOrder.externalId`, idempotent on the other side
  (a cancel of an order that holds nothing is left as it is; of an unknown one it is logged and dropped).

### Fulfilment timeout (`gap-025-service-order-fulfilment-timeout`)
An order stays `inProgress` for good when the `cmd.resource.order.create` is dead-lettered after the
contention worst case and nobody replays it, or when the answer event is lost (it is not mandatory, and
`q.service.ordering.resource` may not exist yet in a deployment). A **monitor** in this service
(`adapter/worker.FulfilmentMonitor`, started by `run` next to the relay and pruner; the model is
pocv's saga timeout monitor, `docs/design/04_order_capture_saga.md` s.6) calls
`Service.ExpireStale` every `SERVICE_ORDERING_FULFILMENT_INTERVAL` (30s). It fails every order that
has been `inProgress` for longer than `SERVICE_ORDERING_FULFILMENT_TIMEOUT` **and still has a
`requested` resource order** with the reason `fulfilment timed out: resource allocation gave no answer
within <limit>`, in one transaction with the state-changed event and the release of every request
(`requested` and `completed` become `released`, one `cmd.resource.order.cancel` each: the same release
as a REST cancel, `move` and `releaseResources`). Up to 100 orders per tick, oldest first.

* **Decision: the limit is a setting, default 30 minutes.** The allocation budget is code (20s per
  `CreateOrder` call), but how long an order may wait is an operational choice: a replica handles its
  up to 10 prefetched deliveries one at a time and a contended one takes up to 83.5s (s.3 of Resource
  Allocation's ARCHITECTURE), so the last of them waits about 14 minutes; 30 minutes is more than
  twice that, so a slow but healthy allocation is not failed. Too short only fails an order for nothing
  (a late answer is released, below), so it is a setting; it must be positive (an invalid value stops
  the service at startup). Rejected: one limit per resource order (the order is what a customer
  waits on), and measuring from the request's creation (the same instant, the order's `startDate`).
* **Only an order waiting for an answer is timed out.** An order moved to `inProgress` by hand (REST,
  or with `SERVICE_ORDERING_RESOURCE_ALLOCATION=false`) has no `requested` resource order or activation and is never
  failed by the monitor: an operator owns it.
* **An order waiting for activation results times out too (`gap-025-service-ordering-activation`).** The same limit and
  setting apply, measured from the **activation request's `created_at`** (the allocation may have taken most of the
  budget; the activation gets its own), and the reason says `fulfilment timed out: service activation gave no result
  within <limit>`. The candidate query is "inProgress since before the cutoff and (a `requested` resource order, or an
  activation `requested` since before the cutoff)"; the locked re-check reads both tables again. The failure gives back
  what is under way like any other (`giveBack`: resources released, waiting activations `cancelled`). Rejected: a second
  setting for activation (one more knob for a step that is normally seconds) and measuring from `started_at` (an order
  that spent 29 minutes allocating would fail a minute into its activation).
* **Idempotent against a late answer.** After the timeout every request is `released`, so a late
  `completed` answer finds its request released and queues `cmd.resource.order.cancel` again (the
  table above: it is idempotent on the other side), a late `failed` one changes nothing, and neither
  moves the order. A second tick, or a restart, finds a `failed` order and does nothing.
* **Age basis: `started_at`.** The age is measured from `started_at`, the instant the order entered
  `inProgress`, which is also when its resource requests are created and `cmd.resource.order.create`
  is queued. It is not measured from the delivery of that command, so a backlog on the resource queue
  (or a redelivery after a long dead-letter replay) counts against the budget.
* **Safe on several replicas and against an answer: row lock with `SKIP LOCKED`, then re-check.** The
  tick lists candidate ids without a lock; each is then taken in its own transaction with
  `SELECT ... WHERE id = ? AND state = 'inProgress' AND started_at < cutoff FOR UPDATE SKIP LOCKED`
  and its requests are read again. The replica or the answer that already holds the row wins and the
  monitor does not wait for it (it looks again next tick, 30s); an order that moved on is not found.
  Rejected: waiting for the lock and re-checking only (also correct, but a monitor tick would block
  behind every answer in flight). The partial index `idx_service_orders_in_progress_started` keeps the
  scan on the orders in progress.
* **Deployment items (tmf-gitops on hold, nothing raised there):** the two settings above are chart
  values (`gap-025-service-ordering-chart`); the monitor adds no queue, exchange or binding. A replayed
  dead-lettered `cmd.resource.order.create` after the order failed allocates resources nobody asked
  for any more: Resource Allocation holds them until the release `cmd.resource.order.cancel` (queued
  by the timeout, delivered behind the create on the same queue) takes them back.

### Product order cancel (`gap-025-service-order-cancel-on-product-order-cancel`)
**By an event, not a call:** Service Ordering consumes `evt.order.management.cancelled
{sagaId, orderId, customerId, result}` from its own queue `q.service.ordering.cancel` (dead-letter
exchange `q.service.ordering.cancel.dlx`, queue `.cancel.dlq`; bound on `ex.domain.order` for that key;
`scripts/rabbitmq/definitions.json`, pinned by `cmd/server/topology_test.go`). When `result` is
`cancelled` or `already_cancelled` it cancels the service order whose `externalId` is the `orderId`
(`CancelForProductOrder`), through `Transition`: under the order's row lock, with the same
`evt.service.order.state.changed` and the same release of the resources as `cancelServiceOrder`
(`cmd.resource.order.cancel` for every requested or completed request, in the same transaction), and
the cancellation reason "the product order was cancelled". `not_found` names no order and is ignored.
Rejected: Order Management calling `cancelServiceOrder` over HTTP (a synchronous dependency on a
service it does not know, with its own retries and auth) and a second command from the decomposition.

**Idempotent and safe against the other writers.** A redelivery finds the order `cancelled` and
changes nothing; an order that is `completed` or `failed` is final and stays as it is (undoing allocated
resources of a finished order is a return or a `delete`, a later slice; the cancel is logged and
acknowledged, never retried: see below); an `orderId` no service order has yet is recorded and honoured by the create (below).
The cancel, a resource answer, the fulfilment timeout and a REST cancel all take the order's row lock
and re-check its state: a late `completed` answer after the cancel finds its request released and asks
for it back again (like after a timeout), an answer that holds the lock first starts the activation, which the cancel then cancels, and the
timeout skips (`SKIP LOCKED`) an order the cancel holds. A payload
that is not JSON, or says `cancelled` without an `orderId`, is dead-lettered (`rabbitmq.Permanent`);
any other failure is returned and the event is retried.

**Producer side (`services/order-management`).** `evt.order.management.cancelled` is answered to
`cmd.order.management.cancel` (the saga compensation for a saga that timed out) and, since
`gap-025-product-order-cancel`, queued by the TMF622 `POST .../cancelProductOrder` of a completed product
order (`services/order-management/docs/ARCHITECTURE.md` s.1.5), which is the cancel that reaches an order this
service has decomposed. Order Management refuses that cancel once the recorded fulfilment of the order is `completed`, so
the final-order rule above only decides the narrow race between the two. In that race the services of the completed service order exist: Service Inventory consumes the same event on its own queue and terminates them (`services/service-inventory/docs/ARCHITECTURE.md` s.1); their resources are not released (follow-up).

**Finding a cancelled product order whose service order is final.** `CancelForProductOrder` logs it at **Warn** with the
message `product order cancelled but its service order is final and stays` and the fields `orderId` (the product order's id, the service order's `externalId`), `serviceOrderId`, `customerId` and `state`
(`completed` or `failed`). An operator searches the logs for that message; the two orders then disagree and are reconciled by hand
(the limits of the cancel are in order-management s.1.5; making the refusal an event Order Management records is
`gap-025-product-order-cancel-refused-answer`). The log carries the customer so the operator can tell whose order it is without a lookup. The final
order is read once, under the lock `Transition` takes: `Transition` returns it together with `ErrInvalidTransition`, so a database
hiccup cannot fail (and dead-letter) a cancel that needs nothing more.
The race that produces the log is real and wide: with resource allocation auto-completing, a cancel sent right after the service order showed
`inProgress` (Order Management's recorded fulfilment lags about 1 s, the `evt.service.order.state.changed` outbox) ends with the product order cancelled, the
service order `completed` and the pools still allocated.

**A cancel that overtakes the create is not lost (decision, `gap-025-product-order-cancel`).** A product order
is cancelled after `evt.order.management.completed`, but its service order is only created later, by
order-decomposition's `cmd.service.order.create`: the cancel can be handled first (the decomposition may not have run yet, or its command
sits in the queue). The cancel then finds no service order and used to be dropped, so the create went on to
fulfil an order whose product order was cancelled. Now:
* `CancelForProductOrder` takes the transaction's advisory lock on the external id
  (`pg_advisory_xact_lock`), finds no order and **records the external id** in `cancelled_product_orders`
  (migration 6, audited, only ever added to), in the same transaction. **Growth bound (decision, `gap-025-product-order-cancel-followups`):**
  a row is written for every cancel that finds no service order, including each POCV compensation cancel of a saga that timed out (its
  order was never decomposed); rows are never pruned. A recorded id is an order UUID, so it can never block a legitimately new order, and a
  row is ~100 bytes: one per timed-out saga bounds the table by the saga timeout rate (millions of rows take tens of MB). Pruning is
  therefore not built: a row older than the longest plausible create delay (the decomposition's retries, days at most) is dead weight, and an operator
  may delete such rows by hand: `DELETE FROM cancelled_product_orders WHERE cancelled_at < now() - interval '30 days'` (the audit trigger records it).
  A worker with a configured retention is built when the table is measurable as a problem (`real-data-retention-policy` is the place for it);
* `CreateOrder` takes the same lock first, stores the order (acknowledged and announced, as ever) and, when the
  external id is recorded, **cancels it at once**: no resource order is requested, so there is nothing to release, and it is announced
  `cancelled` (previous state `acknowledged`, reason "the product order was cancelled"). Order Management records the
  fulfilment `cancelled` from that event. A redelivered create finds the cancelled order and changes nothing.
* The advisory lock is what makes the two atomic against each other. A row lock cannot: before the order exists there is no row,
  and under read committed each transaction would miss the other's uncommitted insert (the cancel finds no order
  while the create finds no record). The lock is held until commit, so the later transaction sees the earlier one's result.
  `TestRace_ACancelThatFoundNoOrderMakesTheCreateWaitAndHonourIt` and
  `TestRace_ACreateHoldingTheExternalIDMakesTheCancelWaitAndThenCancelTheOrder` hold the first racer inside its transaction
  and start the second only then, in both orders.
* A record is also written for an id that names no service order of this service (the order of a saga that timed out and
  was cancelled before it ever completed): one small row per such order, never read unless that id is created. It is not
  pruned (nothing needs it gone; it is the proof that the cancel came first).
Rejected: Order Management refusing the cancel while decomposition is pending (it does not see decomposition, and the decomposition is
asynchronous, so there is always a window); order-decomposition checking the product order's state before it sends the create
(an extra synchronous call, and the same window between check and create); retrying the cancel until the order exists (a cancel
for an order that never exists would retry forever).

**Topology to mirror in tmf-gitops later** (on hold; additive, nothing changed there): the fanout
exchange `q.service.ordering.cancel.dlx`, the queues `q.service.ordering.cancel`
(`x-dead-letter-exchange: q.service.ordering.cancel.dlx`) and `q.service.ordering.cancel.dlq`, the
bindings `ex.domain.order -> q.service.ordering.cancel` for `evt.order.management.cancelled` and
`q.service.ordering.cancel.dlx -> q.service.ordering.cancel.dlq` (the exchange `ex.domain.order` exists).

### Retry of a failed order (`gap-025-assurance-resume-failed-service-order`)
**By an event.** Assurance opens a fulfilment fallout ticket (`source` `serviceOrderFailed`, `serviceOrderId` = the failed order)
and publishes `evt.troubleticket.resolved` when an operator resolves it. Service Ordering consumes it from its own queue
`q.service.ordering.assurance` (dead-letter exchange `q.service.ordering.assurance.dlx`, queue `.dlq`; bound on
`ex.domain.assurance` for that key only; `scripts/rabbitmq/definitions.json`, pinned by `cmd/server/topology_test.go` and
Assurance's own topology test). A ticket of another source (an `orderHeld` one is Order Management's, `manual` resumes nothing) is
ignored; a `serviceOrderFailed` one with a `resolutionCode` other than exactly `retry` is ignored too and logged at Info (the
operator fixed it another way). `retry` calls `RetryFailedOrder`, in one transaction:

1. reads the failed order (`ErrNotFound`: dead-lettered; an order that is not `failed` is left alone, logged at Warn: a failed order is
   final, so a ticket of a manual order that names another one resumes nothing);
2. takes the advisory lock of the **product order id** (the one `CancelForProductOrder` takes) and checks the product order was not
   cancelled (`cancelled_product_orders`): a cancelled product order is not retried (logged at Info);
3. `CreateOrder` of the failed order's items (characteristics, relationships, delete targets included) under the new `externalId`, so
   the retry starts fulfilment like any new order (acknowledged, then inProgress and the resource orders).

**Decision: externalId = `<productOrderId>:retry:<ticketId>`** (`domain.RetryExternalID`). A failed order is final and `externalId` is
unique, so the retry needs its own; deriving it from the ticket makes a redelivery, or two deliveries at once, find the order the first
stored (the unique key and the advisory lock of `CreateOrder`: nothing is stored or announced twice,
`TestConcurrentRetriesOfOneTicketPlaceOneOrderAndOneEvent`). The product order id, not the failed order's `externalId`, is the prefix
(`ProductOrderID()`: its `orderId`, else its `externalId`), so a retry of a retry is `<orderId>:retry:<ticket2>`, not a growing chain.
The id is at most 128 characters like any `externalId`; one that does not fit makes the event dead-lettered. Rejected: a counter
(`:retry:2`), which two replicas would race on and a redelivery would advance; a random id, which is not idempotent.

**Decision: how Order Management follows the retry.** It tied the fulfilment to `externalId` = the product order id, which a retry
cannot have (unique). The retry carries `orderId` = the product order id (decomposition sets `orderId` = `externalId` today, so nothing
changes for a normal order), and Order Management now reads `serviceOrder.orderId`, else `externalId`, as the product order
(`services/order-management/docs/ARCHITECTURE.md` s.1.4). Its ordering rule, which ignored every other service order, accepts a new
service order's newer events when the recorded one **failed** (a retry supersedes the fallout) and still ignores the events of the failed
order delivered again. Service Inventory and Assurance already used `orderId`.

**Decision: automatic once the operator says `retry`.** The operator's act is resolving the ticket with that code (PATCH
`status: resolved`, `resolutionCode: retry`); there is no second confirmation step, and no retry limit beyond that each retry that fails
opens a new ticket (`serviceOrder:<id>` source key) the operator must resolve again.

**The cancel of the product order covers the retry.** The failed order is final, so a cancel used to leave it alone; but a retry of it is
live. `CancelForProductOrder` now also cancels the other orders with the product order as `orderId` (`cancelRetries`: the retries,
releasing their resources like any cancel; a final one stays) and records the cancel for a final order too, so a ticket resolved after the
cancel retries nothing. The retry and the cancel take the same product order lock, so whichever comes second sees the first
(`TestRetryRacingTheCancelOfTheProductOrderLeavesNothingAlive`).

**Personal data.** The retry copies what the failed order holds: the opaque `customerId`/`sagaId`/`orderId` and the items with their
characteristics (service parameters such as a profile id, no customer name or address; the event body itself carries none). It
introduces no new personal data store and no free text of the operator: the write is audited as the system (the event's `X-User-ID`,
the operator, is dropped, as Order Management does for the credit review). This service has no customer erasure consumer today; if it
gains one, a retry order is found by the same `customerId` column as any other.

**The termination of a product finds the retry** (`gap-025-service-ordering-termination-after-retry`, "Termination" below). A delete order
names the product order in `terminates.orderId`, which is the `externalId` of the original, failed order; `liveFulfilment` then looks at the
orders of that product order (`ListOrders` by `orderId`, newest first) and targets the newest one that neither failed nor was cancelled.
Service Inventory needed no change: it matches its services by the product order id (`serviceOrder.orderId`, which a retry carries) and the
item id, and the retry keeps the failed order's item ids.

**Topology to mirror in tmf-gitops later** (on hold; tracked in `raise-gitops-service-ordering-assurance-queue`): the fanout exchange
`q.service.ordering.assurance.dlx`, the queues `q.service.ordering.assurance`
(`x-dead-letter-exchange: q.service.ordering.assurance.dlx`) and `q.service.ordering.assurance.dlq`, the bindings
`ex.domain.assurance -> q.service.ordering.assurance` for `evt.troubleticket.resolved` and
`q.service.ordering.assurance.dlx -> q.service.ordering.assurance.dlq`. No chart change.

### Completion: activation and the post-activation test (`gap-025-service-ordering-activation`)
`completed` means **the service works**: its resources are allocated *and* every resource facing item was
configured on the network and passed the post-activation test (`services/service-activation`).

**Decision: the state machine stays as it is; activation is a sub-step of `inProgress` kept in its own table.**
Orders still move `acknowledged -> inProgress -> completed | failed | cancelled` and announce exactly the same
`evt.service.order.state.changed` (no new state, no changed payload), so Order Management, Service Inventory
and Assurance need no change. What an `inProgress` order waits for is read from two request tables:
`resource_requests` (allocation) and, once every resource order is `completed`, `activation_requests`
(migration 7, audited; one row per RFS item, `requested | completed | failed | cancelled`, unique per
`(service_order_id, item_id)`, keyed by `external_id = <service order id>:<item id>`, the same shape as the
resource orders). Rejected: a new order state `activating` (a TMF641 state the vocabulary does not have, a
change for every consumer and a wider transition table for a distinction the request tables carry exactly),
and a column on `resource_requests` (two different remote conversations in one row; items that need no
resource, such as `RFS_CPE`, have no row there but are still configured).

| Step | Effect |
| :--- | :--- |
| last `evt.resource.order.completed` | in that transaction, under the order's lock: one `activation_requests` row per **resource facing item** (type `ResourceFacingServiceSpecification`, or an untyped item whose specification needs resources) and one `cmd.service.activation.create` per row through the outbox (`{externalId, serviceOrderId, itemId, sagaId, serviceSpecification, serviceCharacteristic}`, mandatory on `ex.domain.service` so it waits in the outbox until Service Activation's queue is bound); the order stays `inProgress`, nothing is announced. Characteristic names Service Activation would refuse (over 128 characters) are left out, so the command is never dead-lettered for them |
| `evt.service.activation.completed` | the activation is `completed`; when every one is, the order `completed` (event, `previousState: inProgress`) |
| `evt.service.activation.failed` | the activation is `failed` and the order `failed` with `service activation failed: <reason>` (at most 256 characters); its resources are released (`cmd.resource.order.cancel`) and the activations still waiting are `cancelled`. A failed service order opens an Assurance ticket and is recorded as fallout by Order Management, so the failed test reaches fallout with no code of its own |
| result of an activation this service did not ask for | ignored (debug log); a redelivery changes nothing |
| result of a `cancelled` activation (the order failed, timed out or was cancelled first) | **does not move the order**. A late `completed` one left its configuration on the network, so it is taken down: in the same transaction an `activation_compensations` row is recorded (`requested`, attempt 1, keyed by the externalId this service issues for the deactivation) and a compensating `cmd.service.deactivation.create` is queued (Warn log), keyed `<activation externalId>:undo` (a digest plus `:undo` when that would pass 128 characters), `activationExternalId` naming the activation. A redelivered late result finds the row and queues nothing more; the order is final, so the row, not an activation, is what waits for the answer (see "Compensating deactivations" below). A late `failed` one, a late deactivation result and a redelivery change nothing |

#### Compensating deactivations (`gap-025-service-ordering-activation-followups-followups`)

**Only an id this service issued is a compensation.** The result of a deactivation whose externalId no activation row
matches is looked up in `activation_compensations` (migration `000009`, expand-only: one row per compensation,
`external_id` primary key, unique per activation, `state requested|completed|failed|abandoned`, `attempts`, `reason`,
audited like the other tables). An id found there is applied; an id not found is ignored at Debug, whatever it ends with:
a foreign id that happens to end in `:undo` is no longer taken for a compensation (the suffix test, `domain.IsCompensation`,
is gone). The row is read `FOR UPDATE`, so a redelivery, the retry and a second replica take turns.
The down file of `000009` is `-- LOSSY:` (it drops `activation_compensations`: the rows, their retry and alert state; the service orders stay), so rolling back past `000009` loses the compensation rows and needs a backup first (docs/architecture/MIGRATIONS.md s.4).

| Event | Effect |
| :--- | :--- |
| result `completed` of a `requested` (or an `abandoned`) compensation | `completed` (Info log): the configuration is down |
| result `failed` of a `requested` compensation | `failed` with Service Activation's reason, an Error log and **one** `evt.service.order.jeopardy.alert.created` queued in the same transaction; a redelivery finds it settled and raises nothing |
| `requested` for longer than the fulfilment timeout (`SERVICE_ORDERING_FULFILMENT_TIMEOUT`, 30m default) | the fulfilment monitor's tick sends it again (`RetryCompensations`): same externalId, so Service Activation answers one key once, `attempts` + 1, wait restarts |
| still unanswered a timeout after the `MaxCompensationAttempts`th (5th) send | `abandoned` (reason `service activation gave no result after 5 attempts`), Error log and the alert. The bound keeps a dead Service Activation from being asked for ever; the alert is what makes a human look |

*Decision (how an operator or Assurance sees it).* TM Forum has no state for this: the service order is final (`failed`,
`cancelled`), and TMF641 `errorMessage` describes the order, not a later clean-up. TMF641 does define the
**ServiceOrderJeopardyAlert** (`id`, `alertDate`, `exception`, `jeopardyType`, `message`, `name`, `serviceOrder`: a `ServiceOrderRef`) and its
`ServiceOrderJeopardyAlertCreateEvent`, for an order at risk, which is this: a configuration left behind by an order.
So the alert is `evt.service.order.jeopardy.alert.created`, body `{serviceOrderJeopardyAlert: {id (the compensation's
externalId), jeopardyType: compensationFailed, exception: deactivationFailed | deactivationUnanswered, message, name,
serviceOrder: {id, @referredType: ServiceOrder}, serviceOrderItemId, activationExternalId, state, attempts, alertDate}}`, on `ex.domain.service` through the
outbox (not mandatory, like the state event). Rejected: a TMF642 alarm raised by this service (alarms belong to the
domain that detects a fault on a managed entity, Assurance's; this service would call it directly and Assurance is not a
dependency of it), a new state on the order (final, and a failed order already has its ticket), a metric (the service has no
metrics endpoint and a log line is what this replaces). The row stays queryable: `state in ('failed','abandoned')` is the
list of configurations still on the network.

*Shape against TMF641.* The repository vendors no TMF641 OpenAPI, so the shape follows TMF641 v4 `ServiceOrderJeopardyAlert`
(`id`, `href`, `alertDate`, `exception`, `jeopardyType`, `message`, `name`, `serviceOrder`: `ServiceOrderRef`) and the
repository's ref convention (`{id, @referredType}`, as `specRef`). `href` is omitted (optional in TMF; events carry opaque ids
and the publisher does not know the REST base path), as are `@type`/`@baseType`. `serviceOrderItemId`, `activationExternalId`,
`state` and `attempts` are extensions TMF does not have: a consumer needs them to find the configuration and the retry state.
Nothing consumes the event yet (no queue is bound), so the rename from `alertType`/`serviceOrderId` needs no shim.
*What is not done here.* No queue is bound for the alert yet, so the broker drops it and the operator sees the Error
log and the row. Binding it for Assurance needs `scripts/rabbitmq/definitions.json` and Assurance's consumer, shared areas:
MOVED to `gap-025-compensation-alert-assurance-consumer`.

Results are consumed from `q.service.ordering.activation` (dead-letter exchange `q.service.ordering.activation.dlx`,
queue `.dlq`; bound on `ex.domain.service` for the two result keys; `scripts/rabbitmq/definitions.json`, pinned by
`cmd/server/topology_test.go`). A body that is not JSON or names no activation is dead-lettered
(`rabbitmq.Permanent`); any other failure is retried.

**Every writer takes the order's row lock and re-checks.** The result, a resource answer, the fulfilment
timeout (`SKIP LOCKED`, covering an order that waits for activation as above), a REST `cancelServiceOrder` or
`PATCH failed` and the product order cancel (`evt.order.management.cancelled`) all go through the same lock, and
`Transition` and the timeout call `giveBack` (resources released **and** waiting activations cancelled in the
same transaction). So a late result after a cancel or a timeout finds its activation `cancelled` and does nothing, a
result that holds the lock first completes the order and a cancel then finds it final (the Warn of
"Product order cancel"), and a result after a REST `completed` only records the activation. The races are tested
deterministically in `internal/adapter/publisher/activation_test.go` (and `cancel_test.go` for the allocation answer that
starts the activation): the result against the product order cancel and against the timeout, in both orders each, with
the first racer held at the gate under the row lock and the second detected waiting (or skipping) through
`pg_stat_activity`; and two results of two items against each other: a failed one holding the lock while a
completed one waits (one `failed` event, the other activation `cancelled`, its late completion taken down), and the last
two completed ones queued behind a lock the test holds (one `completed` event).

**Consumers of `evt.service.order.state.changed` against the new timing.** The events are unchanged; only *when*
`completed` arrives moves, from the last allocation answer to the last passing test.
* **Service Inventory** creates services only on `completed`: they now exist only for a service that passed its test
  (previously one that was merely allocated), which is the point.
* **Order Management** records the order's fulfilment from each state; `inProgress` now lasts through activation and
  `completed` is later. A product order cancel (`cancelProductOrder`) is refused once the fulfilment is `completed`, so
  the window in which a cancel can still reach the service order is longer, and an activation that is under way is
  cancelled by it (above).
* **Assurance** opens its ticket on `failed`, whatever the cause: activation failures and activation timeouts are tickets
  now (reason `service activation failed: ...` / `fulfilment timed out: service activation gave no result ...`).
Verified in the compose stack (resource-allocation, service-ordering, service-activation and assurance): an order with a
GPON item went `inProgress` and `completed` once its activation was `done`; with
`SERVICE_ACTIVATION_MOCK_FAIL_TEST=FAILTEST` and an item id containing it the order `failed` with the test's reason and
Assurance opened a `fulfilmentFallout` ticket for it.

**Why no switch.** `SERVICE_ORDERING_RESOURCE_ALLOCATION=false` stays (it is how an operator drives an order by hand over
REST, and such an order has neither resource nor activation requests). Fulfilment itself, once started, always
activates: a switch that completes an order that was never tested would only keep the old, wrong meaning of `completed`.

### Installation gate (`gap-025-installation-gates-service-order`)
An order whose services are activated is not always complete: some services need a technician's visit before they can be handed over
(`docs/ANALYSIS.md`, the fibre sequence: `opt Requires Installation`, TMF697 work order, `Work Complete`, then service completion). Order
Management records the visit as the product order's installation and publishes `evt.order.management.installation.completed`
(`services/order-management/docs/ARCHITECTURE.md` s.1.6). This service lets that event gate the completion.

* **Decision: which orders need a visit is the service specification's word, not a rule in this service (TMF633/TMF641 intent).** A service
  order item carries the service characteristic `InstallationRequired=true` (TMF641 `serviceCharacteristic`, declared by the service
  specification as a TMF633 `serviceSpecCharacteristic` and set on the item by Order Decomposition). An add order with such an item
  (`Order.InstallationRequired`) needs the visit; every other order completes on its activations alone, exactly as before, so no
  existing order is held back. Rejected: every order of a technology (the catalog then says nothing and a customer on a self-install
  offering would wait for a visit that is never booked), a flag on the product offering (the service is what needs the visit, and
  decomposition copies service characteristics anyway), and a hard-coded specification list in this service. Until the catalog declares
  the characteristic and decomposition sets it (follow-up `gap-025-installation-required-decomposition`), no order carries it, so this
  gate is inert in production.
* **The visit is stored per product order** (table `installations`, migration 000012: `order_id` primary key, so the first visit stands;
  ids and a date only, no personal data), whether or not a service order of it exists yet. The service order's product order id is
  `Order.ProductOrderID()` (its `orderId`, else its `externalId`), so the retry of a failed order (`<orderId>:retry:<ticketId>`) finds the
  same visit.
* **Either order of the two arrivals gives one completion.** The last activation result, under the order's row lock, completes the order
  when the visit is stored; else it marks the order waiting (`service_orders.installation_wait_since`, it stays `inProgress`). The visit
  (`RecordInstallation`) stores itself, locks every service order of the product order (`FOR UPDATE`, in id order) and completes an
  `inProgress` one that waits; an order still activating is left to its last result, which will find the stored visit. Both run in one
  transaction under the same row lock, so they take turns, and `move` is guarded by the order's state, so the completion is announced once
  (`internal/adapter/publisher/installation_test.go`, the race at the lock).
* **The waiting order and the timeouts.** While it waits, the fulfilment timeout (30 minutes) does not apply: it is measured from the
  request of a resource order or activation, and the waiting order has none open. It has its own, `SERVICE_ORDERING_INSTALLATION_TIMEOUT`
  (default `720h`, 30 days, checked by the same monitor every `SERVICE_ORDERING_FULFILMENT_INTERVAL`, each order locked `SKIP LOCKED` and
  re-checked like `ExpireStale`): the order fails with `fulfilment timed out: no installation visit was completed within 720h0m0s`, which
  is announced like any failed order (an Assurance fallout ticket, fallout in Order Management, resources released). **The 30 days are a
  default, not a business rule**: what happens to a customer who never books (a reminder, a shorter or longer wait, an automatic booking)
  is the owner's, see `gap-025-installation-policy-owner`. TMF does not settle it.
* **Cancel and failure of a waiting order take its configuration down.** Every activation has completed when an order waits, so the
  services are configured on the network. A cancel (the product order's or REST), a REST failure and the installation timeout therefore
  queue one compensating deactivation per completed activation in the transaction of the state change (`takeDownActivated`: the same
  `Compensation` record, key and retry as a late activation's, section "Compensation"), besides releasing the resources. An order that
  fails or is cancelled while still activating is unchanged (its completed siblings are not taken down, as before).
* **A visit of an order that is not waiting.** A cancelled order: logged at Warn (`installation visit of a cancelled service order, only
  logged`), nothing else (Order Management refuses a cancel once a visit is recorded, so this is the race only). A completed or failed
  order, an order that needs no visit, and a product order with no service order yet: stored and nothing else.
* **Consumer and rollout.** `q.service.ordering.installation` (bound to `ex.domain.order` for the event, dead-letter chain `.dlx`/`.dlq`,
  `scripts/rabbitmq/definitions.json`, topology test `cmd/server/topology_test.go`). It is **opt-in**: the consumer runs only when
  `SERVICE_ORDERING_INSTALLATION_QUEUE` names the queue (unset: off), because the consumers declare passively and Flux rolls the image out
  before the gitops broker definitions may have the queue (`raise-gitops-service-ordering-installation-items`). The handler dead-letters
  an event that is not JSON or names no order or work order and retries any other failure.
* **Consumers of `evt.service.order.state.changed`.** Only the time of `completed` moves, and only for an order that needs a visit.
  **Service Inventory** creates the services on `completed`, so they appear when the visit is recorded. **Order Management** records
  `inProgress` meanwhile and refuses a cancel once the visit is recorded or the fulfilment is `completed`; a customer who cancels while
  the order waits reaches the service order (cancelled, configuration taken down). **Assurance** opens its ticket on `failed`, and an
  installation timeout is one (`fulfilmentFallout`). No consumer changes.
* **Compose smoke.** `docker-compose.yml` sets `SERVICE_ORDERING_INSTALLATION_QUEUE` (the compose broker loads `definitions.json`). The
  decomposition does not set the characteristic yet, so the gate is driven by hand: publish `cmd.service.order.create` with an item
  `serviceCharacteristic {name: InstallationRequired, value: true}` on an RFS item, let Resource Allocation and Service Activation answer,
  read the order `inProgress` (`installation_wait_since` set), publish `evt.order.management.installation.completed {orderId, workOrderId, date}`
  to `ex.domain.order` and read it `completed`.
* **Tests.** `internal/core/domain/installation_test.go` (the characteristic, the command), `internal/usecase/installation_test.go` (both
  arrival orders, a visit before the order exists, an order without the characteristic, a cancelled order, cancel and failure taking the
  configuration down, the timeout and what it skips, every failure path), `internal/adapter/repository/installation_repo_test.go`
  (against PostgreSQL), `internal/adapter/publisher/installation_test.go` (against PostgreSQL: the flow, the compensation, the timeout, and
  the deterministic races at the row lock: last result against visit, timeout against visit both ways, cancel against visit both ways),
  `internal/adapter/handler/handler_test.go`, `internal/adapter/worker/fulfilment_monitor_test.go`, `cmd/server/main_test.go`
  (`TestRun_RecordsTheInstallationVisitOfAProductOrder` through a real broker) and `cmd/server/topology_test.go`.

### The checkout hold is unchanged (decision)
`cmd.inventory.resource.reserve` / `.release` (and, then, `mock-inventory`) stay as the checkout's capacity
hold: it is cart-keyed, stateless and holds nothing, so there is nothing for fulfilment to adopt or
double count; real allocation is the per-RFS one above. Replacing the mock's answer by a real one
(a capacity check, or a soft hold with a time limit) is `gap-025-checkout-capacity-hold`. What is
retired from `mock-inventory` was nothing yet; it is gone now: Resource Allocation answers the
qualification capacity query from its pools (`gap-025-resource-inventory-followups`).

### Termination: a service order of delete items (`real-product-termination-order`)
`cmd.service.order.create` for a **termination** order (`orderId` = the termination order id, every item `action: delete`, each item with
`terminates: {orderId, itemId}`, from Order Decomposition) ends the services of a product. The domain refuses an order that mixes adds and
deletes, a delete without a target and an add with one (`ErrInvalid`, dead-lettered). `Order.IsTermination()` routes `CreateOrder`; the
REST `POST serviceOrder` takes the same body.
* **Targets** (`resolveTargets`, in the transaction that stores the order, under the `allocate` flag like a purchase). A target is the item of
  the original service order whose `externalId` is `terminates.orderId`. A missing original, an original that is not at the end of its
  fulfilment (`acknowledged`/`inProgress`), a missing item or one of another specification **fails the delete order at creation**
  (`acknowledged` then `failed`, with a reason; the resources of nothing are touched). An original that is `failed` or `cancelled` has
  nothing to take down (its resources were released and its activations cancelled when it ended): the item is skipped.
  **A failed original is resolved to its retry** (`liveFulfilment`): Assurance's retry (`<orderId>:retry:<ticketId>`, section 9) is another
  order of the same product order that may have completed and created the services. The target is the **newest** order with that
  `orderId` that is neither `failed` nor `cancelled` (`preferredOver`: `created_at` desc; see "Same-instant retries" below); the rest follows from its state like an original (completed: its
  activations are deactivated and its resource requests released; still `acknowledged`/`inProgress`: the delete order fails "not at the end
  of its fulfilment", Order Management refuses the termination, retry it once the order ended). With no such order the failed original is
  the target and the item is skipped. Decisions: the newest, not "the one with live activations", because a second ticket's retry
  of the same failed order is a deliberate, later act and is the one the operator expects to hold the services (the cancel of the product order
  cancels the live ones, so a cancelled newer retry never hides an older completed one); a running retry fails the termination instead of
  being skipped, because skipping would leave the services it is about to create alive. The lookup runs again when the resources are released, in
  the transaction of the last deactivation result; the retry is final by then.
* **Same-instant retries (`gap-025-service-ordering-termination-after-retry-followups`).** `ListOrders` sorts `created_at DESC, id` and the
  `id` is a random uuid, so two orders of one product order created in the same instant come back in no meaningful order. The target does not
  depend on that order: `liveFulfilment` compares the candidates with `preferredOver` (newest `created_at`; at the same instant the
  **completed** one, which holds the services, over one still running, which could only fail the termination; then the greater `externalId`,
  unique and ending in the ticket id). Decision: a rule in the use case, not a sequence column or a migration. Only a tie needs it, a tie
  needs two tickets resolved for one failed order in the same instant, and every candidate of a tie is a legitimate target for the operator;
  the rule only has to give the same answer every time. TMF641 does not rank the service orders of one product order (its ServiceOrder
  carries `externalId`, `orderDate` and `state` as facts, no sequence), so the rule is this service's own; it follows TMF641's `state`: the
  order in state `completed` is the one whose services exist. Tested with the fake (both list directions) and
  through the real repository in Postgres (`termination_retry_test.go`: a completed retry, a retry that failed too, a same-instant tie).
* **Race window (Order Management vs a retry).** Order Management accepts a termination after checking only **its own** record of the
  fulfilment (the service order's last state it received); it does not ask this service. So a retry that is placed between that check and the
  delete order reaching this service is invisible to it. If the retry is still `acknowledged`/`inProgress` when the delete order is stored,
  `resolveTargets` fails the delete order "the service order of product order <id> is inProgress, not at the end of its fulfilment": nothing
  is touched and the failed delete order is the fallout the operator sees. What the operator does: wait until the retry ends (completed, or
  failed and cancelled like any order), then place the termination of the product again; a completed retry is then the target, a retry that
  failed leaves nothing to take down. The other order of events, a retry placed after the delete order completed (the delete order found only
  the failed original, skipped its items and completed), leaves a retry whose services outlive the terminated product once it completes:
  the operator terminates the product again, and the retry, now the newest live order, is the target.
  Closing the window needs Order Management to ask this service before it accepts the termination, or a fulfilment lock a retry respects;
  neither exists and both are outside this service.
* **Deactivate.** A completed original with a completed activation for the item gets a deactivation, stored in `activation_requests`
  (externalId `<delete order id>:<item id>`, `target_external_id` = the original activation's) and `cmd.service.deactivation.create` is
  queued in the same transaction (docs/interfaces/service-activation.json). The order stays `inProgress`.
* **Results.** `evt.service.deactivation.completed|failed` arrive on `q.service.ordering.activation` (the two keys are bound there next to the
  activation results; same dead letters) and are applied under the order's row lock like an activation result. When every deactivation
  completed, `completeTermination` runs: it **releases the resources** (`releaseTargets`: each original resource request that is completed
  is marked released and `cmd.resource.order.cancel` is queued with the reason "the product was terminated", the same command and `externalId`
  `<original service order id>:<item id>` a cancel uses, so Resource Allocation gives the port, VLAN and ONT back to the pool and the network
  inventory port frees them) and the order moves to `completed`. A deactivation that **failed** fails the order with `service deactivation
  failed: <reason>` and keeps the resources: a configuration that may still run must not free its resources.
* An order with nothing to deactivate (all targets skipped, or an item without an activation) releases and completes at once, in the
  creating transaction. A delete order that is failed, cancelled or times out behaves as any other (its own resources are none).
* `evt.service.order.state.changed` of the delete order carries `action: delete` items; Order Management records it as the termination
  order's fulfilment and Service Inventory ends the services (docs/interfaces/service-inventory.json). Migration `000008`: `action`
  accepts `delete`, the item columns `terminates_order_id`/`terminates_item_id` (a CHECK keeps them together and only on a delete).
* **An original that never started** (`real-product-termination-without-fulfilment`). An original that is still `acknowledged` and holds no
  resource order was never started because no item needs a pool resource (with fulfilment on, a started order is `inProgress` in its
  creating transaction): nothing was allocated or configured for it, so the item is **skipped** like a failed or cancelled original, and
  the delete order releases nothing and completes at once. An acknowledged original that does hold a resource order still fails the delete
  order "not at the end of its fulfilment". Order Management accepts the termination of such a sale because the original's acknowledged
  event said `nothingToFulfil` (above); it is replaced by the next state if an operator takes the order.

### Tests
The retry: `internal/core/domain/retry_test.go` (the id scheme, the copy), `internal/usecase/termination_test.go` (the termination of a retried product: the retry's activations and resources, idempotent; a retry that
failed, was cancelled or still runs; several retries; an original without an orderId), `internal/usecase/retry_test.go` and `cancel_test.go` (retry, redelivery,
two tickets, a retry of a retry, orders that did not fail, a cancelled product order, failures; the cancel of a live retry),
`internal/adapter/handler/ticket_test.go` (what is a retry and what is ignored, permanent and retried failures, the system user),
`internal/adapter/publisher/retry_test.go` (against PostgreSQL: one order and one event for six concurrent deliveries held at a gate, the retry
racing the cancel), `cmd/server/main_test.go` (`TestRun_RetriesTheFailedOrderOfAResolvedFalloutTicket` through a real broker) and
`cmd/server/topology_test.go` (`TestDefinitionsBindTheResolvedTickets`).

`internal/usecase/resource_test.go` (every row of the table, redelivery, out of order, failed, release
on compensation, every failure path), `internal/adapter/publisher/resource_test.go` (the same against
PostgreSQL, the command bodies, and deterministic race tests that hold the first racer at a gate under
the order's lock: answer against cancel in both orders, a failure against a sibling's late answer),
`cmd/server/main_test.go` (`TestRun_ResourceAllocationEndToEnd` through a real broker, including the
mandatory publish waiting for a queue and a dead-lettered answer; `TestRun_FailsAnOrderWhoseResourceOrderIsNeverAnswered`
runs the monitor for real; `TestRun_CancelsTheServiceOrderOfACancelledProductOrder` consumes the
product order cancel through the broker, with the redelivery, the other orders and a dead-lettered event).

Activation: `internal/usecase/activation_test.go` (the results, failure with reason, late results after cancel/failure,
timeout of an order waiting for activation, every failure path), `internal/adapter/repository/activation_repo_test.go`
(the table, constraints, audit, the candidate query by the activation's age), `internal/adapter/publisher/activation_test.go`
(command bodies, completion and failure against PostgreSQL, and the six deterministic races above),
`internal/adapter/handler/handler_test.go` (`TestEvents_ActivationResults`), `cmd/server/main_test.go`
(`TestRun_ResourceAllocationEndToEnd` plays Service Activation through the broker) and
`cmd/server/topology_test.go` (`TestDefinitionsBindTheActivationResults`).

The timeout: `internal/usecase/timeout_test.go` (past the limit, not stale, not waiting, held, moved on,
late answer, failures, batch), `internal/adapter/repository/stale_repo_test.go` (the two queries and
`SKIP LOCKED` against a holder), `internal/adapter/publisher/timeout_test.go` (against PostgreSQL, and
three deterministic races that hold the first racer at a gate under the row lock and detect the
second with `pg_stat_activity`: a late answer behind the timeout, the timeout against an answer that
holds the order, two monitor replicas), `internal/adapter/worker/fulfilment_monitor_test.go`.

The product order cancel: `internal/usecase/cancel_test.go` (cancel and release, acknowledged order,
redelivery, completed and failed orders, unknown id, failures), `internal/adapter/handler/handler_test.go`
(`TestEvents_ProductOrderCancelled`: both results, `not_found`, permanent and retried failures),
`internal/adapter/publisher/cancel_test.go` (against PostgreSQL, and four deterministic races at the
row lock: the cancel against a late answer, against the answer that starts the activation and against the
timeout, in both orders for the timeout), `cmd/server/topology_test.go` (the queue, bindings and
dead-letter chain).
