# Architecture: Product Inventory Service

## Overview
Product Inventory is the TMF637 "what the customer owns" component of the order-to-cash scope
(`docs/ANALYSIS.md` s.2.3, owner answer D to Q1, task `gap-025-order-to-cash-scope`). First slice:
when an order completes it stores the customer's products and serves them over a read-only TMF637
REST API. Hexagonal layout like the other Postgres services (`internal/core`, `internal/usecase`,
`internal/adapter`), PostgreSQL via GORM, golang-migrate migrations. It publishes no events yet, so
there is no outbox.

## 1. Flow

```
ex.domain.order  evt.order.management.completed {sagaId, orderId, cartId, customerId, items}
                 -> q.product.inventory -> one Product (status created) per item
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

## 2. REST API (read only)
`GET /tmf-api/productInventory/v4/product` (`offset`, `limit` <= 500, newest first,
`X-Total-Count` = every match for the filter, `X-Result-Count` = this page's size, `relatedParty.id=<customerId>` for one customer's products) and
`GET .../product/{id}`; an unknown or non-UUID id is 404. Fields: `id`, `href`, `status`
(`created`), `creationDate`, `productOffering` (the cart item's `offeringId`), `relatedParty` (the
customer), `productOrderItem` (`productOrderId`, `orderItemId`), `productCharacteristic`
(`quantity`). There is no POST: products exist only as the result of an order.

**Authorisation.** The service itself does not authenticate: no backend service validates a JWT yet
(that is `gap-010-jwt-roles-scopes-authorization` / `gap-010-backend-scope-enforcement`), so it must
be reachable only from inside the cluster / compose network (it is published on `127.0.0.1` in
compose for development only) and has no gateway route. A customer reads their own products through
the BFF, which is the enforcement point: `GET /api/me/products[/{id}]` resolves the customer from
the verified JWT email (party, then customer; the id is never taken from the request) and forwards
it as `relatedParty.id`. The service honours that scope: on the list it filters, on `GET {id}` it
answers 404 for a product of another customer (indistinguishable from a missing one), and an empty
`relatedParty.id` is 400 rather than "everyone". Without the parameter the API is unscoped (the
internal view). The BFF reaches the service at `PRODUCT_INVENTORY_URL` (compose sets
`http://product-inventory:8080`; the BFF default is empty, which leaves the routes unregistered, so
a deployment without Product Inventory, e.g. the Helm chart before
`gap-025-product-inventory-chart`, answers 404 rather than 502).

## 3. Operation
* `DB_URL` (required), `RABBITMQ_URL`, `HTTP_PORT` (default 8080; the REST
  API and the probes `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of
  `pkg/dbpool`.
* Compose database `tmf_product_inventory_db` (`scripts/db-init.sql`, fresh volume only), host port
  `PRODUCT_INVENTORY_PORT` (default 8085).
* Not covered here: the Helm chart and gitops deployment (`gap-025-product-inventory-chart`),
  activation and the later TMF637 lifecycle states (they arrive with service activation and the
  service inventory), the self-service page (`gap-025-product-inventory-customer-products-ui`), JWT
  validation in the service itself (gap-010).
