# Network inventory of record provider contract

Port: `Inventory` (`services/resource-allocation/internal/core/ports/ports.go:46`). Stand-in:
`StandIn` (`services/resource-allocation/internal/adapter/inventory/standin/standin.go:32`).
Status: the stand-in is a test double, for test and staging only. Production runs a real OSS
adapter; `RESOURCE_INVENTORY_PROVIDER` selects the adapter and the service refuses the stand-in when
`APP_ENV=production` (section 10).

Wherever this document gives a number (a timeout, an availability, a rate) it is a
**recommendation** for the provider agreement, not something the platform enforces or measures
today; the sections say so, with the exception of the per-call deadline of section 5, which the
platform does enforce. What is a hard rule is stated as "must".

Every citation in this document has the form `` `Symbol` (`path:line`) `` and is checked against
the code by a script (the report of the task that wrote it names it).

## 1. Purpose and caller

The network inventory of record is the external operations support system (OSS) that knows the
network's allocatable resources: the access ports of the optical line terminals, the customer
service VLAN ids and the stock of ONTs. It knows which of them exist, which are free, which a
service holds, and it is the system whose answer decides that a resource is really available. It is
built, run and owned outside this repository. The port is the platform's only way to it.

The only caller is the Resource Allocation service (`services/resource-allocation`). It calls the
inventory in four situations, all through `ports.Inventory`:

* **Reserve**, once per order item of a resource order, while the order is created
  (`CreateOrder` (`services/resource-allocation/internal/usecase/allocation.go:111`), which calls
  `reserve` (`services/resource-allocation/internal/usecase/allocation.go:196`)). A resource order is requested by Service Ordering
  with the command `cmd.resource.order.create` (one per RFS item of a service order) or over REST;
  the answer is stored on the order item and published as `evt.resource.order.completed` or
  `.failed`.
* **Release**, when a completed order is cancelled
  (`CancelOrder` (`services/resource-allocation/internal/usecase/allocation.go:285`)) and when an order ends as failed, for the
  items that were reserved before the empty pool was found
  (`recordFailure` (`services/resource-allocation/internal/usecase/allocation.go:237`)).
* **Pools** (all pools), for the checkout saga's capacity check (`cmd.inventory.resource.reserve`,
  `CheckCapacity` (`services/resource-allocation/internal/usecase/allocation.go:469`)) and the pool list of the REST API
  (`ListPools` (`services/resource-allocation/internal/usecase/allocation.go:352`)).
* **Pool** (one pool), for qualification's capacity query
  (`query.inventory.resource.capacity`, `PoolCapacity` (`services/resource-allocation/internal/usecase/allocation.go:481`)), the
  pool read of the REST API (`GetPool` (`services/resource-allocation/internal/usecase/allocation.go:354`)) and the low-capacity
  warning logged after an allocation, a cancellation or a pool change
  (`warnWhenLow` (`services/resource-allocation/internal/usecase/allocation.go:432`)).

The platform does its own checks first: a valid request
(`Validate` (`services/resource-allocation/internal/core/domain/domain.go:255`)), a resource
specification that is in its catalog (`resource_specifications`, seeded by migration 000001 with
`RS_PORT`, `RS_VLAN` and `RS_ONT`: the specification ids are the platform's names, and the provider
maps its own resource classes to them), and an external id that has no order yet. The platform keeps
its own record: the order, its items, and on each item the id and value of the resource the
inventory reserved (`resource_order_items.resource_ref` and `resource_value`, migration
`services/resource-allocation/internal/adapter/repository/migrations/000005_order_item_resource.up.sql`), so an order is read
without asking the inventory. The inventory is authoritative for which resources exist and are free;
the platform is authoritative for which order holds which reservation key.

This is not the RabbitMQ interface of the platform's own components (`cmd.resource.order.*`,
`evt.resource.order.*`, `cmd.inventory.resource.*`): that is the contract between Service Ordering,
the checkout saga and this service. `ports.Inventory` is Resource Allocation to the external system
behind it. It is also not Resource Inventory (`services/resource-inventory`, TMF639), which records
what is installed from this service's events.

