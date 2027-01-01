# Architecture: Resource Inventory Service

## Overview
Resource Inventory is the TMF639 "which resources are assigned, and in what state" component of
the order-to-cash scope (`docs/ANALYSIS.md` s.2.5, task `gap-025-resource-inventory`). First slice:
the resources Resource Allocation hands out (a port, a VLAN id, an ONT) become inventory resources
when a resource order completes and are retired when it is cancelled; they are served over a
read-only TMF639 REST API. Hexagonal layout like Service Inventory (`internal/core`,
`internal/usecase`, `internal/adapter`), PostgreSQL via GORM, golang-migrate migrations. It
publishes no events, so there is no outbox.

## 0. Placement, lifecycle and TMF639 subset (decisions, `gap-025-resource-inventory`)
* **Own service, not a component of `services/resource-allocation`.** Allocation answers "is a
  resource free, and give me one" and owns the pools and their no-double-allocation proof (its
  architecture s.3); inventory answers "which resource is assigned to what, in which state" and is
  fed by events. Separate databases keep the inventory's read load and its lifecycle (installation,
  activation, retirement, none of which allocation knows) off the allocation transaction, and follow
  the pattern of the other inventories (Product Inventory, Service Inventory: a consumer of the
  fulfilment events with its own read API). Rejected: a component inside resource-allocation (the
  same transaction could write the inventory row, but then the lifecycle states that arrive from
  field activation later would grow inside the service whose hot path is the allocation statement,
  and the "fed by `evt.resource.order.completed`" seam the task names would be internal and
  untested at the broker). The cost is one more deployable and eventual consistency (an inventory
  record appears milliseconds after the allocation), accepted: nothing reads the inventory in the
  allocation path.
* **Lifecycle.** `reserved` (recorded when the resource order completes) -> `installed` -> `inService`
  -> `retired`. The transitions are `reserved` -> `inService` (the service's activation passed,
  s.1a) and any state -> `retired` (the order was cancelled). `installed` is a valid state, filter
  value and source of the activation move, but nothing parks a resource there: Service Activation
  announces one event for "the network applied the configuration" and "the post-activation test
  passed" together (`evt.service.activation.completed`), so the resource passes through `installed`
  in the same step and is recorded `inService`. Rejected: `installed` on apply and `inService` on a
  passing test (two events, but the activation service publishes only the result, and an
  `installed` resource would be observable only for as long as the test runs, never as a state
  anything acts on). The state moves forward only: a retired resource is never revived, an
  in-service one is never moved back.
  `retired` means the inventory record of that allocation ended; it says nothing about the pool,
  where the resource is back in stock (Resource Allocation retiring a resource out of the pool is a
  different thing). A cancelled allocation's record is kept (state `retired`, `endOperatingDate`
  set), not deleted, as history.
* **TMF639 subset.** `GET /resource` (list with filters) and `GET /resource/{id}`: read only, no
  POST/PATCH/DELETE (resources exist only as the result of a resource order). Fields `id`, `href`,
  `name`, `resourceStatus`, `usageState`, `startOperatingDate`, `endOperatingDate`,
  `resourceSpecification`, `resourceCharacteristic`, `@type`, plus the extensions `lifecycleState`
  (authoritative; `resourceStatus` and `usageState` are derived: reserved -> reserved/idle, installed ->
  standby/idle, inService -> available/active, retired -> suspended/idle, because the TMF value sets
  have no `installed` or `retired`) and `resourceOrder` (the order item holding it). Not in the
  subset: relationships, `place`, `relatedParty` (the events carry no customer), notifications
  (`/hub`), `fields` selection, PATCH.
* **Capacity query: moved, not implemented here; since done in `gap-025-resource-inventory-followups`:
  Resource Allocation answers it from its pools (`services/resource-allocation/docs/ARCHITECTURE.md`
  s.11) and `mock-inventory` is retired.** The task also named replacing the capacity query
  of `mock-inventory`. That mock then only answered qualification's `query.inventory.resource.capacity`
  RPC (a constant 100 free ports; the checkout answer moved to Resource Allocation in
  `gap-025-checkout-capacity-hold`). The real data for "free ports" is the allocation pool, not this
  inventory (which records assignments, not stock), and qualification asks for `CABINET_BERLIN_05`
  `OLT_PORT` with no location model behind it. Answering it from the pools is a new RPC responder in
  Resource Allocation (queue, binding, reply handling) plus qualification contract work: more than a
  small switch, so it is `gap-025-resource-inventory-followups`.

## 1. Flow

```
ex.domain.resource  evt.resource.order.completed {resourceOrder: {id, externalId, orderItem[{id, action, resource{id, name, resourceSpecification{id}}}]}}
                    -> q.resource.inventory -> one Resource (state reserved) per "add" item
                    evt.resource.order.cancelled (same payload)
                    -> q.resource.inventory -> every Resource of the order retired
```

