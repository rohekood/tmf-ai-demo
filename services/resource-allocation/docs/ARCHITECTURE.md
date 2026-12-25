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
  Management is TMF685 (TMF691 is Federated ID), so the API here is a small read-only one under
  `/resourcePoolManagement/v1/` and does not claim conformance.

This is the **first slice**: allocate a port, a VLAN id or an ONT from a pool for an RFS, release it
on cancel, with a three-entry catalog. Hexagonal layout like the other Postgres services
(`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM, golang-migrate
migrations, the transactional outbox for publishing, a RabbitMQ consumer for the commands.

```
ex.domain.resource  cmd.resource.order.create -> q.resource.allocation -> allocate, order + outbox row (one tx)
                    cmd.resource.order.cancel -> q.resource.allocation -> release,  order + outbox row (one tx)
                    (dead letters: q.resource.allocation.dlx -> q.resource.allocation.dlq)
outbox relay        -> ex.domain.resource  evt.resource.order.completed | .failed | .cancelled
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
* **Rejected: the saga's `cmd.inventory.resource.reserve`** (answered by mock-inventory). It is
  keyed by cart, carries no resource type and no RFS, and has no stored order to cancel. Reusing it
  would keep the mock's shape. The saga is **not** switched in this slice: it still reserves through
  mock-inventory, and Order Decomposition's `cmd.service.order.create` has no consumer yet. Wiring
  the fulfilment flow to this service is `gap-025-resource-allocation-saga` (it depends on Service
  Ordering Management, which is the natural requester: one resource order per RFS service item).
* **Rejected: REST only** (a client call per RFS from the requester): it couples the requester's
  availability to this service and loses the answer event for a crashed caller.
* **Rejected: synchronous request/reply over RabbitMQ (RPC)**: a reply queue per caller for an
  answer that is also an event other components (assurance, inventory) will want.

## 2. Model (`internal/core/domain`)
* **Specification** (TMF634 `ResourceSpecification`): seeded `RS_PORT` (OLT access port, type
  `port`), `RS_VLAN` (service VLAN id, `vlan`), `RS_ONT` (optical network terminal, `ont`).
* **Pool**: the resources of one specification (`pool_items`), each free or held by an order item.
  Seeded with 8 ports (`OLT-01/1/1`..`8`), 8 VLAN ids (`100`..`107`) and 8 ONTs (`ONT-0001`..`8`).
  The oldest free resource is handed out first (`seq`), so a released resource is the next out.
* **Order** (`resource_orders`) with **items** (`resource_order_items`): states `completed` (every
  item holds a resource), `failed` (a pool had no free resource: the order holds nothing, every
  item is failed, the item that found its pool empty carries the reason) and `cancelled` (a
  completed order that gave its resources back; the items keep them as history). The only action
  is `add`: releasing is cancelling the order.
* Validation (`OrderRequest.Validate`): `externalId` 1-128 characters; 1-20 items; item ids unique
  in the order (the 1-based position when absent) and at most 64 characters; action `add` or empty;
  every specification must be in the catalog (checked by the use case).

## 3. Allocation and the no-double-allocation guarantee
`CreateOrder` runs in one transaction: insert the order and items (unless the external id exists),
allocate one resource per item, record the completed event. The allocation is one statement
(`repository.allocateSQL`):

```sql
UPDATE pool_items SET allocated_item_id = @item, allocated_at = @now
WHERE id = (SELECT id FROM pool_items WHERE resource_specification_id = @spec AND allocated_item_id IS NULL
            ORDER BY seq LIMIT 1 FOR UPDATE SKIP LOCKED)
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
  explicit retry is in `gap-025-resource-allocation-followups`); it is only ever stored for a pool
  that was empty for good, never because of a contender that rolled back.
* Tests: `adapter/publisher` holds the last port and VLAN in a multi-item racer that rolls back
  while a second request runs (it ends `completed`, no `failed` event), the racer that commits
  (`failed`), a truly exhausted pool (fast) and several requests around the racer;
  `adapter/repository` proves the wait, its timeout, the round bound and a real deadlock;
  `adapter/publisher/outbox_publisher_test.go` races 24 single-item orders for 8 ONTs (exactly
  8 complete, 8 distinct resources, 16 fail holding nothing), multi-item orders, one external id
  sent 8 times at once, and concurrent cancellations; `adapter/repository` races raw allocations
  and proves each constraint above by trying to violate it.

## 4. Release (cancel)
`cmd.resource.order.cancel` / `POST /cancelResourceOrder` name the order by `resourceOrder.id` (a
canonical UUID) or by the `resourceOrder.externalId` extension. The order row is locked
(`FOR UPDATE`), so two cancellations take turns; a `completed` order is cancelled, its resources
freed and `evt.resource.order.cancelled` recorded in the same transaction. Anything else (failed,
cancelled) holds nothing: it is returned unchanged and records no event, so cancelling is
idempotent. A cancellation command for an unknown order is logged and dropped (nothing is held for
it; a retry would create nothing); over REST it is a 404.

## 5. Events (`internal/adapter/publisher`, `adapter/worker`)
`evt.resource.order.completed|failed|cancelled` on `ex.domain.resource` through the transactional
outbox (the relay and pruner are the same as `services/appointment`'s, with
`RESOURCE_ALLOCATION_OUTBOX_RETENTION`, default 168h, for published rows). Payload
`{resourceOrder: {id, externalId, state, orderItem[{id, action, state, resource{id, name,
resourceSpecification{id}}}] ...}}`: opaque ids, the specification and the resource's name, no
customer data. Contract: `docs/interfaces/resource-allocation.json`, pinned by
`adapter/handler/contract_test.go`. No queue is bound to the three events yet (the consumer is
`gap-025-resource-allocation-saga`); the publisher is not mandatory, so an unrouted event is dropped
by the broker, as with `evt.appointment.booked`.

## 6. REST API (`internal/adapter/handler`)
Unauthenticated until `gap-025-resource-allocation-api-auth`, like the other first-slice services.

| Method and path | |
| :--- | :--- |
| `POST /tmf-api/resourceOrderingManagement/v4/resourceOrder` | allocate: 201 new (completed or failed), 200 stored order of that `externalId`, 400 invalid |
| `GET .../resourceOrder`, `GET .../resourceOrder/{id}` | `?externalId=&state=&offset=&limit=`; `X-Total-Count`; an `{id}` that is not a canonical lower-case UUID is a 404 before any lookup |
| `POST .../cancelResourceOrder` | release: 201 with the CancelResourceOrder; 404 unknown order, 400 invalid |
| `GET /tmf-api/resourceCatalogManagement/v4/resourceSpecification[/{id}]` | the catalog |
| `GET /tmf-api/resourcePoolManagement/v1/pool[/{id}]` | pools with `capacity {total, allocated, available}`; `{id}` is the specification id |

Probes on the same port: `/healthz` (liveness), `/readyz` and `/health` (database, broker connection,
consumer). Request bodies are capped at 1 MiB, unknown fields ignored. `X-User-ID` is the acting
user the audit trigger records (the system user for a command).

## 7. Persistence and operations
* Tables: `resource_specifications`, `pool_items`, `resource_orders`, `resource_order_items`,
  `outbox_events`; the first four have the audit trigger (`audit.logged_actions`, so who allocated
  which resource is recorded), the outbox does not. Migrations are embedded and applied at startup.
* Configuration: `DB_URL`, `RABBITMQ_URL` (required), `HTTP_PORT` (8080), the `DB_*` pool settings of
  `pkg/dbpool`, `RESOURCE_ALLOCATION_OUTBOX_RETENTION`.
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
Pool administration (the pools are seeded), the TMF652 `delete` action and partial cancellation,
Resource Inventory (TMF639: what is installed and in service), wiring into the saga or the
decomposition (`gap-025-resource-allocation-saga`), authentication, a chart.
