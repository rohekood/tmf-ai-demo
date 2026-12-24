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
ex.domain.order  evt.order.saga.status.changed -> q.product.inventory -> status == COMPLETED ?
                 GET Order Management /tmf-api/productOrderingManagement/v4/productOrder/{orderId}
                 -> one Product (status created) per product order item
```

* **What "the order completes" means.** Until the fulfilment components exist (decomposition,
  service orders, activation), the order completes when the checkout saga does: POCV publishes
  `evt.order.saga.status.changed` with `status: COMPLETED` once inventory is reserved, payment
  authorised and Order Management has created the order (`docs/design/04_order_capture_saga.md`).
  Other statuses are ignored. `evt.order.management.created` is not used: it marks the order as
  stored, before payment and saga completion are known to the saga.
* **Why the order is read back.** The saga event carries `sagaId`, `cartId`, `status` and `orderId`
  only, neither the customer nor the items. The service reads the order from Order Management's
  REST API (`ORDER_MANAGEMENT_URL`, default `http://order-management:8080`), forwarding the
  correlation id. Rejected: enriching the saga event (changes POCV and its contract for every
  consumer) and a new order-completed event from Order Management (that service does not complete
  orders yet; the cancel handler is being added there at the same time). Decision (task
  `gap-025-product-inventory-management-followups`): keep the synchronous read for now; replacing it
  with an event carrying customer and items is the follow-up task
  `gap-025-product-inventory-order-completed-event`, which needs Order Management to complete
  orders first. The reconciler above covers the REST dependency's weakness meanwhile.
* **Idempotency**: `products (order_id, order_item_id)` is unique (the item's own id, else its
  position). A redelivered event inserts nothing (`ON CONFLICT DO NOTHING`) and keeps the first
  delivery's product ids.
* **Errors**: a message that can never succeed (not JSON, COMPLETED without a UUID `orderId`, an
  order Order Management does not know, items that are not a JSON array) is dead-lettered
  (`rabbitmq.Permanent`) to `q.product.inventory.dlq`; any other failure, including an unreachable
  Order Management, is retried by the consumer.
* **Reconciliation (Order Management outage).** The consumer retries a failure 4 times over ~3.5 s and
  then dead-letters the event, so a longer Order Management outage would lose the order's products.
  Before it returns a failure that may pass (Order Management unreachable or answering 5xx, a
  database error) the use case records the order in `pending_orders` (`order_id` primary key, so
  recording it again only refreshes `last_error`). `worker.Reconciler` (every `RECONCILE_INTERVAL`,
  default 1m, 100 orders per sweep, same shape as pricing's `PendingCartPruner`)
  retries each pending order through the same idempotent path as the consumer; success deletes the
  row (a redelivery that succeeds deletes it too). The sweep takes the least recently attempted
  rows first (`ORDER BY updated_at`; every failed retry refreshes `updated_at`), so a row that keeps
  failing rotates to the back and cannot starve newer ones. A row still failing `PENDING_ORDER_TTL`
  (default `168h`) after its first failure (`created_at`) is logged at error level (order, saga,
  last error) and dropped without a retry: its products were never created. An order that can never
  succeed is logged and dropped at once: unknown to Order Management (404), rejected by it with any
  other 4xx except 408 and 429 (`domain.ErrOrderRejected`), or items not a list. Order Management
  answering 408, 429, 5xx, or being unreachable is transient (retried until the TTL). No attempts
  column: a TTL bounds the retries by time, and migration `000003` is unchanged. Rejected: replaying
  `q.product.inventory.dlq` (needs broker-side get/republish plumbing and cannot tell a transient
  from a permanent dead letter) and listing completed orders from Order Management (it has no
  "completed" state or status filter yet, and a full scan would couple the sweep to its paging).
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
* `DB_URL` (required), `RABBITMQ_URL`, `ORDER_MANAGEMENT_URL`, `RECONCILE_INTERVAL` (Go duration,
  default `1m`), `PENDING_ORDER_TTL` (Go duration, default `168h`), `HTTP_PORT` (default 8080; the REST
  API and the probes `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of
  `pkg/dbpool`.
* Compose database `tmf_product_inventory_db` (`scripts/db-init.sql`, fresh volume only), host port
  `PRODUCT_INVENTORY_PORT` (default 8085).
* Not covered here: the Helm chart and gitops deployment (`gap-025-product-inventory-chart`),
  activation and the later TMF637 lifecycle states (they arrive with service activation and the
  service inventory), the demo-ui page (`gap-025-product-inventory-customer-products-ui`), JWT
  validation in the service itself (gap-010).
