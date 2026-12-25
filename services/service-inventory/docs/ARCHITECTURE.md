# Architecture: Service Inventory Service

## Overview
Service Inventory is the TMF638 "what services are running for the customer" component of the
order-to-cash scope (`docs/ANALYSIS.md` s.2.4, owner answer D to Q1, task
`gap-025-order-to-cash-scope`). First slice: when a service order completes it stores one active
service instance per order item and serves them over a read-only TMF638 REST API, filtered by
customer and state. Hexagonal layout like Product Inventory (`internal/core`, `internal/usecase`,
`internal/adapter`), PostgreSQL via GORM, golang-migrate migrations. It publishes no events, so
there is no outbox.

## 1. Flow

```
ex.domain.service  evt.service.order.state.changed {serviceOrder: {id, orderId, sagaId, customerId, state, serviceOrderItem[]}}
                   -> q.service.inventory -> one Service (state active) per "add" item, when state is completed
```

* **Only `completed` creates services.** Service Ordering publishes every state change; the
  consumer acknowledges and ignores `acknowledged`, `inProgress`, `failed` and `cancelled`
  (no service is created for an order that never completed). `completed` currently means the
  resource orders were allocated, until activation drives the end (`gap-025-service-ordering-activation`),
  so the services are recorded `active` as of that moment; an activation step may later create them
  `inactive` and activate them.
* **The event carries what the services need**: the customer (`customerId`, set when the service
  order came from a product order; a service order created over REST may have none: it is still
  accepted, with a WARN carrying the service order id and sagaId, and its services have no owner), the product order id
  (`orderId`, stored on the service for the later terminate-on-cancel work) and per item its id,
  action and `service.serviceSpecification.id`. No synchronous call is made to Service Ordering.
* **Idempotency**: `services (service_order_id, service_order_item_id)` is unique. A redelivered
  `completed` event inserts nothing (`ON CONFLICT DO NOTHING`) and keeps the first delivery's
  service ids; the wire is at-least-once. Only items with action `add` create a service (the only
  action Service Ordering has; modify and delete are follow-ups).
* **Errors**: a message that can never succeed (not JSON, a `completed` event whose `serviceOrder.id` is not
  a UUID or one of whose items has no id) is dead-lettered (`rabbitmq.Permanent`) to
  `q.service.inventory.dlq`; a database failure is retried by the consumer, then dead-lettered like
  any failure, keeping the full event for an operator to replay.
* The writes are audited (`audit.logged_actions`) as the saga's user (`X-User-ID`), else
  `system.service-inventory`.

Queue, dead-letter exchange/queue and binding are provisioned by `scripts/rabbitmq/definitions.json`
(pinned by `cmd/server/topology_test.go`, which also pins that Order Management's fulfilment queue
and this one are the only queues bound to the event). The contract is
`docs/interfaces/service-inventory.json` (pinned by `internal/usecase/contract_test.go` against
`docs/interfaces/service-ordering.json`).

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
result of a completed service order. Only `active` is ever produced in this slice; the other states
are accepted as filter values for the lifecycle that follows.

**Authorisation.** The service does not authenticate: no backend service validates a JWT yet
(`gap-010-jwt-roles-scopes-authorization`), so it must be reachable only from inside the
cluster / compose network (it is published on `127.0.0.1` in compose for development only). The
handler wiring in `cmd/server/main.go` carries a `TODO(gap-025-service-inventory-api-auth)`; the
follow-up task adds authentication and authorisation (operators read, a customer reads only their
own through the BFF) like its siblings.

## 3. Operation
* `DB_URL` (required), `RABBITMQ_URL`, `HTTP_PORT` (default 8080; the REST API and the probes
  `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_service_inventory_db` (`scripts/db-init.sql`, fresh volume only), host
  port `SERVICE_INVENTORY_PORT` (default 8100).
* Not covered here (follow-up tasks): the Helm chart and gitops deployment
  (`gap-025-service-inventory-chart`), authentication (`gap-025-service-inventory-api-auth`),
  terminating the services of a cancelled service order or product order
  (`gap-025-service-inventory-terminate-on-cancel`), service lifecycle states beyond `active` and
  modify/delete actions (with `gap-025-service-activation-followups`), the BFF/UI.
