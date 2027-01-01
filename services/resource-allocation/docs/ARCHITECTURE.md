# Architecture: Resource Allocation Service

## Overview
Resource Allocation is the resource-domain step of the order-to-cash scope (`docs/ANALYSIS.md`
s.2.5, `docs/ANALYSIS_BROADBAND.md` s.5.2; owner answer D to Q1 on `gap-025-order-to-cash-scope`).
One service hosts three ODA components, because they are three views of the same small model:

* **Resource Ordering Management** (TMF652): the resource order that asks for resources and the
  cancellation that gives them back.
* **Resource Catalog Management** (TMF634): the resource specifications (what kinds of resource
  exist).
* **Resource Pool Management**: the stock of each specification and what is left of it.
  `docs/ANALYSIS.md` used to name it TMF691 (corrected); the TM Forum's number for Resource Pool
  Management is TMF685 (TMF691 is Federated ID), so the API here is a small one under
  `/resourcePoolManagement/v1/` (capacity read, plus the administration of section 9: add and
  retire resources) and does not claim conformance.

This is the **first slice**: allocate a port, a VLAN id or an ONT from a pool for an RFS, release it
on cancel, with a three-entry catalog. The pools are the **network inventory of record's**, an
external OSS system in production: the service reaches them through the port `ports.Inventory`
(section 12), and its own pool tables are the stand-in for tests and staging. Hexagonal layout like the other Postgres services
(`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM, golang-migrate
migrations, the transactional outbox for publishing, a RabbitMQ consumer for the commands.

```
ex.domain.resource  cmd.resource.order.create -> q.resource.allocation -> allocate, order + outbox row (one tx)
                    cmd.resource.order.cancel -> q.resource.allocation -> release,  order + outbox row (one tx)
                    (dead letters: q.resource.allocation.dlx -> q.resource.allocation.dlq)
outbox relay        -> ex.domain.resource  evt.resource.order.completed | .failed | .cancelled
ex.domain.order     cmd.inventory.resource.reserve | .release -> q.resource.checkout -> capacity check (no hold)
                    -> ex.domain.order  evt.inventory.resource.reserved | .failed | .released   (section 10)
REST                POST /resourceOrder, POST /cancelResourceOrder (the same use cases, synchronously)
```

## 1. How allocation is requested (decision)
A **TMF652 ResourceOrder carried by a command on RabbitMQ**: `cmd.resource.order.create` with the
order (`externalId`, `orderItem[]` each naming a `resourceSpecification`), answered by an event
(`evt.resource.order.completed` or `.failed`), and `cmd.resource.order.cancel` to release. The
same use cases are reachable over REST (`POST /resourceOrder`) for operators and tests.

* **Why a command and an event.** Every other fulfilment hop is asynchronous on `ex.domain.*`
  (decomposition's `cmd.service.order.create`, the payment commands, the outbox events): an
  allocation request has no caller waiting on an HTTP response, must survive a restart of either
  side, and its answer drives what happens next (activate on completed, compensate on failed). The
  command is the TMF652 `ResourceOrder` itself, so a REST client and a producer send the same body.
* **Idempotent on `externalId`**: the requester's id of the order (an RFS or service order item
  id). One order per external id (unique key), so a redelivered or duplicated command allocates and
  answers nothing again.
* **Rejected: the saga's `cmd.inventory.resource.reserve`** (answered by the retired mock-inventory). It is
  keyed by cart, carries no resource type and no RFS, and has no stored order to cancel. Reusing it
  would keep the mock's shape. **The requester is Service Ordering Management**
  (`gap-025-resource-allocation-saga`, `services/service-ordering/docs/ARCHITECTURE.md` s.9): one
  resource order per RFS item of a service order, `externalId = <service order id>:<item id>`, sent
  when the service order is stored, and its `evt.resource.order.completed|failed` answer completes or
  fails the service order (a failure releases the others with `cmd.resource.order.cancel`). The
  checkout saga is **not** a requester: its `cmd.inventory.resource.reserve` is a capacity check
  answered by this service (section 10), because no RFS exists at checkout.
* **Rejected: REST only** (a client call per RFS from the requester): it couples the requester's
  availability to this service and loses the answer event for a crashed caller.
* **Rejected: synchronous request/reply over RabbitMQ (RPC)**: a reply queue per caller for an
  answer that is also an event other components (assurance, inventory) will want.

## 2. Model (`internal/core/domain`)
* **Specification** (TMF634 `ResourceSpecification`): seeded `RS_PORT` (OLT access port, type
  `port`), `RS_VLAN` (service VLAN id, `vlan`), `RS_ONT` (optical network terminal, `ont`).
* **Pool**: the resources of one specification, which the network inventory holds (section 12). The
  stand-in keeps them in `pool_items`, each free or held by an order item. The migrations seed none:
  the fixture stock is 8 ports (`OLT-01/1/1`..`8`), 8 VLAN ids (`100`..`107`) and 8 ONTs
  (`ONT-0001`..`8`), loaded when `RESOURCE_STANDIN_SEED_POOLS=true` and the stock is empty (databases
  that ran the old migration keep their rows); the administration (section 9) adds and retires
  resources, on the stand-in. The oldest free resource is handed out
  first (`seq`), so a released resource is the next out. A **retired** resource (`retired_at`) is
  out of service and never handed out.
* **Order** (`resource_orders`) with **items** (`resource_order_items`): states `completed` (every
  item holds a resource), `failed` (a pool had no free resource: the order holds nothing, every
  item is failed, the item that found its pool empty carries the reason) and `cancelled` (a
  completed order that gave all its resources back; the items keep them as history). An item is
  `completed` (holds its resource), `failed` or `cancelled` (gave its resource back, with
  `cancelledAt` and `cancellationReason`). An order is `completed` while at least one item is
  `completed`, so a completed order may carry cancelled items (section 4). Creating an order
  knows one action, `add`; `delete` is the release of an item (section 4).
* Validation (`OrderRequest.Validate`): `externalId` 1-128 characters; 1-20 items; item ids unique
  in the order (the 1-based position when absent) and at most 64 characters; action `add` or empty;
  every specification must be in the catalog (checked by the use case).

## 3. Allocation and the no-double-allocation guarantee
`CreateOrder` runs in one transaction: insert the order and items (unless the external id exists),
reserve one resource per item in the network inventory and keep the answer on the item
(`Repository.SaveAllocation`), record the completed event (section 12 for what that means with an
external inventory). This section is how the **stand-in** inventory reserves. Its reservation is one
statement (`repository.allocateSQL`):

```sql
UPDATE pool_items SET allocated_item_id = @item, allocated_at = @now
WHERE id = (SELECT id FROM pool_items WHERE resource_specification_id = @spec AND allocated_item_id IS NULL
            AND retired_at IS NULL ORDER BY seq LIMIT 1 FOR UPDATE SKIP LOCKED)
RETURNING id, value
```

* `FOR UPDATE SKIP LOCKED`: concurrent allocations (several requests, several replicas) lock and
  take different resources instead of waiting for, or choosing, the same one. A row that a
  committed allocation took meanwhile fails the re-check once locked and is passed over.
* **The database refuses a double allocation even if the statement were bypassed**: the unique
  index `pool_items_allocated_item_key` (a resource is held by one item, an item holds one
  resource), the unique partial index `resource_order_items_live_pool_item_key` (at most one
  `completed` item ever names a pool resource) and the `pool_items_allocation_check` constraint
  (`allocated_item_id` and `allocated_at` are both set or both null).
* **No false exhaustion (decision, `gap-025-resource-allocation-exhaustion-retry`).** `SKIP LOCKED`
  finds nothing both when a pool is empty and when its free-looking resources are locked by
  transactions that may still roll back. `Repo.Allocate` tells them apart: when the statement returns
  no row it counts the rows a plain read sees as free (`allocated_item_id IS NULL`, locked or not).
  None: `ErrPoolExhausted`, at once (two cheap statements, no waiting). Some: it waits for the oldest
  of them with a plain `FOR UPDATE ... LIMIT 1` (`lock_timeout` 10s, or less when the context's deadline is
  nearer; put back to its previous value after the wait, so the rest of the transaction is not
  bound by it), then tries again: the holder
  rolled back (the row is free and taken), or committed (the row is taken, the pool really is
  emptier). At most 5 rounds, then `ErrAllocationContended`. A pool that is truly empty never waits
  on another pool's contenders. Rejected: letting a failed `externalId` be re-requested (the saga
  would have to guess which failures are false, and a failed order would stay a durable event for a
  request that could have been served) and one blind retry after a sleep (no bound on how long a
  contender lives).
* **Migration 000004 down puts retired resources back in service**: it drops `retired_at`, so every
  retired resource is a free one again (the rows are kept).
* **Retired resources and the wait.** `retired_at IS NULL` is part of all three statements (the
  allocation, the free-looking count and the wait), so a retired resource is never taken and is not
  waited for. A resource that a transaction holds locked while it retires it (or allocates it) is
  waited for as any contender; once that transaction commits the retirement the next round finds it
  retired and the pool exhausted, and if it rolls back the resource is free and is taken. A pool
  whose only free-looking rows are retired is exhausted at once.
* **Deadlocks.** Two orders that each hold one of the last resources and wait for the other's
  deadlock; Postgres picks a victim (`40P01`), and a wait over `lock_timeout` is `55P03`. Both become
  `ErrAllocationContended`, which is no verdict on the pool: `CreateOrder` runs the whole allocation
  transaction again (at most 3 attempts, each from a fresh order) and, if it still loses, returns the
  error, so the command is retried and no `failed` order is stored. The survivor of a deadlock gets
  the victim's freed resources.
* **What callers see of `ErrAllocationContended`** (no `failed` order is ever stored for it, and
  nothing is dropped):
  * *Time bound.* All attempts of one `CreateOrder` share a budget (`usecase.DefaultContentionBudget`,
    20s, `WithContentionBudget`): the budget is the context of the allocation transactions, so a wait
    never outlives it (the repository bounds `lock_timeout` by the context deadline) and no further
    attempt starts once it is spent; that ends as `ErrAllocationContended`. Without it the worst case
    (10s x 5 rounds x 3 attempts) would be 150s. Per attempt (one consumer invocation), 20s sits below the
    30s per-message timeout of the command consumer (`WithMessageTimeout(30s)`, `cmd/server/main.go`;
    `pkg/rabbitmq` gives every invocation a fresh 30s context), leaving time to roll back and return
    the error. Both bounds restart on each consumer re-attempt (see "Head-of-line blocking"). A budget is a code default, not an environment setting: nothing needed tuning, and a
    setting is one more way to exceed the consumer timeout. Rejected: only per-statement constants.
  * *RabbitMQ (`cmd.resource.order.create`).* The handler returns the error, which the consumer
    treats as transient: 3 re-attempts with 0.5s doubling backoff, then dead-letter to
    `q.resource.allocation.dlq`. Never acked-and-dropped, never a false `failed`. The command is
    idempotent per `externalId`, so a re-attempt after contention (or an operator's replay from the
    DLQ) is safe.
  * *REST (`POST /tmf-api/resourceOrderingManagement/v4/resourceOrder`).* `503 Service Unavailable` with
    `Retry-After: 1` and error code `contended` (the cause is logged, not sent); the same request may
    be repeated.
  * *Head-of-line blocking.* A consumer handler that waits holds one of the replica's prefetched
    (10) unacked deliveries, and neither the 20s budget nor the 30s timeout bounds the whole delivery:
    `pkg/rabbitmq` `process()` runs the handler under `Retry` (3 re-attempts, 0.5s, 1s, 2s backoff),
    each re-attempt with a fresh 30s context and each `CreateOrder` with a fresh 20s budget, and the
    message stays unacked throughout. The worst case for one contended delivery is therefore
    4 x 20s + 3.5s = 83.5s before it is dead-lettered (the service sets no dead-letter hook). Deliveries
    are handled one at a time, so the others sit unacked on that replica for that long, and other
    replicas cannot take them. Waits only happen for a pool whose last resources are locked by a
    concurrent transaction, which is rare and short in practice (the contender ends in milliseconds),
    so a delivery rarely contends on more than one attempt.
* **All or nothing.** A pool with no free resource returns `ErrPoolExhausted`; the transaction rolls
  back every allocation already made for the order, and a second transaction stores the order as
  `failed` with `evt.resource.order.failed`. A database failure is no failed order: the error
  is returned and the command is retried.
* **Duplicates.** `INSERT ... ON CONFLICT DO NOTHING` on `external_id`: a concurrent duplicate waits
  for the first transaction, then finds the stored order and changes nothing (the caller gets it
  back, REST 200). A failed order stays failed for its external id: retry with a new one (an
  explicit retry of the same id was considered and rejected, section 9); it is only ever stored for a pool
  that was empty for good, never because of a contender that rolled back.
* Tests: `adapter/publisher` holds the last port and VLAN in a multi-item racer that rolls back
  while a second request runs (it ends `completed`, no `failed` event), the racer that commits
  (`failed`), a truly exhausted pool (fast) and several requests around the racer;
  `adapter/repository` proves the wait, its timeout, the round bound and a real deadlock;
  `adapter/publisher/outbox_publisher_test.go` races 24 single-item orders for 8 ONTs (exactly
  8 complete, 8 distinct resources, 16 fail holding nothing), multi-item orders, one external id
  sent 8 times at once, and concurrent cancellations; `adapter/repository` races raw allocations
  and proves each constraint above by trying to violate it.

## 4. Release (cancel) and the delete action (`gap-025-resource-allocation-delete-action`)
The cancellation gives the keys of the items it releases back to the inventory (`Inventory.Release`,
idempotent) and then stores the release (`Repository.StoreRelease`); the stand-in frees the pool
rows in the same transaction.
`cmd.resource.order.cancel` / `POST /cancelResourceOrder` name the order by `resourceOrder.id` (a
canonical UUID) or by the `resourceOrder.externalId` extension, and optionally the items to give
back: `orderItem: [{id, action: "delete"}]` (the requester's item ids; the action is `delete` or
empty). No item named is the whole order.

* **Decision: the TMF652 `delete` action is a cancellation naming items, not an item of a new
  order.** TMF652 expresses a removal as an order item with action `delete` that references an
  existing resource. Here the requester knows the order and the item it created (Service Ordering
  keeps `externalId` and item id), not a pool resource id, and a new order would need its own unique
  `externalId`, would carry items without a specification and would still have to point at the
  order it releases from. Rejected for those reasons; an `OrderRequest` with action `delete` stays
  invalid (400, dead letter). The item keeps `action: add` (what it was ordered with); `delete` is
  only in the request and in the REST answer.
* **State machine.** Item: `completed` -> `cancelled` (once; `failed` and `cancelled` are final).
  Order: `completed` while an item is `completed`; releasing the last completed item makes the
  order `cancelled` (`cancelledAt`, `cancellationReason` of that release), so releasing every item
  one by one is the cancellation of the order. A `failed` or `cancelled` order releases nothing.
* **Idempotency and concurrency.** The order row is locked (`FOR UPDATE`) before the items are
  read, so a cancellation of the order and the deletion of one of its items take turns, as do two
  deletions: the second finds the item `cancelled` and releases nothing (no inventory call, no
  event, the order returned as it is). A request that names a mix of live and released items
  releases only the live ones. An item the order does not have is `ErrNotFound` and nothing is
  released (all or nothing: 404 over REST; the command is logged and dropped, as for an unknown
  order). `StoreRelease` updates an item only `WHERE state = 'completed'` and refuses the write
  (`ErrConflict`) when a row was not updated, so even with the lock bypassed a resource is not
  counted as released twice; the stand-in's `Release` frees by `allocated_item_id = <item key>`, so
  a late release never frees a resource that was handed to another order meanwhile.
* **Event: still `evt.resource.order.cancelled`, one per request, listing only the items this
  request released.** `resourceOrder.state` is the order's state after (`completed` for a partial
  release, `cancelled` for the last), `cancellationReason` and `cancellationDate` are those of this
  release, each listed item has `state: cancelled`, `action: add` (as ordered), its resource, and
  its own `cancellationReason`/`cancellationDate`. Rejected: a new routing key (an
  `evt.resource.order.item.released` needs a binding in `scripts/rabbitmq/definitions.json`, and
  every consumer test pins the bindings), and one event per item (more messages for no gain).
  Backward compatible for the consumers: Service Ordering does not consume cancelled events; Resource
  Inventory retired every resource of the order on one, so `ReleaseResources` now retires only the
  items the event lists (an event listing none still retires the whole order, as before). Deploy
  Resource Inventory before Resource Allocation: an older Resource Inventory would retire the whole
  order on a partial event. A whole-order cancellation after partial releases lists only the items
  it released now.
* **Database.** Migration 000006 adds `resource_order_items.cancelled_at` (nullable) and
  `cancellation_reason` (default `''`), backfilled for the items of cancelled orders from the order
  (a precheck stops the migration if an item is cancelled in an order that is not). The check and
  unique constraints stay as they were: the live pool-item unique index only names `completed` items
  and `ReleaseResources` unlinks a released item, so a released resource can be handed out at once.
  Migrations 000007 and 000008 are the contract step: `CHECK ((state = 'cancelled') = (cancelled_at
  IS NOT NULL))` (`resource_order_items_cancelled_at_check`), added `NOT VALID` in 000007 and
  validated in 000008 (which first gives an item that a previous-release pod cancelled without a date
  the date its order was cancelled), each with `SET LOCAL lock_timeout = '5s'`. **Every image built
  before #943 violates it**: the previous release cancels the items of an order with
  `UPDATE ... SET state = 'cancelled'` and no date (no `resource-allocation-v*` tag existed when this
  was written, so the images are the `latest` ones built from `main`). From 000007 on such a pod
  fails the cancellation of an order (its transaction is rolled back, the command is retried and
  dead-lettered), and an image older than 000006 cannot start on the database at all (MIGRATIONS.md
  s.1). So 000007 ships only once the delete-action release (000006) is on every replica and no
  rollback to an older image is wanted (MIGRATIONS.md s.3, N+2). Rolling back to an image that embeds
  000006 only is safe for the schema (it knows the column and writes the date) and the constraint
  stays. No resource-allocation image older than #943 was ever released (no `resource-allocation-v*`
  tag, not deployed via gitops), so 000007 and 000008 may ship with the first release that carries
  000006; the N+2 rule applies from the first deployed tag on.
* **Deploy order: Resource Inventory before Resource Allocation** (also `docs/RELEASING.md`, section
  5). An older Resource Inventory retires the whole order on a partial `evt.resource.order.cancelled`;
  the delete-action release of Resource Inventory (which retires only the items the event lists) must
  be running before Resource Allocation starts sending partial events.
* A `completed` order that has cancelled items is completed in the TMF652 sense (it still holds
  resources); over REST each item shows its `state` and, extensions, `cancellationReason` and
  `cancellationDate`.

A cancellation command for an unknown order is logged and dropped (nothing is held for it; a retry
would create nothing); over REST it is a 404.

## 5. Events (`internal/adapter/publisher`, `adapter/worker`)
`evt.resource.order.completed|failed|cancelled` on `ex.domain.resource` through the transactional
outbox (the relay and pruner are the same as `services/appointment`'s, with
`RESOURCE_ALLOCATION_OUTBOX_RETENTION`, default 168h, for published rows). Payload
`{resourceOrder: {id, externalId, state, orderItem[{id, action, state, resource{id, name,
resourceSpecification{id}}}] ...}}`: opaque ids, the specification and the resource's name, no
customer data. Contract: `docs/interfaces/resource-allocation.json`, pinned by
`adapter/handler/contract_test.go`. The completed and failed events are consumed by Service Ordering (`q.service.ordering.resource`) and the completed and cancelled ones by Resource Inventory (`q.resource.inventory`; a cancelled event lists only the items that release gave back, section 4); the publisher is not mandatory, so an unrouted event is dropped
by the broker, as with `evt.appointment.booked`.

## 6. REST API (`internal/adapter/handler`)
Authenticated and authorised (`gap-025-resource-allocation-api-auth`, `pkg/apiauth`,
`docs/architecture/API_AUTH.md`). The service does not start without `AUTH_ISSUER_URL` and
`AUTH_AUDIENCE` (checked before the database is opened). Only the exact `GET /healthz`, `/readyz` and
`/health` are open; every other path, an unknown one and a wrong method on a probe included, is a
`401` without a valid bearer token (`WWW-Authenticate: Bearer`), so an unknown path is not a map of the
API. Each route needs one scope, checked before the path, query string or body is read (`403`,
`WWW-Authenticate: Bearer ... error="insufficient_scope", scope="..."`). There is no customer variant:
the pools, their resources and the orders belong to the network and to fulfilment, not to a customer, so
every scope is an `:any` scope.

| Scope | Routes | Held by |
| :--- | :--- | :--- |
| `resourceorder:create:any` | `POST .../resourceOrder` | the fulfilment service identity, operators |
| `resourceorder:cancel:any` | `POST .../cancelResourceOrder` | the fulfilment service identity, operators |
| `resourceorder:read:any` | `GET .../resourceOrder[/{id}]` | operators |
| `resourcespecification:read:any` | `GET .../resourceSpecification[/{id}]` | operators |
| `resourcepool:read:any` | `GET .../pool[/{id}]`, `GET .../pool/{id}/resource` (the administration list, retired resources included) | operators; no service credential |
| `resourcepool:manage:any` | `POST .../pool/{id}/resource` (add), `POST .../retire` | operators only, never a service credential (retiring drains a pool): the fulfilment identity gets `403` on add, retire and the administration list |

The audit user of a change is the token's `sub` (the fulfilment service's client id, or the operator),
never `X-User-ID`, which is ignored. The consumers of the broker commands (`cmd.resource.order.*`,
the checkout hold, the capacity query) are not behind the REST token: they act as the system user, and
no service calls this REST API (fulfilment requests allocation over RabbitMQ; the e2e test posts with a
token of the in-process issuer). A future HTTP caller uses `apiauth.ClientCredentials`.
`gap-025-resource-allocation-admin-api-auth` still owns the verification of the pool administration
audit trail and its interface documentation.

| Method and path | |
| :--- | :--- |
| `POST /tmf-api/resourceOrderingManagement/v4/resourceOrder` | allocate: 201 new (completed or failed), 200 stored order of that `externalId`, 400 invalid |
| `GET .../resourceOrder`, `GET .../resourceOrder/{id}` | `?externalId=&state=&offset=&limit=`; `X-Total-Count`; an `{id}` that is not a canonical lower-case UUID is a 404 before any lookup |
| `POST .../cancelResourceOrder` | release: 201 with the CancelResourceOrder; 404 unknown order, 400 invalid |
| `GET /tmf-api/resourceCatalogManagement/v4/resourceSpecification[/{id}]` | the catalog |
| `GET /tmf-api/resourcePoolManagement/v1/pool[/{id}]` | pools with `capacity {total, allocated, available, retired, low}`; `{id}` is the specification id |
| `GET .../pool/{id}/resource` | administration: the pool's resources, retired ones included: `?state=free\|allocated\|retired&offset=&limit=`, `X-Total-Count` |
| `POST .../pool/{id}/resource` | administration: add `{name}`: 201, 409 already in service, 404 unknown pool, 400 invalid name |
| `POST .../pool/{id}/resource/{resourceId}/retire` | administration: retire: 200, idempotent, 404 unknown (a `resourceId` that is not a canonical UUID is a 404 before any lookup) |

The three administration routes are the stand-in's: with a network inventory that does not offer the pool administration they answer `501 notSupported` (section 12).

Probes on the same port: `/healthz` (liveness), `/readyz` and `/health` (database, broker connection,
consumer). Request bodies are capped at 1 MiB, unknown fields ignored. The acting user the audit
trigger records is the token's subject (the system user for a command).

## 7. Persistence and operations
* Pool administration writes (add, retire) run in the same transaction manager as the orders, so the
  audit trigger records the acting user (the token's subject) of each retirement in `audit.logged_actions`
  (`pool_items`, action `U`, `new_data.retired_at`), not the database role (proved over the real service by `TestRun_AuthenticatesAndAuthorisesTheAPI`); nothing in the pool is ever deleted.
* Tables: `resource_specifications`, `pool_items` (the stand-in's stock), `resource_orders`,
  `resource_order_items` (with `resource_ref` and `resource_value`, the resource the inventory
  reserved, migration 000005), `outbox_events`; the first four have the audit trigger (`audit.logged_actions`, so who allocated
  which resource is recorded), the outbox does not. Migrations are embedded and applied at startup.
* Configuration: `DB_URL`, `RABBITMQ_URL`, `AUTH_ISSUER_URL`, `AUTH_AUDIENCE` (required; `CUSTOMER_ID_CLAIM_KEY` is unused here), `HTTP_PORT` (8080), the `DB_*` pool settings of
  `pkg/dbpool`, `RESOURCE_ALLOCATION_OUTBOX_RETENTION`, and the network inventory adapter
  (section 12): `RESOURCE_INVENTORY_PROVIDER`, `APP_ENV` with `RESOURCE_INVENTORY_ALLOW_STANDIN`,
  `RESOURCE_INVENTORY_TIMEOUT`, `RESOURCE_STANDIN_SEED_POOLS`.
* Compose: port 8095 (`RESOURCE_ALLOCATION_PORT`), database `tmf_resource_allocation_db` from
  `scripts/db-init.sql`. Chart and gitops mirror of the topology: `gap-025-resource-allocation-chart`.
* Contention: a request may wait up to `lock_timeout` (10s per wait, 20s per `CreateOrder` call across its attempts; the consumer re-attempts the call, so up to 83.5s per delivery, section 3) for a
  concurrent allocation of the same pool that holds its last free resource; there is no setting for
  it. When the budget is spent the command is retried by the consumer (3 re-attempts, then
  `q.resource.allocation.dlq`) and REST answers 503 with `Retry-After` (section 3, "What callers see
  of `ErrAllocationContended`"). Watch the DLQ and the log line "allocation contended" for it. Under pool pressure with
  multi-item orders, a deadlock victim is retried by `CreateOrder` (log line "allocation contended,
  retrying the order"), so it shows as latency, not as a failed order (section 3).

## 8. Not in this slice
Resource Inventory (TMF639: what is installed and in service) is its own service, `services/resource-inventory` (`gap-025-resource-inventory`), fed by this service's `evt.resource.order.completed` and `.cancelled`; the
TMF652 `delete` action and partial cancellation are done (section 4, `gap-025-resource-allocation-delete-action`); wiring
into the saga or the decomposition (`gap-025-resource-allocation-saga`); the AUTH_* chart env
(`gap-025-resource-allocation-api-auth-chart-env`); a chart (`gap-025-resource-allocation-chart`); the switch of
the outbox relay copy to `pkg/outbox` (`gap-025-resource-allocation-outbox-relay-switch`, after
`gap-025-outbox-relay-extraction`, which does not list this service among its eight).

## 9. Pool administration, capacity alert, explicit retry (`gap-025-resource-allocation-followups`)
Scope decision: of the five open points, the pool administration (1), the capacity alert and the
decision on the explicit retry (4) are done here; the delete action and partial cancellation (2) and
the Resource Inventory (5) are large (state machine and event payloads; a new bounded context) and
are their own tasks; (3) was done in `gap-025-resource-allocation-exhaustion-retry`.

* **Add and retire, never delete.** `POST .../pool/{id}/resource` adds a resource (`{name}`: a port
  name, VLAN id or ONT serial, 1-128 characters, trimmed, no control characters). `POST
  .../resource/{resourceId}/retire` sets `retired_at`. The row stays: order items name pool
  resources as history (foreign key) and the audit trail keeps who changed what. Rejected: `DELETE`
  (it would have to refuse every resource an order ever held, and loses the history) and a
  `retired` flag in a separate table (a second place the allocation statement must join).
* **A retired resource is never handed out**, by the allocation, the free-looking count or the wait
  for a contender (section 3). Retiring a resource an order holds is allowed (a port fails while in
  use): the order keeps it until cancelled, after which it stays retired. A held, retired resource
  is in `retired`, not in `total` or `allocated`, so `available = total - allocated` stays what
  can still be handed out. Rejected: refusing to retire a held resource (the operator cannot take
  a failing port out of the stock while the customer is on it) and counting retired ones in total
  (available would lie).
* **Adding a retired value puts that resource back in service** (same id, same `seq`) instead of
  a 409, because `(specification, value)` is unique: a repaired port is the same port. A value in
  service is a 409.
* **Capacity alert.** A pool is *low* when its free resources are at most
  `domain.LowCapacityPercent` (20%) of the resources in service, an empty pool included. It is
  reported two ways: `capacity.low` in the pool API, and a `resource pool low` warning (fields
  `specification`, `total`, `allocated`, `available`, `thresholdPercent`) logged after every
  committed allocation or retirement that leaves a pool low, once per pool per request, so a log
  alert on that message works until stock is added (the first occurrence is the alert). The check is
  one pool read after the commit and never fails the request (a pool that cannot be read is logged
  at debug level). The threshold is a code constant, not an environment setting, for the reason the
  contention budget is (one more knob nobody tuned). Rejected: a Prometheus metric (no service of
  the workspace but customer and party management exposes one, and this service has no metrics
  endpoint; a gauge would be the first, to be added with the chart's monitoring) and an alert event
  on RabbitMQ (no consumer).
* **Explicit retry of a failed `externalId`: rejected.** A re-request of a failed external id would
  have to replace the stored failed order and its already published `evt.resource.order.failed`,
  so the same id would answer failed and then completed (a consumer that keyed on the first answer
  is wrong, and the order's own history is rewritten). The requester already has the way to retry:
  a new `externalId`, as the interface contract says; with stock added (or a retired resource put
  back) that order is served. Idempotency per `externalId` stays absolute: one id, one order, one
  event. Rejected variants: a retry only after stock was added (needs a "stock changed since"
  stamp and still rewrites history), and a `retryOf` link on a new order (the new external id
  already carries the correlation the requester needs).

## 10. Checkout capacity hold (decision, `gap-025-checkout-capacity-hold`)
The checkout saga's INVENTORY step (`cmd.inventory.resource.reserve`, `.release`,
`docs/interfaces/inventory.json`, `docs/design/04_order_capture_saga.md` s.2a) was answered by
`mock-inventory`, which held nothing and always succeeded: an order passed checkout and payment with
empty pools and failed at allocation (a paid order without service). This service now answers it.

**Decision: (a) a capacity check, not (b) a soft hold.**

* **What it does.** A second consumer, `q.resource.checkout` (bound to `ex.domain.order` for the two
  commands, dead-letter chain `q.resource.checkout.dlx`/`.dlq`, scripts/rabbitmq/definitions.json),
  runs `Service.CheckCapacity`: one `Inventory.Pools` read, judged by `domain.CheckCapacity` against
  `domain.CheckoutPlan` (`RS_PORT`, `RS_VLAN`, `RS_ONT`, the resource plan of an access service that
  Service Ordering mirrors: one free resource of each). Every pool stocked: `evt.inventory.resource.reserved
  {orderId: sagaId}`. A pool with no free resource (or no pool): `evt.inventory.resource.failed
  {orderId, reason: InsufficientCapacity, resourceSpecifications}`, so pocv ends the saga `FAILED`
  (`INVENTORY_UNAVAILABLE`) before payment. `cmd.inventory.resource.release`: always confirmed with
  `evt.inventory.resource.released {sagaId}`, a repeat or an unknown saga included (nothing is held).
  Replies are published on `ex.domain.order` (confirmed publish, the service's publisher), not through
  the outbox: the check keeps no state of its own to commit with an event.
* **Never waits on a contended pool (the 83.5s of section 3).** The read is a plain aggregate (no
  `FOR UPDATE`, no `SKIP LOCKED` wait, no `lock_timeout`): under MVCC a transaction that holds the last
  free resource locked and uncommitted does not block it, the resource still counts as free until its
  holder commits. The answer takes milliseconds whatever the allocation path is doing, so it cannot
  time the saga step out because of a contended pool. Proven by
  `repository.TestListPools_DoesNotWaitForAContendedPool` (a held lock and a bounded context; a
  lock-taking read makes it fail).
* **Saga step timeout and late reply (`04_order_capture_saga.md` s.4.4).** The step is bounded by the
  consumer's 30s message timeout and the saga's `SAGA_TIMEOUT` (5 minutes). A provider that is down
  past it is handled by the existing timeout: release queued (confirmed here, a no-op), a late
  `reserved` covered by that release and ignored, a late `failed` harmless. No compensation is added
  because nothing is held.
* **Idempotency by `sagaId`.** The verdict is a pure function of the pools and every reply carries the
  `sagaId`. A redelivered reserve is answered again (the saga ignores a reply for a step it left, s.5); a
  verdict that changes between two deliveries (stock moved) can only matter to a saga still at
  INVENTORY, which takes the answer it sees first. A command whose `sagaId` is not a uuid is
  dead-lettered (`rabbitmq.Permanent`); a failed pool read or publish is returned and retried (3
  re-attempts, then `q.resource.checkout.dlq`), the saga timeout covering the rest.
* **The cart does not know its RFS.** The command carries offerings and quantities; the RFS are derived
  later by Order Decomposition from the service catalog. The check is therefore offering-agnostic: the
  same one free resource of each pool for every cart (a cart without an access service is refused too
  when a pool is empty, and a cart with several access lines needs only one free resource to pass).
  The real per-RFS demand is checked by the allocation after checkout, which stays the authority.
* **Overbooking is accepted.** Nothing is held between the check and the allocation, so two checkouts can
  pass for the last resource. The later one's service order fails at allocation (the fallout path of
  `gap-025-resource-allocation-saga`), as it did before; no resource is ever allocated twice (section 3).
  What changed is that a checkout against pools that are already empty is refused before payment.
* **Rejected: (b) a soft hold.** A held state in `pool_items` keyed by `sagaId`, consumed by the later
  allocation and released on timeout or on release: (1) the allocation is requested with `externalId
  = <service order id>:<item id>`, and no id links a saga to its service order's RFS items, so
  consuming a hold needs changes in pocv, Order Management, Order Decomposition and Service Ordering;
  (2) how many resources to hold is unknown at checkout (the RFS come later from the catalog); (3) a
  hold must expire, and payment plus fulfilment have no bound, so the window reopens on expiry; (4) it
  adds a state to the allocation statement and its no-double-allocation proof (section 3) and a
  sweeper for expired holds. It is the follow-up if the owner finds the accepted overbooking too much.
* **Topology (broker, compose, chart, gitops).** Queues and bindings come from definitions.json only
  (`q.resource.checkout`, `q.resource.checkout.dlq`, exchange `q.resource.checkout.dlx`, bindings
  `ex.domain.order` to `q.resource.checkout` for `cmd.inventory.resource.reserve` and `.release`);
  the compose service needed no new setting. **Chart and gitops (on hold, to do with
  `gap-025-resource-allocation-chart`)**: the service must be deployed wherever the checkout saga
  runs (no responder otherwise: the saga times out at INVENTORY), the broker definitions of the
  cluster must gain the three entries above (and the capacity entries of section 11).
* Tests: `domain.TestCheckCapacity`, `usecase.TestCheckCapacity*`, `handler/checkout_test.go`
  (granted, refused, redelivery, release idempotent, malformed, failures retried),
  `cmd/server` `TestRun_CheckoutCapacityHold` (real broker: granted, refused when the ONT pool is
  drained, granted after stock is added, release confirmed twice, malformed dead-lettered) and
  `TestDefinitionsBindTheCheckoutHold`, and `tests/e2e` `Test3b` (refused before payment through pocv).

## 11. Capacity query for qualification (decision, `gap-025-resource-inventory-followups`)
Qualification's `rabbitInventoryClient` asks `query.inventory.resource.capacity` on
`ex.domain.market` (RPC, direct reply-to) with `{locationId, resourceType, requestId}`, today always
`CABINET_BERLIN_05` / `OLT_PORT`, and reads `free` of the answer. `mock-inventory` answered a constant
100 free ports; this service now answers from its pools and `mock-inventory` is retired (compose
service, `cmd/mock-inventory`, `releases/charts/mock-inventory`, the umbrella sub-chart entry). The
real data is the allocation pool (stock), not `services/resource-inventory` (assignments).

* **A third consumer**, `q.resource.capacity` (bound to `ex.domain.market` for
  `query.inventory.resource.capacity` only, dead-letter chain `q.resource.capacity.dlx`/`.dlq`,
  `scripts/rabbitmq/definitions.json`). The handler (`handler/capacity.go`) replies to the delivery's
  reply-to with its correlation id (`PublishToQueue`, the way credit-check and customer-management
  answer RPCs) with `{total, used, reserved, free}`, the shape qualification already parses
  (`docs/interfaces/inventory.json`); qualification's code is unchanged.
* **Mapping (a deliberate simplification).** The pools have no location: a pool is every resource
  of one specification. So `locationId` is accepted and ignored, and `resourceType` maps to a
  specification (`domain.SpecificationForResourceType`): `OLT_PORT` and `GPON_PORT` both to `RS_PORT`.
  Every cabinet therefore reads the same free-port count of the one access-port pool: when the pool is
  drained qualification reports no capacity everywhere, and a pool with free ports reports capacity
  for a cabinet that may physically have none. A real per-location answer needs a location on the
  pool resources (a pool per cabinet or a location attribute on a pool item), which the demo data and
  the order items do not carry.
* **Answer.** `total` = resources in service (retired ones are not stock), `used` = held by an order
  item, `free` = `total - used`, `reserved` always 0 (the checkout check holds nothing, section 10).
  A resource type no pool serves, or a pool that does not exist, answers all zero (no capacity), not
  an error, so qualification reads it as not feasible rather than timing out.
* **Never waits.** One aggregate read, no lock (like the checkout check): a pool contended by an
  allocation is not waited for. The answer is a pure function of the pools, so a redelivery answers
  again. A pool read or publish that fails is retried; a payload that is not JSON, or a query with no
  reply-to or correlation id (nobody waits), is dead-lettered.
* **Gitops (on hold, with `gap-025-resource-allocation-chart`)**: the cluster broker definitions gain
  `q.resource.capacity`, its dlx/dlq and the `ex.domain.market` binding; the `mock-inventory` entries
  of `gap-028-mock-provider-gitops` are void.
* Tests: `domain.TestSpecificationForResourceType`, `TestCapacityOf`, `usecase.TestPoolCapacity*`,
  `handler/capacity_test.go`, `cmd/server` `TestRun_CapacityQueryIsAnsweredFromThePools` (real broker,
  the qualification RPC client: 8 free, 5 free after an order of 3 ports, 0 free when drained, 0 for an
  unknown type) and `TestDefinitionsBindTheCapacityQuery`.

## 12. Network inventory port (decision, `real-network-inventory-port`)
The pools used to be this service's own tables, seeded by a migration. In production the network
inventory of record is an **external OSS system**; this service is its client. The owner's rule
(2026-12-26): external systems sit behind a port with a documented provider contract, mocks only
for tests and staging. The contract is `docs/interfaces/external/network-inventory.md`; this section
is the design.

* **The port** (`internal/core/ports`): `Inventory` with `Pools`, `Pool` (reads, never waiting for
  a reservation in progress), `Reserve` (idempotent on a key: one resource of a specification) and
  `Release` (idempotent: the resources of keys). The optional `PoolAdmin` is the stand-in's add and
  retire; without it those use cases answer `domain.ErrNotSupported` and the routes 501. The use
  case (`usecase.Service`) takes the inventory in `New`; the repository keeps only the catalog and
  the orders.
* **The stand-in** (`internal/adapter/inventory/standin`) is the former pool logic: `Reserve` is
  `Repo.Allocate` (made idempotent on the item), `Release` is `Repo.ReleaseResources`, `Pools` and
  `Pool` are `ListPools`/`GetPool`. It is chosen by `RESOURCE_INVENTORY_PROVIDER` (default and only
  value `standin`, `cmd/server/inventory.go`), **refused with `APP_ENV=production` or `prod` unless
  `RESOURCE_INVENTORY_ALLOW_STANDIN=true`** (then a warning is logged at every start), and the choice
  is made before the database or the broker is opened. **`RESOURCE_STANDIN_SEED_POOLS=true` is
  refused with `APP_ENV=production` or `prod` even with `RESOURCE_INVENTORY_ALLOW_STANDIN=true`**
  (same check, same place; the appointment service's crew seed has the same rule). Rejected: choosing by build tag (the image
  would differ from the one tested) and a default of "no provider" (a bare `go run` and the e2e suite
  would not start).
* **Contract test** (`internal/core/ports/inventorycontract`): the rules of the contract as a check
  any adapter can run; the stand-in passes it against PostgreSQL, and an in-memory reference plus
  one broken adapter per rule prove that each rule is caught.
* **The reservation key is the item's UID, derived from the order's external id and the item's id**
  (`domain.ItemUID`, a name-based UUID). It used to be random per attempt. With an external
  inventory a reservation can outlive the transaction that rolls back (below); a stable key lets
  the retry of the command ask for the same reservation, which the inventory answers with the first
  one, and lets the provider reconcile by it. Rejected: a random key per attempt (a retry could not
  find, nor release, what the failed attempt reserved).
* **The order keeps what the inventory answered.** `resource_order_items.resource_ref` and
  `resource_value` (migration 000005, backfilled from `pool_items` for existing rows) hold the
  resource of each item, so reading an order, its events and its history never ask the inventory,
  and an external inventory's resources need no row in `pool_items`. `pool_item_id` stays as the
  stand-in's own link to its pool row (`ReleaseResources` clears it: the order's history is the two
  columns, and the unique index over live items must not name a resource that is free again).
* **The external call inside the database transaction (decision).** `Reserve` and `Release` are
  called inside the order's transaction, each under a deadline, as are the reads (`Pools`, `Pool`: the capacity check, the capacity query, the pool routes and the low-pool warning) (`usecase.DefaultInventoryTimeout`,
  10s, `RESOURCE_INVENTORY_TIMEOUT`) that stays inside the 20s allocation budget and the consumer's
  30s message timeout, so a hung provider cannot hold a connection and the order's locks for ever
  (it ends as `ErrAllocationContended` or a context error, and the command is retried). Rejected:
  reserving before the transaction (nothing would name the reservation if the commit failed, and the
  stand-in's pool row points at the order item) and a pending order completed by a worker (a new order
  state and a change of what `completed` means; to do when a real provider's latency needs it).
* **Partial failure (the gap, in full in the contract's section 5.3).** The stand-in commits with
  the order, so it has none. With an external inventory: a reservation made in a transaction that
  then rolls back stays held; the retry (same keys) finds it, so it is only orphaned when the
  command is dead-lettered and not replayed. An order that ends `failed` releases every item's key
  inside the transaction that stores the failed order (only the transaction that inserted it, so a
  concurrent completed order's reservations are never freed). A cancellation releases before it
  stores, so a failed commit is repaired by the command's retry. What is missing is a way to list the
  provider's reservations and reconcile them with `resource_orders`; `Reference` (the external id)
  is sent for it. Not built.
* **The pools are not seeded by a migration any more.** Migration 000001 no longer inserts the 24
  `pool_items` (the catalog entries stay: they are the platform's). The stand-in loads the fixture
  stock when `RESOURCE_STANDIN_SEED_POOLS=true` and **no pool has any resource** (`StandIn.Seed`), so
  an existing database (rows from the old migration, an operator's edits) is never touched or
  topped up, and a restart loads nothing twice. `tests/e2e` sets it, and docker compose defaults it to true so the default dev and smoke stack
  can reserve; a production-mode compose (`APP_ENV=production`) must set it to false, or the
  service refuses to start (compose cannot branch on `APP_ENV`). **An operator whose database ran the old
  migration 000001 keeps its 24 fixture rows** (a migration that has run is not run again; the seed
  option is not what put them there): when a real inventory is configured, check that no order item
  holds one, then retire or delete them by hand (the contract's section on the stand-in has the
  steps). A bare start
  has empty pools, in which every order fails with `no free resource` and the checkout capacity
  check refuses. Rejected: keeping the seed in a migration marked "demo" (it runs in production
  too) and seeding when a pool is *low* (it would hide the alert).
* **Callers.** Nothing outside the service changed: Service Ordering (`cmd.resource.order.create` and
  `.cancel`, `evt.resource.order.*`), the checkout saga (`cmd.inventory.resource.reserve`), qualification's
  capacity query, Resource Inventory (the events) and the REST pool API keep their contracts; the
  events still carry `resource.id` and `resource.name`, now read from the item's own columns. The
  pool administration routes answer 501 when the inventory offers none.
* Tests: `usecase` (the key, the saved answer, deadlines, the failed order's release, a concurrent
  winner's reservations kept, a hung inventory, no admin), `standin` (the contract against
  PostgreSQL, the seed), `inventorycontract` (every rule against a broken adapter), `repository`
  (idempotent `Allocate`, `ReleaseResources`, `SaveAllocation`, migration 000005 on a database that
  ran the old seed), `cmd/server` (the adapter choice, the production refusal before anything opens,
  the seed only on request and once).
