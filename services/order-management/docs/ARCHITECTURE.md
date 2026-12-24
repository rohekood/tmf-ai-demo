# Architecture: Order Management Service

## Overview
Order Management is the third participant of the checkout saga (`docs/design/04_order_capture_saga.md`
s.2) and a real TMF622 Product Ordering service (owner answer D to Q1, task
`gap-025-order-to-cash-scope`): it stores the order the saga creates and tells POCV, which then
completes the saga. POCV never creates orders itself. Hexagonal layout like the other Postgres services
(`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM, golang-migrate
migrations, transactional outbox.

## 1. Flow

```
ex.domain.order  cmd.order.management.create  -> q.order.management  -> store ProductOrder
                 evt.order.management.created <- outbox {sagaId, orderId}  (consumed by POCV's q.pocv.saga)
```

* The command is the cart payload plus `sagaId` (`docs/interfaces/order-management.json`). The
  order is stored with the whole payload (JSONB), its `cartId` and `customerId`, state
  `acknowledged`.
* The reply echoes the command's `sagaId` and carries the new order's UUID. POCV drops a reply
  missing either field, so both are always set; POCV's `HandleOrderCreated` records `orderId` and
  completes the saga.
* The order and its outbox row are written in **one transaction**; the outbox worker relays
  the row to `ex.domain.order` (at-least-once), re-attaching only the stored `user`, `X-User-ID` and
  `X-Correlation-ID` headers (never an Authorization).
* **Idempotency**: `product_orders.saga_id` is unique. A redelivered command inserts nothing
  (`ON CONFLICT DO NOTHING`), reads back the order of that saga and queues the reply again with the
  *first* order's id, so POCV always hears about one order per saga.
* A command that can never succeed (not JSON, `sagaId` not a UUID) is dead-lettered
  (`rabbitmq.Permanent`) to `q.order.management.dlq`; any other failure is retried by the consumer.

Queue, dead-letter exchange/queue and bindings are provisioned by `scripts/rabbitmq/definitions.json`
(pinned by `cmd/server/topology_test.go`). The queue is named for the service, not the command:
`cmd.order.management.cancel` joins it in `gap-005-order-management-cancel-handler`.

## 2. REST API (read only)
`GET /tmf-api/productOrderingManagement/v4/productOrder` (`offset`, `limit` <= 500, newest first,
`X-Result-Count`) and `GET .../productOrder/{id}`; unknown or non-UUID id is 404. Fields: `id`,
`href`, `externalId` (the saga id), `state`, `orderDate`, `cartId`, `relatedParty` (the customer),
`productOrderItem` (the cart's items). There is no POST: orders exist only as the result of a
saga. The API has no authentication and no gateway route yet (published on `127.0.0.1` in the
compose stack only); the BFF/UI integration is a follow-up.

## 3. Operation
* `DB_URL` (required), `RABBITMQ_URL`, `HTTP_PORT` (default 8080; the REST API and the probes
  `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_order_management_db` (`scripts/db-init.sql`, fresh volume only).
* Not covered here: the cancel handler (`gap-005-order-management-cancel-handler`), the Helm chart
  and gitops deployment (follow-up on this board), BFF/UI access to orders.
