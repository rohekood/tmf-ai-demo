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
  -> `retired`. In this slice the only transitions are `reserved` -> `retired` (the order was
  cancelled) from any state; `installed` and `inService` exist as states and filter values, but
  nothing moves a resource into them because no activation event exists
  (`gap-025-service-activation-and-test`; recorded in `gap-025-resource-inventory-followups`).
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
  retires the order's non-retired resources, in one transaction: a cancellation that overtakes its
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
only other queue bound to the completed event, and that nothing else is bound to the cancelled one).
The contract is `docs/interfaces/resource-inventory.json` (pinned by `internal/usecase/contract_test.go`
against `docs/interfaces/resource-allocation.json`).

## 2. REST API (read only)
`GET /tmf-api/resourceInventoryManagement/v4/resource` (`offset`, `limit` <= 500 default 100, newest
first, `X-Total-Count` = every match, `X-Result-Count` = this page's size; filters `lifecycleState`
(`reserved`, `installed`, `inService`, `retired`), `resourceSpecification.id`, `name`, `externalId`;
they combine; an empty or unknown value is 400, never "everything") and `GET .../resource/{id}` (an
unknown or non-UUID id is 404). There is no POST: resources exist only as the result of a resource
order.

**Authorisation.** The service does not authenticate: no backend service validates a JWT yet
(`gap-010-jwt-roles-scopes-authorization`), so it must be reachable only from inside the cluster /
compose network (it is published on `127.0.0.1` in compose for development only). The wiring in
`cmd/server/main.go` carries a `TODO(gap-025-resource-inventory-api-auth)`.

## 3. Operation
* `DB_URL` (required), `RABBITMQ_URL`, `HTTP_PORT` (default 8080; the REST API and the probes
  `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_resource_inventory_db` (`scripts/db-init.sql`, fresh volume only), host
  port `RESOURCE_INVENTORY_PORT` (default 8101).
* Not covered here (`gap-025-resource-inventory-followups`, `gap-025-resource-inventory-chart`,
  `gap-025-resource-inventory-api-auth`): qualification's capacity query from real pool data,
  the `installed` and `inService` transitions, the Helm chart and gitops items (tmf-gitops work is on
  hold: the broker items are the exchange `q.resource.inventory.dlx`, the queues `q.resource.inventory`
  (dead-letter exchange `q.resource.inventory.dlx`) and `q.resource.inventory.dlq`, the bindings
  `ex.domain.resource` -> `q.resource.inventory` for the two routing keys and `q.resource.inventory.dlx`
  -> `q.resource.inventory.dlq`, the database `tmf_resource_inventory_db` with its role and secret key),
  authentication.
