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
  orders yet; the cancel handler is being added there at the same time).
* **Idempotency**: `products (order_id, order_item_id)` is unique (the item's own id, else its
  position). A redelivered event inserts nothing (`ON CONFLICT DO NOTHING`) and keeps the first
  delivery's product ids.
* **Errors**: a message that can never succeed (not JSON, COMPLETED without a UUID `orderId`, an
  order Order Management does not know, items that are not a JSON array) is dead-lettered
  (`rabbitmq.Permanent`) to `q.product.inventory.dlq`; any other failure, including an unreachable
  Order Management, is retried by the consumer.
* The writes are audited (`audit.logged_actions`) as the saga's user (`X-User-ID`), else
  `system.product-inventory`.

Queue, dead-letter exchange/queue and binding are provisioned by `scripts/rabbitmq/definitions.json`
(pinned by `cmd/server/topology_test.go`). The contract is `docs/interfaces/product-inventory.json`
(pinned by `internal/usecase/contract_test.go`).

## 2. REST API (read only)
`GET /tmf-api/productInventory/v4/product` (`offset`, `limit` <= 500, newest first,
`X-Result-Count`, `relatedParty.id=<customerId>` for one customer's products) and
`GET .../product/{id}`; an unknown or non-UUID id is 404. Fields: `id`, `href`, `status`
(`created`), `creationDate`, `productOffering` (the cart item's `offeringId`), `relatedParty` (the
customer), `productOrderItem` (`productOrderId`, `orderItemId`), `productCharacteristic`
(`quantity`). There is no POST: products exist only as the result of an order. The API has no
authentication and no gateway route yet (published on `127.0.0.1` in the compose stack only).

## 3. Operation
* `DB_URL` (required), `RABBITMQ_URL`, `ORDER_MANAGEMENT_URL`, `HTTP_PORT` (default 8080; the REST
  API and the probes `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of
  `pkg/dbpool`.
* Compose database `tmf_product_inventory_db` (`scripts/db-init.sql`, fresh volume only), host port
  `PRODUCT_INVENTORY_PORT` (default 8085).
* Not covered here: the Helm chart and gitops deployment (`gap-025-product-inventory-chart`),
  activation and the later TMF637 lifecycle states (they arrive with service activation and the
  service inventory), BFF/UI access, authentication of the read API.
