# Architecture: Service Inventory Service

## Overview
Service Inventory is the TMF638 "what services are running for the customer" component of the
order-to-cash scope (`docs/ANALYSIS.md` s.2.4, owner answer D to Q1, task
`gap-025-order-to-cash-scope`). First slice: when a service order completes it stores one active
service instance per order item, terminates them when their product order is cancelled, and serves
them over a read-only TMF638 REST API, filtered by customer and state. Hexagonal layout like Product Inventory (`internal/core`, `internal/usecase`,
`internal/adapter`), PostgreSQL via GORM, golang-migrate migrations. It publishes no events, so
there is no outbox.

## 1. Flow

```
ex.domain.service  evt.service.order.state.changed {serviceOrder: {id, orderId, sagaId, customerId, state, serviceOrderItem[]}}
                   -> q.service.inventory -> one Service (state active) per "add" item, when state is completed
                   -> a completed service order of delete items: the services it names become terminated (s.1.1)
ex.domain.order    evt.order.management.cancelled {sagaId, orderId, customerId, result}
                   -> q.service.inventory.cancel -> the services of product order orderId become terminated
                   (dead letters: q.service.inventory.cancel.dlx -> q.service.inventory.cancel.dlq)
```

* **Only `completed` creates services.** Service Ordering publishes every state change; the
  consumer acknowledges and ignores `acknowledged`, `inProgress`, `failed` and `cancelled`
  (no service is created for an order that never completed). `completed` means the
  resource orders were allocated **and** every RFS item was activated and passed its test
  (`gap-025-service-ordering-activation`), so the services are recorded `active` as of that moment, never for a
  service that failed its test.
* **The event carries what the services need**: the customer (`customerId`, set when the service
  order came from a product order; a service order created over REST may have none: it is still
  accepted, with a WARN carrying the service order id and sagaId, and its services have no owner), the product order id
  (`orderId`, stored on the service: the key of the terminate-on-cancel below) and per item its id,
  action and `service.serviceSpecification.id`. No synchronous call is made to Service Ordering.
* **Idempotency**: `services (service_order_id, service_order_item_id)` is unique. A redelivered
  `completed` event inserts nothing (`ON CONFLICT DO NOTHING`) and keeps the first delivery's
  service ids; the wire is at-least-once. Only items with action `add` create a service (delete items
  terminate, s.1.1; modify is a follow-up). An item with any other action is dropped, and each one is
  logged at INFO ("service order item skipped", `serviceOrderId`, `itemId`, `action`), as is a
  completed order that creates no service ("completed service order creates no service",
  `serviceOrderId`, `productOrderId`, item count and how many services it terminates): an operator can tell
  why a completed order has no service. No personal data is logged.
* **Errors**: a message that can never succeed (not JSON, a `completed` event whose `serviceOrder.id` is not
  a UUID or one of whose items has no id) is dead-lettered (`rabbitmq.Permanent`) to
  `q.service.inventory.dlq`; a database failure is retried by the consumer, then dead-lettered like
  any failure, keeping the full event for an operator to replay.