## 2. Operations

Every call takes a `context.Context`. The adapter must honour its cancellation and deadline (README,
"Conventions"), and a call made with a cancelled context fails with the context's error.

### 2.1 Pools and Pool (`Pools` (`services/resource-allocation/internal/core/ports/ports.go:49`), `Pool` (`services/resource-allocation/internal/core/ports/ports.go:51`))

Read the stock: `Pools` every pool the inventory has, `Pool` one by specification id. Both are
reads that **never wait for a reservation in progress**: the checkout saga's capacity check and
qualification's query are on the path of a customer and must answer from the committed state, even
while an order is reserving the last resource of the pool (the same rule the stand-in keeps with
a plain aggregate read, `poolQuery` (`services/resource-allocation/internal/adapter/repository/allocation_repo.go:56`)).
Neither takes a key and neither changes anything. `Pool` answers `domain.ErrNotFound` for a
specification the inventory has no pool for; `Pools` answers an empty list when it has none.

A pool (`Pool` (`services/resource-allocation/internal/core/domain/domain.go:95`)):

| Field | Type | Required | Meaning |
|---|---|---|---|
| SpecificationID | string | yes | the platform's id of the resource specification (`RS_PORT`, `RS_VLAN`, `RS_ONT`), 1-64 characters; what the call was asked for |
| Name | string | no | the specification's name, informative; the stand-in takes it from the catalog |
| Type | string | no | `port`, `vlan` or `ont`, informative |
| Total | int | yes | the resources in service, 0 or more; a resource taken out of service (retired, failed, recalled) is not counted |
| Allocated | int | yes | the resources of Total that a reservation holds, between 0 and Total |
| Retired | int | no | the resources out of service, informative |

`Available`, the free resources, is `Total - Allocated`
(`Available` (`services/resource-allocation/internal/core/domain/domain.go:105`)), so a provider that
counts differently (for example reserved-but-unconfirmed) must report Total and Allocated so that the
difference is what `Reserve` can still hand out. A pool is *low* at 20% free or less
(`LowCapacityPercent` (`services/resource-allocation/internal/core/domain/domain.go:109`)), which only produces a warning in the log
and the `capacity.low` field of the pool API. The pools have no location: a pool is every resource of
one specification, so the platform's answer to qualification's per-location query is the same for
every location (`docs/ARCHITECTURE.md` of the service, section 11). A provider that holds capacity
per cabinet would need the port extended first (section 11).

### 2.2 Reserve (`Reserve` (`services/resource-allocation/internal/core/ports/ports.go:60`))

Takes one free resource of the specification out of its pool for the key, and returns it. Called
once per order item, **inside the order's database transaction** and under a deadline (section 5).
Idempotent on the key (section 3).

Request (`ReserveRequest` (`services/resource-allocation/internal/core/domain/domain.go:182`), validated by
`Validate` (`services/resource-allocation/internal/core/domain/domain.go:195`)):

| Field | Type | Required | Constraint |
|---|---|---|---|
| Key | string | yes | 1-128 characters; names the reservation, here and in `Release`; the platform sends the order item's id, a UUID (section 3) |
| SpecificationID | string | yes | 1-64 characters; the resource specification to take a resource of |
| Reference | string | no | 0-128 characters; the requester's external id of the order (an RFS item, `<service order id>:<item id>`), for the provider's audit trail and for reconciling its reservations with the platform's orders (section 5); no personal data |

Response (`Allocation` (`services/resource-allocation/internal/core/domain/domain.go:171`)):

| Field | Type | Meaning |
|---|---|---|
| ID | string | the provider's own id of the resource, required; stored on the order item as `resource_ref` and published as `resource.id` |
| Value | string | the resource's name, required: a port name (`OLT-01/1/3`), a VLAN id (`100`), an ONT serial (`ONT-0001`); at most 128 characters in the stand-in's pool administration (`maxResourceValueLen` (`services/resource-allocation/internal/core/domain/domain.go:139`)); stored as `resource_value` and published as `resource.name`; it is what the service activation and the installer see |

