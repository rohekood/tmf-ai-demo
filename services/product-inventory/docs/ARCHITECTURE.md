# Architecture: Product Inventory Service

## Overview
Product Inventory is the TMF637 "what the customer owns" component of the order-to-cash scope
(`docs/ANALYSIS.md` s.2.3, owner answer D to Q1, task `gap-025-order-to-cash-scope`). First slice:
when an order completes it stores the customer's products and serves them over a read-only TMF637
REST API. Hexagonal layout like the other Postgres services (`internal/core`, `internal/usecase`,
`internal/adapter`), PostgreSQL via GORM, golang-migrate migrations. It publishes no events yet, so
there is no outbox. It also ends a product when its termination order says so (s.1.1).

## 1. Flow

```
ex.domain.order  evt.order.management.completed {sagaId, orderId, cartId, customerId, items}
                 -> q.product.inventory -> one Product (status created) per item
                 evt.order.management.termination.requested {sagaId, orderId, customerId, terminationDate, items}
                 -> q.product.inventory -> each named Product becomes terminated, with its termination date
```

* **What "the order completes" means.** Until the fulfilment components exist (decomposition,
  service orders, activation), the order completes when the checkout saga does. The order of
  record, Order Management, completes it: it consumes the saga's `evt.order.saga.status.changed`
  with `status: COMPLETED` (inventory reserved, payment authorised, order stored), marks the order
  `completed` and publishes `evt.order.management.completed` through its transactional outbox
  (`services/order-management/docs/ARCHITECTURE.md` s.1.2, `docs/interfaces/order-management.json`).
  Product Inventory does not read the saga's status event any more.
* **The event carries what the products need**: the customer (`customerId`) and the order's items
  exactly as the cart carried them (an empty `customerId` is still accepted, with a WARN carrying the
  orderId and sagaId), so the service has no synchronous dependency on Order
  Management. History: the service first read the order over REST (`ORDER_MANAGEMENT_URL`) because
  the saga event carries neither customer nor items, with a `pending_orders` reconciler for an Order
  Management outage; task `gap-025-product-inventory-order-completed-event` replaced both with the
  event (rejected: enriching the saga event, which changes POCV and its contract for every consumer).
* **Idempotency**: `products (order_id, order_item_id)` is unique (the item's own id, else its
  position). A redelivered event inserts nothing (`ON CONFLICT DO NOTHING`) and keeps the first
  delivery's product ids. Order Management publishes the event once per order, but the wire is
  at-least-once.
* **Errors**: a message that can never succeed (not JSON, an `orderId` that is not a UUID, items
  that are not a JSON array) is dead-lettered (`rabbitmq.Permanent`) to `q.product.inventory.dlq`;
  a database failure is retried by the consumer (4 retries over ~3.5 s), then dead-lettered like any
  failure. There is no reconciler: with the data in the event there is no dependency whose outage
  must be bridged, and a dead letter keeps the full event for an operator to replay.
* **The `pending_orders` table is gone**: migration `000004` drops it (task
  `gap-025-product-inventory-drop-pending-orders`), one release after the code stopped using it
  (expand/contract, so a rollback of the event switch still found the table). Its down migration
  recreates it exactly as `000003` defined it, empty. No deployment existed when it was dropped, so
  no rows were lost.
* The writes are audited (`audit.logged_actions`) as the saga's user (`X-User-ID`), else
  `system.product-inventory`.

Queue, dead-letter exchange/queue and binding are provisioned by `scripts/rabbitmq/definitions.json`
(pinned by `cmd/server/topology_test.go`). The contract is `docs/interfaces/product-inventory.json`
(pinned by `internal/usecase/contract_test.go`).

### 1.1 Termination (`evt.order.management.termination.requested`, `real-product-termination-order`)
A customer ended their product through `POST .../productOrder` with `action: delete` (`services/order-management/docs/ARCHITECTURE.md`
s.1.7). The same queue and consumer carry the event (the one binding is added next to the completed event's in
`scripts/rabbitmq/definitions.json`, pinned by `cmd/server/topology_test.go`); the handler is `HandleTerminationRequested`.
* Each item's `product.id` is locked (`SELECT ... FOR UPDATE`) and set to `status = terminated`, `termination_date = terminationDate`
  (migration `000005`: a CHECK constraint keeps `status = 'terminated'` and a termination date together), in one transaction, audited
  like the creation. A product already terminated is skipped, so a redelivery or a second termination changes nothing and **the first
  date stands**. The row is never deleted: the customer's history, and the later invoices that name the product, stay readable.
* **Defence in depth.** The event names the customer that owns the products (Order Management checked it at the API); the service checks
  it again against the row's customer, so a forged or confused event cannot end another customer's product. A product of another
  customer, an unknown product, an event that is not JSON, an `orderId` or product id that is not a UUID, no customer or date, or an
  item that is not a `delete` is dead-lettered (`rabbitmq.Permanent`, `q.product.inventory.dlq`) and **nothing** of the event is applied
  (one transaction); a database failure is retried.