* **What terminates a service (decision, `gap-025-service-inventory-terminate-on-cancel`).** A service
  order is final once `completed`, so Service Ordering's own cancel never reaches the services. The
  only event that can end them today is the **product order cancel**,
  `evt.order.management.cancelled` with result `cancelled` or `already_cancelled` (`not_found` is
  ignored), matched on the stored `product_order_id` (the service order's `orderId`). Honest
  reachability: Order Management's `cancelProductOrder` refuses an installed order and one whose
  recorded fulfilment is `completed` (order-management s.1.5), and the POCV compensation cancel
  concerns orders that were never decomposed. So a cancel after a *completed* service order exists
  only as the **race** the order service documents: the recorded fulfilment lags the service
  order's `completed` event (about a second, the outbox), the cancel is accepted, Service
  Ordering finds its service order final, logs "product order cancelled but its service order is
  final and stays" at Warn, and the services exist. Without this consumer those services would
  stay `active` for a cancelled order; with it they are `terminated`. A later `cancelProductOrder`
  rule (a return) would use the same event.
* **Idempotent, audited, race-safe.** One transaction (advisory lock per product order id, the same
  lock the creation takes) records the order in `cancelled_product_orders` (primary key the order
  id, audited) and runs `UPDATE services SET state = 'terminated', updated_at = ... WHERE
  product_order_id = ? AND state <> 'terminated'`: a redelivery moves nothing and writes no audit
  row; the update is audited like the creation (`X-User-ID`, else `system.service-inventory`).
  Because the cancel and the `completed` event arrive on different queues, in either order,
  the creation transaction takes the same lock and, after the insert, terminates the services of any
  order found in `cancelled_product_orders`: a service created after its order's cancel is born
  `terminated`, never `active`. The table grows by one row per cancelled order (it also gets the
  cancels of orders that never had a service, e.g. POCV compensations). **Retention (decision): it
  is kept forever, deliberately.** A row is the tombstone that makes a late `completed` event create
  its services `terminated`, and the event can be late without bound: the dead-letter queue
  (`q.service.inventory.dlq`) has no expiry and an operator may replay it days or months later, so
  there is no delivery horizon after which a row is provably unneeded; pruning on an assumed
  horizon would silently re-create an `active` service for a cancelled order. The cost is one row
  (an id and a timestamp) per cancelled order, a tiny fraction of the orders themselves, with the
  same growth and no hot path (looked up by primary key and only on a creation). Rejected: a
  scheduled prune by age (needs an invented horizon; a wrong one is an active service for a
  cancelled order) and a TTL column (same). Revisit if the table is ever measured to matter. The same
  holds for `terminated_service_items`. A service of no product order
  (REST-created service order) is never matched.
* **Not covered (follow-ups).** The service order `delete` action (decommission, a return) is
  not produced by Service Ordering yet (only `add` exists) and so terminates nothing here; when it
  does, it terminates by service order item the same way. **Resource Inventory is not told**:
  the cancel of a *completed* service order releases no resources (Service Ordering leaves it
  as it is, `cmd.resource.order.cancel` is not sent), so in the race the services are
  `terminated` while their resources stay allocated and (once `gap-025-resource-inventory-lifecycle`
  lands) `inService`; retiring them needs Service Ordering to release a completed order's
  resources on the cancel, which is the open race follow-up in
  `gap-025-product-order-cancel-followups`, not a Service Inventory change.
* The writes are audited (`audit.logged_actions`) as the saga's user (`X-User-ID`), else
  `system.service-inventory`.

Queues, dead-letter exchanges/queues and bindings are provisioned by `scripts/rabbitmq/definitions.json`
(pinned by `cmd/server/topology_test.go`, which also pins that Order Management's fulfilment queue
and this one are the only queues bound to the service order event, and the cancel queue's binding). The tmf-gitops topology (on hold) must carry `q.service.inventory.cancel`, its `.dlx`/`.dlq` and the `ex.domain.order` binding before the service is deployed from a chart. The contract is
`docs/interfaces/service-inventory.json` (pinned by `internal/usecase/contract_test.go` against
`docs/interfaces/service-ordering.json`).

### 1.1 Termination (`real-product-termination-order`)
A `completed` `evt.service.order.state.changed` whose items have `action: delete` (the service order Service Ordering ran to take a terminated
product down, `services/service-ordering/docs/ARCHITECTURE.md`) **terminates** services instead of creating them. Each delete item carries
`terminates: {orderId, itemId}`: the product order that sold the service and the item of its service order. The consumer sets
`state = terminated` on the service whose stored `(product_order_id, service_order_item_id)` equals that pair, `updated_at` moved and audited.
* **Idempotent**: a service already terminated is left alone, so a redelivery changes nothing.
* **Order of arrival.** The two queues are independent and the original service order's `completed` event may be handled after the delete's
  (a product ended while its sale is still being recorded): every terminated pair is remembered in `terminated_service_items`
  (migration `000004`), and `CreateServices` creates a service that is in it as `terminated` at once, exactly as the cancel does with
  `cancelled_product_orders`. Advisory locks per product order serialise the two paths.
* A delete order that is `failed` or `cancelled` terminates nothing (a failed take-down keeps the service `active`: the configuration may
  still run). A delete item that names no service (`terminates` missing or incomplete) or an item without an id makes the event
  invalid: it is dead-lettered (`q.service.inventory.dlq`).

## 2. REST API (read only)
`GET /tmf-api/serviceInventory/v4/service` (`offset`, `limit` <= 500 default 100, newest first,
`X-Total-Count` = every match for the filters, `X-Result-Count` = this page's size;
`relatedParty.id=<customerId>` lists one customer's services, `state=<state>` keeps one TMF638
state: `feasibilityChecked`, `designed`, `reserved`, `inactive`, `active` or `terminated`; the
filters combine; an empty or unknown value is 400, never "everything") and
`GET .../service/{id}` (an unknown or non-UUID id is 404; with `relatedParty.id` a service of
another customer is 404 too). Fields: `id`, `href`, `state`, `startDate` (when the service was
recorded), `serviceSpecification` (`id`), `relatedParty` (the customer), `serviceOrderItem`
(`serviceOrderId`, `itemId`, `itemAction`), `@type`. There is no POST: services exist only as the
result of a completed service order; POST, PUT, PATCH and DELETE on the collection or on one service answer `405`
with `Allow: GET` (after the token check, a `401` without a token) and a JSON `{code: methodNotAllowed, reason}`; an unknown path stays `404`.

**TMF638 shape (decision, `gap-025-service-inventory-management-followups`).** `serviceOrderItem` is the
TMF638 v4 Service field (a list of RelatedServiceOrderItem: `serviceOrderId`, `itemId`, `itemAction`); the name is right.
The stored `productOrderId` is **not exposed**: TMF638 v4 `relatedEntity` (RelatedEntityRefOrValue) refers to a
service entity, so a product order reference there would not conform, and a product inventory link needs
Product Inventory's item id, which this service never receives (it has the product order id only). A consumer
joins product to service through the service order (`serviceOrderItem.serviceOrderId`, whose `orderId` is the
product order) until a conformant reference exists. Fields intentionally **omitted in this slice**:
`serviceCharacteristic` (the event carries no configured characteristics), `supportingResource` (resources are
in Resource Inventory and the event does not link them) and `serviceType`, plus `name`, `category`, `endDate`
and `supportingService`. `active` and `terminated` (the product order was cancelled) are
produced; the other states are accepted as filter values for the lifecycle that follows.

**Authentication** (`pkg/apiauth`, `docs/architecture/API_AUTH.md`). Every path but the probes
(`GET /healthz`, `/readyz`, `/health`) needs a valid bearer JWT; an unknown path is a `401` too, so it
is not a map of the API. The service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`
(checked before the database is opened). The scope is checked before the query string or the id is read.

| Scope | Allows |
| --- | --- |
| `service:read` | a customer's own services: the token needs the customer claim, and a service is the customer's when its `relatedParty` customer is that claim |
| `service:read:any` | every customer's services: operators and calling services |

Ownership: a customer lists its own services (the `relatedParty.id` filter may be left out or name
itself); naming another customer is `403` whether or not it has services, an empty `relatedParty.id=`
is `400` (never "everyone", for an operator too). A service by id of another customer, or one without a
customer, answers the same `404` as an unknown id. An operator may list every customer's services
(filter optional) and read any id; the earlier `relatedParty.id` scoping of a get by id is gone, the
token carries the customer now. A missing scope (or a customer token without the customer claim) is
`403` with `error="insufficient_scope"`. The API only reads, so it writes no audit row (the event
consumers' writes keep their audit user) and `X-User-ID` is ignored. No service calls the API today
(Order Management and the BFF do not read it); a caller adds a client-credentials token with
`pkg/apiauth` and the `service:read:any` scope, or passes the customer's own token.

## 2.1 Customer erasure (`real-gdpr-erasure-service-inventory`)

Contract: `docs/architecture/PERSONAL_DATA.md` section 4; event: `docs/interfaces/customer-erasure.json`.

* **Event consumed**: `evt.customer.deleted` (`{"id"}`) from `customer.events`, on the service's own durable
  queue `q.service-inventory.customer.erasure` (name configurable with `ERASURE_QUEUE`). A malformed body is
  dead-lettered without retries; any database or publishing failure is retried; the message is acknowledged
  after the commit only.
* **One transaction** (`EraseCustomer`): `services.customer_id` of the customer becomes one fresh
  `erased-<uuid>` per erase; the rest of the row is kept, **whatever the state**. A service of the customer
  may still be `active` (it describes a network resource that exists) and is kept as an anonymous operational
  record; it is not deleted. Then `audit.redact_subject` redacts the audit rows in place (keeps only ids,
  specification, state and dates; `saga_id` is dropped; the customer's own `user_name` is pseudonymised), and the
  ledger `erased_customers` gets `HMAC(customer id)`. `cancelled_product_orders` and `terminated_service_items`
  hold order ids only, and there is no outbox, so nothing else is erased or scrubbed.
* **Idempotent**: a second delivery changes nothing and still publishes `evt.privacy.customer.erased` (outcome
  `erased`, or `nothing_found` when no service was anonymised). The confirmation is published directly after the
  commit, without the inbound identity (the kit's `ConfirmationPublisher`).
* **Late writes** (4.5): a completed service order of an erased customer is still stored (the service exists),
  under a tombstone owner, audited as `system.service-inventory`; the customer lock
  (`pg_advisory_xact_lock` on the ledger ref) serialises it against the erase. Terminations and cancels name no
  customer and need no ledger check.
* **Startup**: `ERASURE_REF_KEY` is required unless `APP_ENV` is `dev`, `development`, `test` or `local`.
* **Erasure topology (not yet in `scripts/rabbitmq/definitions.json`)**: that file and tmf-gitops are shared and
  were not edited by this task. Before this version is deployed where queues are declared passively
  (`RABBITMQ_PASSIVE_DECLARE=true`), provision: queue `q.service-inventory.customer.erasure` with
  `x-dead-letter-exchange` `q.service-inventory.customer.erasure.dlx`, the fanout exchange `.dlx`, the queue
  `q.service-inventory.customer.erasure.dlq` bound to it, and the binding `customer.events` ->
  `q.service-inventory.customer.erasure` (`evt.customer.deleted`). Without them the service does not start. Tracked in
  `real-gdpr-erasure-service-inventory-followups`.
* Migrations `000005` (ledger) and `000006` (audit redaction, actor pseudonymisation on) are the kit's templates
  behind `SET LOCAL lock_timeout`; `TestMigrations000005And000006AreTheKitsTemplates` pins them.
* The function finds the subject's audit rows through three expression indexes on `audit.logged_actions`
  (`original_data ->> 'customer_id'`, the same on `new_data`, and `user_name`; migrations `000007` to `000009`, one
  `CREATE INDEX CONCURRENTLY` file each, the kit's `AuditRedactIndexMigrations`) instead of reading every audit row
  (measured by the kit: 4 to 6 s over 1 000 000 audit rows scanning, 13 to 24 ms indexed); migration `000010`
  re-renders it with `IndexedLookup`. Rolling back past `000010` needs nothing: the older function is correct with
  the indexes, only slow; a failed index build leaves an `INVALID` index to drop by hand (MIGRATIONS.md s.3).
  `audit_index_migrations_test.go` pins the files to the kit's rendering and the upgrade with audit rows in place.

## 3. Operation
* `DB_URL`, `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (required; `CUSTOMER_ID_CLAIM_KEY` optional, see
  `pkg/apiauth`), `RABBITMQ_URL`, `HTTP_PORT` (default 8080; the REST API and the probes
  `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of `pkg/dbpool`; `ERASURE_REF_KEY`, `APP_ENV` and `ERASURE_QUEUE` (section 2.1).
* Compose database `tmf_service_inventory_db` (`scripts/db-init.sql`, fresh volume only), host
  port `SERVICE_INVENTORY_PORT` (default 8100).
* Not covered here (follow-up tasks): the Helm chart and gitops deployment
  (`gap-025-service-inventory-chart`; it must carry `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`, see
  `gap-025-service-inventory-api-auth-chart-env`), service lifecycle states beyond `active` and `terminated`, and modify/delete actions (with `gap-025-service-activation-followups`), the BFF/UI.