Which free resource is chosen is the provider's decision; the platform depends only on the resource
being free for the key until it is released. (The stand-in hands out the oldest free one first.) Two
different keys must never hold the same resource.

### 2.3 Release (`Release` (`services/resource-allocation/internal/core/ports/ports.go:63`))

Gives the reservations of the keys back to their pools. Takes a list because an order holds one
reservation per item. Idempotent: a key that holds nothing (never reserved, or released already) is
not an error, and an empty list is not either. A released key may be reserved again; the resource it
held is free for any key. An error means the provider did not answer and the reservations may still
stand: the use case's transaction rolls back and the command is retried (section 5).

### 2.4 Pool administration: not on the port

Adding a resource to a pool and retiring one (the REST routes under `/resourcePoolManagement/v1/pool`)
is the stand-in's own administration of its tables, offered through the optional interface
`PoolAdmin` (`services/resource-allocation/internal/core/ports/ports.go:69`). With an external inventory of record the stock is
administered in the OSS, so an adapter does not implement it and those three routes answer
`501 notSupported` (`errNoAdmin` (`services/resource-allocation/internal/usecase/allocation.go:359`)); the read routes still work.

### 2.5 What is not on the port

No call lists the reservations the provider holds, looks one up by key, or confirms a reservation.
Section 5 explains why the first is the gap that matters, and section 11 lists them.

## 3. Idempotency

The key is the order item's UID, which the platform derives from the order's external id and the
item's id (`ItemUID` (`services/resource-allocation/internal/core/domain/domain.go:317`): a name-based UUID, so it is the same on
every attempt at the same order). The adapter passes it to the provider as the provider's
idempotency or reservation key, derived the same way on every call, so the provider can recognise a
repeat across replicas and restarts. The platform repeats a `Reserve` with the same key when the
first answer was lost: a timeout, a transaction that rolled back after the reservation was made, a
command redelivered by the broker (section 5) or replayed by an operator from the dead-letter queue.

* **Same key, same specification:** the provider returns the first reservation (the same ID and
  Value) and takes nothing more. The platform relies on this for the retry of an order, and
  `inventorycontract` checks it.
* **Same key, another specification:** an error wrapping `domain.ErrInvalidRequest`. The
  platform never does it (the key includes the item); it is a guard against a mixed-up key.
* **After a release:** the key holds nothing. Reserving it again is a new reservation.
* **How long:** the provider must honour a key for at least the longest time a repeat can come.
  The platform's own record answers a repeat first (an order stored for the external id is
  returned, nothing is reserved), so the provider is asked again only when the order was not stored;
  that is until the command reaches the dead-letter queue (about 83 seconds of attempts,
  `docs/ARCHITECTURE.md` of the service, section 3) and then for as long as an operator takes to
  replay it. **Recommendation:** at least 7 days. A repeat after the provider forgot the key reserves
  a second resource and leaves the first one held with nothing that names it.
* **Release** has no key of its own: the reservation key is the key.
* The key carries no personal data.

## 4. Errors and mapping

The port has three kinds of outcome: an **answer** (a reservation, a pool, nil), a **definite
refusal** that the use case acts on, and **any other error**, which means "could not ask or did not
answer". The use case decides what to do from that alone.

