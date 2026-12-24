# Architecture: Account Payment Service

## Overview
Account Management (TMF666) and Payment Management (TMF676) are the first money components of the
order-to-cash scope (`docs/ANALYSIS.md` s.2.2, owner answer D to Q1, task
`gap-025-order-to-cash-scope`); they are grouped because each is tiny and they are coupled (a payment
is booked against a billing account). One **billing account per customer**, created by consuming Customer Management's
`evt.customer.created` or explicitly over a TMF666 REST API, and read over it, and **payment capture** against a **mock gateway**, with an
**idempotency key**, over a TMF676 REST API. Hexagonal layout like the other Postgres services
(`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM, golang-migrate
migrations; modelled on `services/agreement`.

**The saga is not touched.** The checkout saga (`services/pocv`) still authorises payments through
`mock-billing` over RabbitMQ (`cmd.payment.transaction.authorize`, `docs/interfaces/billing.json`).
Replacing that step with this service is a later split, task
`gap-025-account-payment-saga-payment-step`.

The service **consumes** `evt.customer.created` (section 1) and publishes nothing, so it has a
supervised consumer (`pkg/rabbitmq`, as `services/agreement`), no outbox, and one queue with its
dead-letter chain in `scripts/rabbitmq/definitions.json`.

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
* **How an account is created (decision).** Two ways, one result: explicitly by POST, and from
  `evt.customer.created` (next section), so every customer gets an account without a caller asking
  (the saga's payment step, `gap-025-account-payment-saga-payment-step`, needs one). Rejected:
  creating it on the customer's first order (needs the order event and an order-to-customer read, as
  Agreement Management does, and the account would not exist for a payment taken before). The customer
  id of a POST is not checked against Customer Management: it is the id the caller says.

### Consuming `evt.customer.created`
* **Contract.** Customer Management writes the event to its transactional outbox with the customer
  entity as the body and relays it to exchange `customer.events` (topic; `scripts/rabbitmq/definitions.json` forwards `evt.customer.#` from it to `tmf.events`, which party-management and pricing bind, see the note below), routing key `evt.customer.created`
  (`services/customer-management/internal/transport/rabbitmq`, `handlers.go`; it also publishes
  `evt.customer.updated`, `stateChange` and `deleted`, which this service does not consume: there is no
  account update or close). Only `id` and `name` are read; the rest is ignored (documented in
  `docs/interfaces/account-payment.json`).
* **Topology.** Queue `q.account.payment` bound to `customer.events` with that key, `x-dead-letter-exchange`
  `q.account.payment.dlx` (fanout) to `q.account.payment.dlq`, in `scripts/rabbitmq/definitions.json`;
  `cmd/server/topology_test.go` pins the consumed queue and the bindings against the definitions
  (`pkg/rabbitmq/topologytest`), and the file is in the topology test's recorded seams. Retries and
  dead-lettering are `pkg/rabbitmq`'s: a transient failure is retried 3 times with backoff, then
  dead-lettered.
* **Idempotent per customer id (decision).** The handler calls `EnsureAccount`, which is
  `CreateAccount` with `domain.ErrAccountExists` turned into success. The unique
  `billing_accounts.customer_id` and the `ON CONFLICT DO NOTHING` insert already make the creation
  atomic, so a redelivery, two replicas and the race with POST (either order) store one account: a POST
  after the event is 409 `accountExists`, an event after a POST leaves the POST's account as it is
  (no rename). Rejected: an advisory lock as the payment capture uses (it serialises a lookup, a call
  to a gateway and a save; here there is one atomic insert and nothing else to protect) and a
  processed-events table (the unique key is the dedupe key; a table would only repeat it).
* **What the account gets (decision).** The name is `Billing account of <customer name>` (cut on a
  character boundary to 255; `Billing account of customer <id>` when the event has no name), state
  `active`, no description, and **no currency**: the account stores none (a payment carries its own
  `unit`) and the customer entity has none to give, so inventing one (EUR) would be a guess. The
  customer's status is not looked at (a created customer gets its account).
* **One event, three consumers.** Customer Management publishes to `customer.events` only. This
  service binds that exchange directly; party-management (`party.events`) and pricing
  (`q.pricing.customer.sync`) bind `tmf.events`, which receives `evt.customer.#` through the
  exchange-to-exchange binding `customer.events` -> `tmf.events` in `definitions.json` (fixed by
  `gap-025-customer-created-exchange-mismatch`; before it only this queue received the event from
  the real publisher). `customer-management/internal/infrastructure/postgres/outbox_topology_test.go`
  pins that all three queues are reached from the publisher's exchange.
* **Malformed events are dead-lettered** (`rabbitmq.Permanent`, no retries): a body that is not a JSON
  object, an `id` or `name` that is not a string, or a missing, blank or over-long (255) id. A database
  failure is returned and retried.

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
* `DB_URL` (required), `RABBITMQ_URL` (default `amqp://guest:guest@localhost:5672/`),
  `HTTP_PORT` (default 8080; the API and the probes `/healthz`, `/readyz`, `/health` share it;
  readiness reports the database and the supervisor's current broker connection, not whether the
  consumer is subscribed: the consumer-health reporting of `pkg/health` `.WithConsumers` is adopted
  when it lands), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_account_payment_db` (`scripts/db-init.sql`, fresh volume only), host port
  `ACCOUNT_PAYMENT_PORT` (default 8089; 8088 is the demo UI).
* Not covered here: the Helm chart and gitops deployment (`gap-025-account-payment-chart`,
  `raise-gitops-account-payment-deployment-items`, which also carries the RabbitMQ topology), authentication
  (`gap-025-account-payment-api-auth`), reacting to `evt.customer.updated`/`deleted`, replacing the saga's
  mock-billing step, refunds/voids, account close or update, payment methods as a resource, BFF/UI
  access, Customer Bill / invoicing.