* **Idempotency**: `resources (resource_order_id, resource_order_item_id)` is unique. A redelivered
  event inserts nothing (`ON CONFLICT DO NOTHING`) and keeps the first delivery's resource ids; the
  wire is at-least-once. Only items with action `add` are recorded.
* **Cancel is idempotent and order independent.** The cancelled event carries the resources the items
  held (history), so the release first inserts them already `retired` (ignoring conflicts) and then
  retires the non-retired resources of the items the event lists (an order released one item at a time, the delete action of `gap-025-resource-allocation-delete-action`, keeps the others; an event that lists no item retires the whole order), in one transaction: a cancellation that overtakes its
  completion leaves retired resources that the late completion cannot revive (its insert conflicts),
  a repeat retires nothing (`state <> 'retired'`, so the first retirement time is kept), and another
  order's resources are never touched. Rejected: dropping a cancellation for an unknown order (a
  completion arriving later would then record resources of a cancelled order as reserved forever).
* **Check constraints** keep the table honest even if the code were bypassed: the four states only,
  and `retired_at` is set exactly when the state is `retired`.
* **Errors**: a message that can never succeed (not JSON, a `resourceOrder.id` that is not a UUID, an
  item without an id, an `add` item without its resource id or name) is dead-lettered
  (`rabbitmq.Permanent`) to `q.resource.inventory.dlq`; a database failure is retried by the consumer,
  then dead-lettered like any failure.
* `evt.resource.order.failed` is not bound: a failed order holds nothing.
* The writes are audited (`audit.logged_actions`) as the event's user (`X-User-ID`), else
  `system.resource-inventory`.

