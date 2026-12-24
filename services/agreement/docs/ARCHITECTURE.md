# Architecture: Agreement Service

## Overview
Agreement Management is the TMF651 "what the customer agreed to" component of the order-to-cash
scope (`docs/ANALYSIS.md` s.2.2, owner answer D to Q1, task `gap-025-order-to-cash-scope`). First
slice: when an order is accepted it stores one customer agreement for it (terms, validity,
signature state), linked to the product order, and serves it over a TMF651 REST API on which the
customer signs or declines it. Hexagonal layout like the other Postgres services (`internal/core`,
`internal/usecase`, `internal/adapter`), PostgreSQL via GORM, golang-migrate migrations. It
publishes no events yet, so there is no outbox. It is modelled on `services/product-inventory`
(same consumer, order source and reconciler).

## 1. Flow

```
ex.domain.order  evt.order.saga.status.changed -> q.agreement -> status == COMPLETED ?
                 GET Order Management /tmf-api/productOrderingManagement/v4/productOrder/{orderId}
                 -> one Agreement (signature state awaiting) for the order
PATCH .../agreement/{id}  {"agreementAuthorization":[{"state":"signed"}]}  -> signed | declined
```

* **Which event, and why.** "Order acceptance" is the checkout saga reaching `COMPLETED` (inventory
  reserved, payment authorised, Order Management created the order,
  `docs/design/04_order_capture_saga.md`), the same trigger as Product Inventory. Other statuses
  are ignored. Rejected: `evt.order.management.created` (the order is stored before payment and
  saga completion are known, so an agreement could exist for an order that is then compensated) and
  `evt.quote.accepted` (a quote is not an order; the order handover is a separate, open task,
  `gap-025-quote-accepted-order-handover`). When Order Management itself completes and publishes
  orders (`gap-025-product-inventory-order-completed-event`) this service follows the same switch.
* **Why the order is read back.** The saga event carries neither customer nor items, so the service
  reads the order from Order Management's REST API (`ORDER_MANAGEMENT_URL`, default
  `http://order-management:8080`), forwarding the correlation id, exactly as Product Inventory does
  (its architecture doc has the rejected alternatives).
* **Idempotency**: `agreements.order_id` is unique, so an agreement is linked to exactly one
  product order and a redelivered event inserts nothing (`ON CONFLICT DO NOTHING`), keeping the
  first delivery's agreement id and signature state.
* **Errors and reconciliation** are Product Inventory's: a message that can never succeed (not
  JSON, COMPLETED without a UUID `orderId`, an unknown or rejected order, items that are not a
  JSON array) is dead-lettered to `q.agreement.dlq`; any other failure is retried by the consumer
  and, before it is returned, the order is recorded in `pending_orders`, which `worker.Reconciler`
  (every `RECONCILE_INTERVAL`, default 1m, 100 orders per sweep) retries through the same
  idempotent path until it succeeds or `PENDING_ORDER_TTL` (default `168h`) passes.
* The writes (creation and signature) are audited (`audit.logged_actions`) as the acting user
  the messaging layer carries (`X-User-ID` of the saga event), else `system.agreement`. The REST
  PATCH carries no identity until the API is authenticated, so a signature is audited as
  `system.agreement` for now.

Queue, dead-letter exchange/queue and binding are provisioned by `scripts/rabbitmq/definitions.json`
(pinned by `cmd/server/topology_test.go`). The contract is `docs/interfaces/agreement.json`
(pinned by `internal/usecase/contract_test.go`).

## 2. The agreement
* **Terms**: `domain.StandardTerms()`, the one standard customer agreement of the first slice (no
  per-offering terms). They are copied into the row (`terms` JSONB), so changing them later never
  rewrites an agreement already signed. TMF651 attaches terms to items: every `agreementItem`
  (one per order item: `id` is the order item's id, `productOffering` the offering id) carries
  them; an order without items yields one item that carries only the terms.
* **Validity**: `validFor` runs from creation for `AGREEMENT_VALIDITY` (Go duration, default
  `720h`). It can only be signed or declined within it (409 `agreementExpired` after).
* **Signature state** (`agreementAuthorization[0].state`): `awaiting` -> `signed` | `declined`, once.
  The TMF651 `status` is derived, not stored: `inProgress` while awaiting, `approved` when signed,
  `rejected` when declined. Answering the same way again is a 200 that changes nothing (the first
  answer, its date and representation are kept, so a retried PATCH is safe); answering the other
  way is 409 `invalidTransition`. The update is conditional on the stored state
  (`UPDATE ... WHERE signature_state = <the state read>`), so two concurrent answers cannot both
  win. `signatureRepresentation` is `digital` (default) or `written`; `date` is when it was answered.
* **Link to the order**: `productOrder: {id, href}` (an extension: TMF651 has no order reference);
  filter with `productOrder.id`. The agreement does not look the order up again after creation.

## 3. REST API
`GET /tmf-api/agreementManagement/v4/agreement` (`offset`, `limit` <= 500, newest first,
`X-Result-Count`, `engagedParty.id=<customerId>`, `productOrder.id=<orderId>`),
`GET .../agreement/{id}` (an unknown or non-UUID id is 404) and
`PATCH .../agreement/{id}` with
`{"agreementAuthorization":[{"state":"signed"|"declined","signatureRepresentation":"digital"|"written"}]}`;
any other field or shape is 400. There is no POST and no DELETE: an agreement exists as the result of
an order and is a record, so TMF651's create and delete are deliberately not offered; there is no
PATCH of terms or validity either (a changed agreement would be a new version, a later slice).

**No authentication yet.** No backend service validates a JWT (Auth0 validation lives in the BFF's
`internal` auth package and the services behind it trust the cluster network), so, like Product
Inventory and Quote, the API is published on `127.0.0.1` in the compose stack only and must not be
exposed beyond the cluster. Since the PATCH writes, this matters more here than for the read-only
services. Authentication and customer-scoped access wait for `gap-010-backend-scope-enforcement`
and are the follow-up task `gap-025-agreement-read-api-auth`.

## 4. Operation
* `DB_URL` (required), `RABBITMQ_URL`, `ORDER_MANAGEMENT_URL`, `AGREEMENT_VALIDITY`,
  `RECONCILE_INTERVAL`, `PENDING_ORDER_TTL`, `HTTP_PORT` (default 8080; the API and the probes
  `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_agreement_db` (`scripts/db-init.sql`, fresh volume only), host port
  `AGREEMENT_PORT` (default 8087).
* Not covered here: the Helm chart and gitops deployment (`gap-025-agreement-chart`,
  `raise-gitops-agreement-deployment-items`), authentication (`gap-025-agreement-read-api-auth`),
  BFF/UI access, agreement versions and per-offering terms, TMF651 AgreementSpecification.
