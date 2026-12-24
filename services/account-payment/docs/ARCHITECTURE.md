# Architecture: Account Payment Service

## Overview
Account Management (TMF666) and Payment Management (TMF676) are the first money components of the
order-to-cash scope (`docs/ANALYSIS.md` s.2.2, owner answer D to Q1, task
`gap-025-order-to-cash-scope`); they are grouped because each is tiny and they are coupled (a payment
is booked against a billing account). First slice: one **billing account per customer**, created and
read over a TMF666 REST API, and **payment capture** against a **mock gateway**, with an
**idempotency key**, over a TMF676 REST API. Hexagonal layout like the other Postgres services
(`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM, golang-migrate
migrations; modelled on `services/agreement`.

**The saga is not touched.** The checkout saga (`services/pocv`) still authorises payments through
`mock-billing` over RabbitMQ (`cmd.payment.transaction.authorize`, `docs/interfaces/billing.json`).
Replacing that step with this service is a later split, task
`gap-025-account-payment-saga-payment-step`.

The service uses **no broker**: it neither consumes nor publishes events, so it has no consumer
supervisor, no outbox and no queue in `scripts/rabbitmq/definitions.json`.

## 1. Billing accounts
* `POST /tmf-api/accountManagement/v4/billingAccount` with
  `{"name"?, "description"?, "relatedParty":[{"id":"<customerId>","role":"customer"}]}` creates the
  customer's account (201, `Location`); `GET .../billingAccount/{id}` and
  `GET .../billingAccount?relatedParty.id=<customerId>` (plus `offset`, `limit` <= 500,
  `X-Result-Count`) read it. There is no PATCH and no DELETE yet.
* **One account per customer**: `billing_accounts.customer_id` is unique, so a second create for a
  customer is 409 `accountExists` (the insert is `ON CONFLICT DO NOTHING`, so concurrent creates store
  one). Not an idempotent create: a client that wants the existing account reads it with the
  `relatedParty.id` filter.
* The state is `active`; no currency is stored on the account (a payment carries its own `unit`).
* **How an account is created (decision).** Explicitly, by POST. Rejected: creating it from
  `evt.customer.created` (the event is published on `customer.events`, but consuming it adds a queue,
  a dead-letter queue, an idempotent consumer and a chart/definitions change for a first slice whose
  consumer of the account, the payment, has no caller yet; it is the follow-up
  `gap-025-account-payment-customer-created-consumer`), and creating it on the customer's first order
  (needs the order event and an order-to-customer read, as Agreement Management does, for no benefit
  while payments are not wired into the saga). The customer id is not checked against Customer
  Management: it is the id the caller says.

## 2. Payment capture
`POST /tmf-api/paymentManagement/v4/payment` with header `Idempotency-Key` and body
`{"name"?, "description"?, "amount":{"unit":"EUR","value":12.50}, "account":{"id":"<billingAccountId>"},
"paymentMethod":{"id":"<token>"}}`; `GET .../payment/{id}` and
`GET .../payment?account.id=<billingAccountId>` read payments.

* **Money**: `amount.value` is a plain positive decimal with at most two fraction digits (no exponent,
  at most 999,999,999.99), parsed from the JSON number's text, never through a float, and stored as
  integer minor units (`amount_minor BIGINT`) and rendered back exactly from them with integer arithmetic (`12.50`, `0.01`; never a float). A value that would need rounding is 400, not rounded.
  `unit` is an ISO 4217 code (three upper-case letters; not checked against the list).
* **Status**: `done` (captured) or `declined`; a decline is a stored result (201, `statusReason`), not
  an HTTP error. `authorizationCode` is the gateway's reference.
* **Mock gateway (decision).** `internal/adapter/gateway`, an in-process adapter behind
  `ports.Gateway`: deterministic, stateless, no network. It captures up to 1000.00 and declines above
  (the limit `mock-billing` uses) and always declines payment method `pm-declined`, so a decline can be
  provoked with a small amount; the reference is `mock-` plus a hash of account and key. Rejected: a
  new mock container (the task says none), and calling `mock-billing`: it is a RabbitMQ-only stand-in
  for the saga (commands in, events out, keyed by saga id) with no HTTP endpoint, so reusing it would
  need a new request-reply contract on the saga's exchange. A real provider replaces the adapter behind
  the same port; the per-key lock below already makes the call happen once under concurrency.
* **Idempotency (decision).** The key is scoped to the billing account: `(account_id,
  idempotency_key)` is unique in `payments`. Every stored payment carries `request_hash`, a SHA-256 of
  the account, name, description, payment method, currency and amount in minor units (not the key).
  * New key: the gateway is asked, the result is stored, **201** with `Location`.
  * Same key, same request: the stored payment is returned unchanged, **200** with
    `Idempotent-Replayed: true`; the gateway is not asked again (also for a declined payment).
  * Same key, another request: **422** `idempotencyKeyReused`. 422 (not 409) follows the IETF
    Idempotency-Key draft; 409 is left for a request that is still in flight, which cannot happen here
    because the mock answers synchronously.
  * Concurrent requests with one key (also across replicas) are serialised by a Postgres
    `pg_advisory_xact_lock` on a hash of `(account_id, key)`, held around lookup, gateway call and
    save, so the gateway is asked once: the others wait, then find the stored payment and are judged
    against it like a later retry (replay 200, or 422 for another body). The lock is released when
    the transaction ends or the connection dies, so a crashed request never blocks the key; a waiter
    stops waiting when its request context ends. Rejected: a pending claim row (needs a crashed-claim
    timeout and a 409 "in progress" response for waiters, a new contract state) and a plain
    `ON CONFLICT DO NOTHING` (kept as the last-line guard, but it lets every racer reach the gateway).
    The lock holds one pooled connection per waiting request, bounded by the server's concurrency.
  * A gateway error stores nothing (500), so the retry with the same key asks the gateway again.
  * The header is required: missing or malformed (1-255 visible ASCII characters) is 400. An unknown or
    non-UUID account is 422 `unknownAccount`.
* Both writes are audited (`audit.logged_actions`, triggers on `billing_accounts` and `payments`) as
  `system.account-payment`: the REST API carries no identity yet.

## 3. Interfaces
Contract: `docs/interfaces/account-payment.json` (pinned by
`internal/adapter/handler/contract_test.go`). Errors are `{code, reason}`: 400 `badRequest`, 404
`notFound`, 409 `accountExists`, 422 `unknownAccount` / `idempotencyKeyReused`, 500 `internalError`.

**No authentication yet.** No backend service validates a JWT, so, like Agreement and Quote, the API is
published on `127.0.0.1` in the compose stack only and must not be exposed beyond the cluster; since it
moves (mock) money this matters more than for a read-only service. Authentication and
customer-scoped access wait for `gap-010-backend-scope-enforcement` and are the follow-up task
`gap-025-account-payment-api-auth`.

## 4. Operation
* `DB_URL` (required), `HTTP_PORT` (default 8080; the API and the probes `/healthz`, `/readyz`,
  `/health` share it; readiness reports the database only), and the `DB_*` pool settings of
  `pkg/dbpool`.
* Compose database `tmf_account_payment_db` (`scripts/db-init.sql`, fresh volume only), host port
  `ACCOUNT_PAYMENT_PORT` (default 8089; 8088 is the demo UI).
* Not covered here: the Helm chart and gitops deployment (`gap-025-account-payment-chart`,
  `raise-gitops-account-payment-deployment-items`), authentication
  (`gap-025-account-payment-api-auth`), consuming `evt.customer.created`, replacing the saga's
  mock-billing step, refunds/voids, account close or update, payment methods as a resource, BFF/UI
  access, Customer Bill / invoicing.