Queue, dead-letter exchange/queue and bindings are provisioned by `scripts/rabbitmq/definitions.json`
(pinned by `cmd/server/topology_test.go`, which also pins that Service Ordering's answer queue is the
only other queue bound to the completed event, that nothing else is bound to the cancelled one, and
that Service Ordering's activation queue is the only other one bound to `evt.service.activation.completed`).
The contract is `docs/interfaces/resource-inventory.json` (pinned by `internal/usecase/contract_test.go`
against `docs/interfaces/resource-allocation.json`).

## 1a. Activation: how the event names its resources (`gap-025-resource-inventory-lifecycle`)

```
ex.domain.service   evt.service.activation.completed {serviceActivation: {externalId, state: completed, ...}}
                    -> q.resource.inventory.activation -> resources with external_id = externalId: inService
```

* **The join is the externalId, no new event field.** Service Ordering requests the resource order of
  an RFS item with externalId `<service order id>:<item id>` and sends `cmd.service.activation.create`
  with the very same externalId (`docs/interfaces/service-ordering.json`); Service Activation echoes it
  in its result; Resource Inventory stores the resource order's externalId on every resource
  (`resources.external_id`, indexed). So the activation event names exactly the resources of the item
  it activated. Rejected: adding a resource list to the activation event (Service Activation knows
  nothing of resources) and joining by service order id (that would put the resources of the other,
  still-activating items of the order in service too).
* **Own queue.** The consumer of a queue reads one exchange and the result lives on `ex.domain.service`,
  so `q.resource.inventory.activation` (dead-letter chain `.dlx`/`.dlq`) is bound to the completed key
  only. `evt.service.activation.failed` is not bound: a failed activation moves nothing.
* **Termination.** A failed activation fails its service order (service-ordering gives the resources
  of its resource orders back with `cmd.resource.order.cancel`, as it does for a cancelled order),
  Resource Allocation answers `evt.resource.order.cancelled`, and the existing retirement of s.1
  retires the resources whatever their state, `inService` included (pinned from the cancelled
  event in `cmd/server`). There is no other termination trigger today (no decommission flow).
  **Known inconsistency (the cancel race).** A product order cancelled after its service order
  completed (the race of order-management s.1.5: the recorded fulfilment lags the completed event)
  is not retired here: Service Ordering leaves a completed service order as it is and sends no
  `cmd.resource.order.cancel`, so no `evt.resource.order.cancelled` arrives, while Service Inventory
  terminates the order's services on the same cancel. The result is services `terminated` whose
  resources stay `reserved`/`installed`/`inService` (allocated). An operator finds the case by the
  Service Ordering Warn log `product order cancelled but its service order is final and stays`
  and retires the resources by hand. The fix is the race item of
  `gap-025-product-order-cancel-followups` (Service Ordering releasing a completed order's
  resources on the cancel); it is not a Resource Inventory change.
* **Idempotent and order independent.** `service_activations (external_id)` remembers the activations
  seen. In one transaction the activation inserts its marker (`ON CONFLICT DO NOTHING`) and moves the
  `reserved` and `installed` resources with that externalId to `inService`; a redelivery moves
  nothing and keeps the first `updated_at`. The two events arrive on different queues in no fixed
  order, so a completion of the resource order that finds the marker records its resources
  `inService` straight away (same transaction as the insert); a retirement that came first is not
  undone (only `reserved` and `installed` rows move). The marker table grows by one row per
  activation and is not purged: it is tiny, and removing it would reopen the out-of-order window.
* **Serialised per externalId by an advisory lock.** Under READ COMMITTED the activation (marker
  insert, then resource update) and the completion (resource insert, then update where a marker
  exists) can each run their update before the other's insert commits, miss it, and leave the
  resources `reserved` for good (reproduced on postgres:15 by interleaving the statements). Both
  transactions therefore start with `pg_advisory_xact_lock(hashtext('resource-inventory.activation'),
  hashtext(external_id))`, released at commit: the later one sees the earlier one's commit.
  `CreateResources` locks its distinct externalIds in sorted order, so two completions with
  overlapping sets cannot deadlock. The two-key form namespaces the lock against other advisory-lock
  users and cuts collisions (a collision only serialises two unrelated externalIds, never breaks
  correctness). The retirement takes the order lock, then the activation locks of the external
  ids of the rows it retires (distinct, sorted), before it updates them: `ActivateResources` updates
  the rows of one external id while the retirement updates every row of the order, both in no
  defined row order, so without a common lock the two could deadlock on row locks. With it they queue
  on the advisory lock (proved by a test that holds the retirement's updated rows uncommitted and
  checks what the activation waits on). The lock order is always order, then activations, so it
  cannot deadlock with `CreateResources`, which takes the same two in the same order.
* **Errors**: a body that is not JSON, without `serviceActivation.externalId` or not `completed` is
  dead-lettered; a database failure is retried. The writes are audited like the resources.

## 2. REST API (read only)
`GET /tmf-api/resourceInventoryManagement/v4/resource` (`offset`, `limit` <= 500 default 100, newest
first, `X-Total-Count` = every match, `X-Result-Count` = this page's size; filters `lifecycleState`
(`reserved`, `installed`, `inService`, `retired`), `resourceSpecification.id`, `name`, `externalId`;
they combine; an empty or unknown value is 400, never "everything") and `GET .../resource/{id}` (an
unknown or non-UUID id is 404). There is no POST: resources exist only as the result of a resource
order.

**Authentication and authorisation** (`gap-025-resource-inventory-api-auth`, `docs/architecture/API_AUTH.md`).
Every request needs a valid bearer token (`pkg/apiauth`: signature from the issuer's JWKS, issuer,
audience, expiry), else `401`. The only open paths are the exact `GET /healthz`, `GET /readyz` and
`GET /health` probes; every other path, an unknown one included, is behind the token check, so the
API's shape is not revealed to an anonymous caller. Both reads need the scope `resource:read:any`
(operators, or a calling service): there is no customer variant because the inventory holds the
network's ports, VLAN ids and ONTs, which belong to no customer. A token without it is `403` with
`WWW-Authenticate: ... error="insufficient_scope", scope="resource:read:any"`, answered before the
query string or the id is read. The REST API writes nothing, so there is no audit user to take from
the token. No service calls the API today (Resource Allocation answers capacity from its own pool
tables; the inventory's consumers are broker events), so there is no client credential to configure.
The service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (checked before the
database is opened; a plain-http issuer is refused with `APP_ENV=production` or in Kubernetes).

## 3. Operation
* `DB_URL`, `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (required), `RABBITMQ_URL`, `HTTP_PORT` (default 8080; the REST API and the probes
  `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_resource_inventory_db` (`scripts/db-init.sql`, fresh volume only), host
  port `RESOURCE_INVENTORY_PORT` (default 8101).
* Not covered here (`gap-025-resource-inventory-followups`, `gap-025-resource-inventory-chart`,
  `gap-025-resource-inventory-api-auth-chart-env`): qualification's capacity query from real pool data,
  the Helm chart and gitops items (tmf-gitops work is on
  hold: the broker items are the exchanges `q.resource.inventory.dlx` and `q.resource.inventory.activation.dlx`,
  the queues `q.resource.inventory` (dead-letter exchange `q.resource.inventory.dlx`), `q.resource.inventory.dlq`,
  `q.resource.inventory.activation` (dead-letter exchange `q.resource.inventory.activation.dlx`) and
  `q.resource.inventory.activation.dlq`, the bindings `ex.domain.resource` -> `q.resource.inventory` for the
  two routing keys, `ex.domain.service` -> `q.resource.inventory.activation` for
  `evt.service.activation.completed`, and the two dead-letter exchanges to their `.dlq`, the database `tmf_resource_inventory_db` with its role and secret key).