| Provider outcome | Port result | Class |
|---|---|---|
| a free resource reserved | `Allocation{ID, Value}` | answer |
| the pool exists and has no free resource | an error wrapping `domain.ErrPoolExhausted` (`ErrPoolExhausted` (`services/resource-allocation/internal/core/domain/domain.go:25`)) | definite: the order is stored as `failed` with the reason `no free resource of <spec> in the pool`, `evt.resource.order.failed` is published, the reservations made for its other items are released (`recordFailure` (`services/resource-allocation/internal/usecase/allocation.go:237`)), and it is never retried: a new external id is the requester's retry |
| a resource looks free but is busy (a lock held by a concurrent reservation, a deadlock, a lock timeout) | an error wrapping `domain.ErrAllocationContended` (`ErrAllocationContended` (`services/resource-allocation/internal/core/domain/domain.go:32`)) | transient and no verdict on the pool: the whole transaction is run again up to 3 times inside the 20 s budget, then the command is retried by the broker consumer and REST answers 503 `contended`; never stored as a failed order |
| the request is invalid (empty key or specification, a key that already holds another specification) | an error wrapping `domain.ErrInvalidRequest` | definite for a command: it is dead-lettered (`rabbitmq.Permanent`), REST answers 400. The platform validates before the call, so this is a contract violation to fix |
| the provider has no pool for a specification the catalog has (an unmapped class) | an error that names the status and the provider's error code | transient for the platform: retried until an operator fixes the mapping. **Not** `ErrPoolExhausted`: that would fail customers' orders for a configuration error |
| 401 or 403 (credential rejected or expired) | an error | transient: retried; alerts an operator |
| 429, 5xx, connection failure, cancelled context | an error (a cancelled context returns the context's error) | transient |
| no answer within the platform's per-call deadline (`RESOURCE_INVENTORY_TIMEOUT`) | the adapter returns the context's error; the use case wraps it as `domain.ErrInventoryUnavailable` (`services/resource-allocation/internal/core/domain/domain.go`) with `context.DeadlineExceeded` still in the chain | transient and no verdict on the pool: logged as "network inventory did not answer within its deadline", the command is retried, REST answers 504 `inventoryTimeout` with `Retry-After: 10` (about one inventory deadline, since an immediate retry would meet the same provider); never a failed order. When the order's allocation budget expires together with the inventory deadline, the hung inventory spent the budget and is the truer cause: the answer stays 504, not 503 `contended`. A caller's own cancel or deadline is **not** wrapped (it stays the bare context error), so the two can be told apart |
| 2xx with a body that is not an answer (no resource id or name on a reservation) | an error | transient |
| release of a key the provider does not know, or already released | nil | answer |
| release the provider cannot perform (5xx, timeout) | an error | transient: the cancellation is not stored, the command is retried |
| `Pool` of a specification the provider has no pool for | an error wrapping `domain.ErrNotFound` (`ErrNotFound` (`services/resource-allocation/internal/core/domain/domain.go:23`)) | answer: REST 404 and the capacity query answers zero; a specification that `Pools` omits is named as short by the checkout check |
| `Pools` or `Pool` fails otherwise | an error | transient: the capacity query and the checkout reserve are retried by their consumers; the low-capacity warning skips the pool |

An exhausted pool must never be turned into an error and an outage never into an exhausted pool:
failing a customer's order because the inventory was down loses a sale that the retry would have
made, and reporting stock that is not there causes a paid order without a service. The error text
must not carry more than ids and the provider's status; the use case logs it and the REST API never
sends it to the client.

## 5. Timeouts, transaction and partial failure

### 5.1 The call is made inside the order's transaction

`CreateOrder` reserves inside one database transaction that also stores the order and its items,
the answers and the outbox event (`CreateOrder` (`services/resource-allocation/internal/usecase/allocation.go:111`)), and
`CancelOrder` and the failed-order path release inside the transaction that stores the cancellation
or the failure. The call therefore holds a database connection and the order's row locks while it
waits for the provider. Two ways to avoid that were considered and rejected for now:

* **Reserve before the transaction.** The reservation would then be made without an order to name
  it, and a crash between the call and the commit would leave it with nothing but the key to find it
  (the same gap as below, without the transaction's rollback to limit it). The stand-in also needs
  the order item to exist: its pool row points at it.
* **Reserve after the commit, as a second step.** The order would be stored before it holds
  anything, which needs a pending state and a worker that completes it; the order states (TMF652)
  and the events (`completed` means the resources are held) would change. A larger redesign, to do
  when a real provider's latency makes the held transaction a problem.

So the call is bounded instead. **Per-call deadline (enforced):** the use case gives each `Reserve`,
each `Release`, each `Pools` and each `Pool` (the checkout capacity check, the capacity query, the
pool REST reads and the low-capacity warning after a commit) a context with a deadline of 10 seconds
(`DefaultInventoryTimeout` (`services/resource-allocation/internal/usecase/allocation.go:83`), setting `RESOURCE_INVENTORY_TIMEOUT`
with a Go duration), and the adapter must stop at it and return the context's error. **Per
order:** all attempts of one `CreateOrder` stay within the 20 second allocation budget
(`DefaultContentionBudget` (`services/resource-allocation/internal/usecase/allocation.go:76`)), below the 30 second message
timeout of the command consumer (`WithMessageTimeout` (`services/resource-allocation/cmd/server/main.go:182`)),
so an order of 20 items against a slow provider ends in a contended error, not an unbounded
transaction. **Recommendation:** the adapter enforces its own deadline of 5 seconds per call, below
the platform's, so the platform's deadline is the backstop; a provider that cannot answer
a reservation within 5 seconds at p99 does not suit this port until the second design above is built.
A circuit breaker in the adapter is recommended so that a down provider does not hold every order for
the full deadline; it is not part of the port.

### 5.2 Who retries

The adapter makes no retry of `Reserve` or `Release` of its own except of a connection failure
before the request was sent (both are idempotent, so a retry inside the deadline is safe). The
platform retries: a command that fails is redelivered with backoff (`DefaultMaxRetries` 3 and
`DefaultRetryBackoff` 500 ms, doubling, `pkg/rabbitmq/consumer.go:37`,
`pkg/rabbitmq/consumer.go:40`), then dead-lettered (`q.resource.allocation.dlq`,
`scripts/rabbitmq/definitions.json`), and every retry repeats the same keys, which is safe because of
section 3. A REST request answers 500 (or 503 for contention) and the client repeats it; the order
is idempotent per external id.

### 5.3 Partial failure: what the platform cannot make atomic

An external inventory cannot commit with the platform's database. These are the points between the
two, and what happens at each:

| Failure | State left | What closes it |
|---|---|---|
| `Reserve` of item k fails with a transient error | items 1 to k-1 are reserved at the provider; the transaction rolls back; no order stored | the command is retried with the same keys and finds those reservations again; if every retry fails the command is dead-lettered and **they stay held** |
| every item reserved, the commit fails (database down, deadlock victim, context expired), or the process dies | all items reserved at the provider, no order stored | the same: a retry or an operator's replay from the dead-letter queue reserves the same keys and stores the order; otherwise they stay held |
| the pool of item k is exhausted | items 1 to k-1 reserved | the failed order's transaction releases every item's key (`recordFailure` (`services/resource-allocation/internal/usecase/allocation.go:237`)); if that `Release` fails, nothing is stored and the command is retried, which repeats the exhausted answer and the release |
| `Release` at cancellation succeeds at the provider, the commit fails | resources free at the provider, order still `completed` locally | the cancellation command is retried: `Release` is idempotent and the cancellation is then stored; if it is dead-lettered the order shows resources it no longer holds until the command is replayed |
| a concurrent request for the same external id | one inserts the order, the other finds it and reserves nothing | the unique key on the external id; only the transaction that stored a failed order releases, so a request never frees what another completed |

**The gap:** a reservation at the provider that no stored order names, because the command that made
it was never retried successfully and nobody replayed it. The platform cannot find it: the port has
no call that lists reservations. The reservation key (derivable from the order's external id and the
item id) and `Reference` (the external id) are sent so that the provider can. **Recommendation:** a
reconciliation job, outside this port, that lists the provider's reservations that carry a `Reference`
of this platform, compares them with `resource_orders`, and releases the ones whose order is
`failed`, `cancelled` or absent after the dead-letter queue has been drained; and an alert on
messages in `q.resource.allocation.dlq`, which are the usual cause. It does not exist today
(section 11). A provider-side expiry of unconfirmed reservations is **not** possible with this port,
because the platform never confirms a reservation: it would expire the reservations of committed
orders.

The stand-in does not show any of this: it reserves in the order's own database transaction, so a
rollback undoes the reservation and nothing is ever left held.

## 6. Authentication and authorization

Authentication is between Resource Allocation and the inventory, service to service: an API key, an
OAuth 2.0 client-credentials token or mutual TLS, whichever the OSS offers. The credential comes from
configuration and the secret store (`docs/PRODUCTION_SECRETS.md`), is read at start, and rotating it
needs a restart or a reload the adapter documents. It is never logged. The credential must be limited
to reading pools and to reserving and releasing in them, not to administering resources or reading
other systems' inventory. Separate credentials for test and production, and the production one only
in the production secret store. The stand-in has no credential.

## 7. Service levels and limits

What the platform wants from the inventory (recommendations for the provider agreement, not measured
here):

* availability of 99.9% for `Reserve` and `Release`: without it no resource order is fulfilled; the
  orders wait in the retry path (section 5.2) and no customer is declined for the outage;
* latency of p95 below 1 second and p99 below 5 seconds for `Reserve`; `Release` below 1 second p95;
* `Pools` and `Pool` p95 below 300 milliseconds and p99 below 1 second, because the checkout saga's
  capacity check and qualification's query wait for them; the adapter may cache a pool read for at
  most 30 seconds, because a capacity read only decides whether to start an order and `Reserve` is
  the authority;
* throughput of 5 resource orders per second sustained and 20 per second burst, that is about 3
  `Reserve` per order (an access service takes one port, one VLAN and one ONT), so 15 and 60
  `Reserve` per second, and one `Pools` per checkout (peak depends on campaigns);
* payload: a request is a few hundred bytes, an answer under 4 KB;
* a rate limit, if the provider has one, answers 429 with `Retry-After`; the adapter treats it as
  transient and the command is redelivered after its backoff.

## 8. Versioning

The contract is version 1. Changes are additive: a new optional response field on a pool or a
reservation (a location, a cabinet, a status) or a new optional request field. A provider adds a field
first; the platform ignores fields it does not know. Removing or renaming a field, or changing its
meaning, is a new major version, announced at least 6 months ahead (recommendation), with both
versions served in parallel for the notice period. The provider's API version is part of its endpoint
path or a header the adapter pins in configuration; it is never negotiated per call. A new
specification is a catalog entry on the platform's side first (`resource_specifications`) and a
mapping in the adapter.

## 9. Personal data

None crosses the boundary. A reservation carries a key (a UUID derived from an external id and an
item id), a specification id and the external id of the order (`<service order id>:<item id>`),
all opaque; a pool carries counts. The platform sends no customer name, address, contact or service
id. The provider may keep the reservation records for its audit and reconciliation for as long as its
own retention requires; they identify no person. The platform logs no resource value beside a
customer id (README, "Conventions").

## 10. Adapter selection, stand-in and contract test

### Adapter selection

`RESOURCE_INVENTORY_PROVIDER` names the adapter. Unset or `standin` it is the stand-in, the only
adapter there is; any other value stops the start
(`readInventoryConfig` (`services/resource-allocation/cmd/server/inventory.go:45`)). With `APP_ENV=production` (or `prod`) the
stand-in is refused too, unless `RESOURCE_INVENTORY_ALLOW_STANDIN=true` says it is meant (a pilot on a
stock the operator keeps by hand), and then a warning is logged at every start.
`RESOURCE_STANDIN_SEED_POOLS=true` is refused with `APP_ENV=production` even then (fixture ports,
VLAN ids and ONTs must not become an operator's stock). The choice is made
before the database or the broker is opened (`services/resource-allocation/cmd/server/main.go:125`, which
precedes `services/resource-allocation/cmd/server/main.go:136`). A real adapter is one more case in
`readInventoryConfig` and one more constructor. `docker-compose.yml` forwards `APP_ENV`,
`RESOURCE_INVENTORY_PROVIDER`, `RESOURCE_INVENTORY_ALLOW_STANDIN` and `RESOURCE_STANDIN_SEED_POOLS` to
the service (`docker-compose.yml:717`, the service's `environment:` block).
`RESOURCE_INVENTORY_TIMEOUT` (default 10 seconds) is the per-call deadline of section 5.1, for the
reads (`Pools`, `Pool`) as much as for `Reserve` and `Release`.
Resource Allocation has no Helm chart yet (`gap-025-resource-allocation-chart`), so nothing forwards
the settings in a cluster; that task must forward all five, and the tmf-gitops values that set
`APP_ENV=production` are on hold.

### The stand-in

The stand-in (`StandIn` (`services/resource-allocation/internal/adapter/inventory/standin/standin.go:32`)) is the service's own
`pool_items` table behind the port. `Reserve` takes the first free resource of the specification
(oldest first, `FOR UPDATE SKIP LOCKED`, so concurrent orders take different resources and a lock
held by a transaction that may still roll back is waited for, not mistaken for an empty pool) and
marks it held by the key; it is idempotent on the key and refuses a key that holds another
specification. `Release` frees what the keys hold. `Pools` and `Pool` are one aggregate read without a
lock. It commits with the order's transaction, which is why `Reserve` and `Release` must run in it.
It also offers the pool administration (section 2.4).

**The pools are not seeded by a migration.** Migration 000001 used to insert 8 ports
(`OLT-01/1/1` to `8`), 8 VLAN ids (`100` to `107`) and 8 ONTs (`ONT-0001` to `8`); it now creates
the table and no rows. With `RESOURCE_STANDIN_SEED_POOLS=true` the stand-in loads exactly that stock
at start (`Seed` (`services/resource-allocation/internal/adapter/inventory/standin/standin.go:106`),
`DefaultPools` (`services/resource-allocation/internal/adapter/inventory/standin/standin.go:93`)) when no pool has any resource; a
database that has stock (the migrations seeded it, or an operator edited it) is left as it is, and
a restart loads nothing again. The e2e suite sets it; the compose file defaults it to true, so the
default dev and smoke stack can reserve. Because it is refused in production, **a production-mode
compose (`APP_ENV=production`) must set `RESOURCE_STANDIN_SEED_POOLS=false`** or the service
refuses to start (loudly, which is the protection, as for the appointment crew seed); compose
interpolation cannot branch on `APP_ENV`, so the default cannot be both. A database that already ran
the old migration keeps its rows, because a migration that has run is not run again; only a new
database starts empty. **Operator action when a real inventory is configured on such a database:**
the 24 fixture resources (`OLT-01/1/1`..`8`, `100`..`107`, `ONT-0001`..`8`) stay in `pool_items`, and
nothing in the service removes them (a delete migration could free stock that holds a live order).
They are never read once the stand-in is not the adapter, but they sit in the table and in the
orders that hold them (`resource_ref`, `resource_value`). Before the cut-over, check that no order
holds one (`SELECT ... FROM resource_order_items WHERE pool_item_id IS NOT NULL`), then retire or
delete the fixture rows by hand, and take the stand-in's `pool_items` out of the reconciliation
with the real inventory. A production database never needs the seed option: it is refused.

### Contract test

`Check` (`services/resource-allocation/internal/core/ports/inventorycontract/contract.go:34`) (and `Run` for a `*testing.T`) is the
test every adapter must pass. It is given the adapter and a
`Fixture` (`services/resource-allocation/internal/core/ports/inventorycontract/contract.go:21`): a specification whose pool has at
least two free resources, optionally one whose pool exists and is empty, and optionally one the
inventory has no pool for. It makes its own keys (UUIDs) and releases every reservation it made. It
checks that:

1. `Pool` answers the specification asked for, with `0 <= Allocated <= Total`, and `Pools` lists it
   with the same counts;
2. `Reserve` in the stocked pool succeeds with a non-empty id and value and raises `Allocated` by one;
3. the same key again gives the same reservation and takes nothing more;
4. a second key holds a different resource;
5. `Release` gives a key's resource back, twice, with a key that holds nothing, and with no key,
   without error, and frees nothing the second time;
6. a released resource can be reserved again, and after every key is released the pool is as it was;
7. a request with no key, or no specification, is an error wrapping `domain.ErrInvalidRequest`;
8. `Reserve` in an exhausted pool is an error wrapping `domain.ErrPoolExhausted`;
9. `Pool` of a specification without a pool wraps `domain.ErrNotFound`;
10. all four methods fail with the context's error once the context is cancelled.

The stand-in passes it (`TestStandIn_KeepsTheInventoryContract` (`services/resource-allocation/internal/adapter/inventory/standin/standin_test.go:79`),
against a real PostgreSQL), and each rule has an adapter that breaks it in
`services/resource-allocation/internal/core/ports/inventorycontract/contract_test.go` (`TestCheck_EveryRuleCatchesABrokenAdapter`).
A real adapter's tests call `inventorycontract.Run` with the OSS sandbox and a fixture naming a
stocked pool, an empty one and an unknown one; staging runs the same test against the sandbox. The
test does not cover timeouts, retries, partial failure, authentication or rate limits (sections 5 to
7); the adapter's own tests do.

### End-to-end run through the stand-in

Run on 2026-12-31 in an isolated compose project (`docker compose -p tmfri`, the PR's compose
defaults, RabbitMQ and PostgreSQL on other host ports, the `dev-auth` profile for the token
issuer) with `rabbitmq postgres token-issuer product-catalog-management product-configurator pocv
resource-allocation account-payment order-management shopping-cart pricing service-catalog
order-decomposition service-ordering`, then `catalog-seed`:

* `scripts/smoke-pocv-saga-payment.sh`: the authorized saga ends COMPLETED with an order and the
  declined one compensates (the inventory is released) and ends FAILED.
* The same authorized saga with the seeded "Fiber Internet 1000" offering (linked to `CFS_HSI`):
  the checkout saga completes, Order Management creates the product order, Order Decomposition
  sends the service order to Service Ordering, which sends `cmd.resource.order.create` to Resource
  Allocation (`resources allocated`, 3 items from the stand-in), receives
  `evt.resource.order.completed` and requests the activation (`cmd.service.activation.create`;
  service-activation was not part of the run). `tests/e2e` does not start Service Ordering, so this
  chain is not covered there.

## 11. Not implemented by the stand-in

* **No external inventory:** there is no adapter that calls an OSS. `RESOURCE_INVENTORY_PROVIDER`
  accepts only `standin`. Writing the adapter is the work that follows an agreed provider API.
* **Everything of section 5.3:** the stand-in reserves in the order's transaction, so it has no
  partial failure. There is no reconciliation job, no list-reservations call on the port, and no
  alert on the dead-letter queue.
* **Provider timeouts, retries, circuit breaker, authentication, rate limits** (sections 5 to 7):
  none. The per-call deadline is the platform's, but the stand-in's statements run on the
  transaction's own connection and are bounded by the lock timeout and the allocation budget
  (`contentionTimeout` (`services/resource-allocation/internal/adapter/repository/allocation_repo.go:149`)), not by that deadline.
* **Locations:** a pool is all the resources of one specification (the capacity query ignores the
  location). A provider that holds capacity per cabinet, OLT or street needs a location on the
  request and on `Pool`, an additive change (section 8).
* **Resource attributes and the physical model:** an OLT, slot and port are one string. The stand-in
  has no topology, no ONT-to-port assignment, no VLAN ranges and no status other than free, held and
  retired.
* **Reservation expiry and confirmation:** none; a reservation is held until released.
* **Another resource class than port, VLAN and ONT:** the catalog has three specifications, seeded
  by migration 000001; others are added there first.
* **The pool administration of a real inventory:** with an external inventory the add and retire
  routes answer 501 (section 2.4); there is no adapter yet whose absence of `PoolAdmin` is exercised
  against a real system.
* **tmf-gitops and the Helm chart** forward none of the settings of section 10 (no chart exists, and
  tmf-gitops is on hold): a cluster deployment would run the stand-in with no refusal until the
  chart exists and its values set `APP_ENV`.
* **The stand-in ships in the service image:** it is compiled into the production binary and only
  the start-up refusal (section 10) keeps it out of production. Limiting test doubles to test and
  staging images is `gap-028-mock-images-ci`.