* **Order matters on one queue.** `main.go` subscribes the completed event first and the termination second, on the one consumer, so a
  termination never races ahead of the creation it follows.

## 2. REST API (read only)
`GET /tmf-api/productInventory/v4/product` (`offset`, `limit` <= 500, newest first,
`X-Total-Count` = every match for the filter, `X-Result-Count` = this page's size, `relatedParty.id=<customerId>` for one customer's products) and
`GET .../product/{id}`; an unknown or non-UUID id is 404. Fields: `id`, `href`, `status`
(`created`, or `terminated`), `creationDate`, `terminationDate` (only on a terminated product), `productOffering` (the cart item's `offeringId`), `relatedParty` (the
customer), `productOrderItem` (`productOrderId`, `orderItemId`), `productCharacteristic`
(`quantity`). There is no POST: products exist only as the result of an order.

**Authentication and authorisation** (`real-product-inventory-api-auth`; mechanism and conventions
`docs/architecture/API_AUTH.md`). Every request needs a bearer JWT of the configured issuer and
audience (RS256, JWKS, expiry): `apiauth.Middleware` answers `401` (`WWW-Authenticate: Bearer`) for a
missing or invalid token, also for an unknown path; the probes `/healthz`, `/readyz` and `/health`
stay open. A product record is personal data of the customer, so what a caller reads depends on its
scope:

| Scope | Allows |
| --- | --- |
| `product:read` plus the customer claim | the token's own products only: the list is implied to be its own (`relatedParty.id` may be omitted; naming another customer is `403`) and `GET {id}` of a product of another customer, of no customer or of an unknown id is the same `404 {code:notFound}` (no existence leak) |
| `product:read:any` | every product, the list with or without the `relatedParty.id` filter (operators, and the service credentials of the BFF and Recommendation) |

A token without either scope, or with `product:read` but no customer claim (the claim is
`https://tmf.rohekood.com/customer_id`, `CUSTOMER_ID_CLAIM_KEY` overrides the name), is `403` with
`WWW-Authenticate: ... error="insufficient_scope"`; the scope is checked before the query is validated,
so a caller without it learns nothing from a `400`. An empty `relatedParty.id` is still `400` rather
than "everyone". The service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (a plain-`http`
issuer is refused with `APP_ENV=production` or in Kubernetes).

**Callers.** A customer reaches its products through the BFF, which is still the customer-scoping
point: `GET /api/me/products[/{id}]` resolves the customer from the verified JWT email (party, then
customer; the id is never taken from the request) and forwards it as `relatedParty.id`, reading as
itself with a client-credentials token for `product:read:any` (`PRODUCT_INVENTORY_CLIENT_ID` /
`_SECRET`, required whenever `PRODUCT_INVENTORY_URL` is set; the caller's own token carries no customer
id yet, `real-auth0-customer-id-claim`). Recommendation reads a customer's holdings the same way
(`AUTH_TOKEN_URL`, `AUTH_AUDIENCE`, `PRODUCT_INVENTORY_CLIENT_ID`/`_SECRET`, see its ARCHITECTURE.md s.5).
The BFF reaches the service at `PRODUCT_INVENTORY_URL` (compose sets `http://product-inventory:8080`; the
BFF default is empty, which leaves the routes unregistered, so a deployment without Product Inventory,
e.g. the Helm chart before `gap-025-product-inventory-chart`, answers 404 rather than 502). A rejected
service credential is a generic `502` on the BFF routes. The blast radius of the two `product:read:any`
credentials and the network policy to restrict them are in `API_AUTH.md` (Operational notes).

## 3. Operation
* `DB_URL` (required), `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (required, s.2), `APP_ENV`, `RABBITMQ_URL`, `HTTP_PORT` (default 8080; the REST
  API and the probes `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of
  `pkg/dbpool`.
* Compose database `tmf_product_inventory_db` (`scripts/db-init.sql`, fresh volume only), host port
  `PRODUCT_INVENTORY_PORT` (default 8085).
* Not covered here: the Helm chart and gitops deployment (`gap-025-product-inventory-chart`),
  activation and the later TMF637 lifecycle states (only `created` and `terminated` exist so far) (they arrive with service activation and the
  service inventory), the self-service page (`gap-025-product-inventory-customer-products-ui`).

## 4. Known limitations
* The identity provider does not emit the customer claim yet (`real-auth0-customer-id-claim`), so
  `product:read` works only for tokens that carry it (the dev-auth issuer's `customerId`); until then
  the BFF reads with its service credential. The role model that grants the scopes to people is
  `gap-010-jwt-roles-scopes-authorization`.
* Tokens are not revocable before they expire; the JWKS is cached for five minutes
  (`docs/architecture/API_AUTH.md`).
* No audit of who read which product beyond the request log; the service has no read-side audit trail.
* The chart and network policy that keep the service reachable only by its callers are
  `gap-025-product-inventory-chart` (gitops on hold).
