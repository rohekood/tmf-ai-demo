# Architecture: Quote Service

## Overview
Quote is the TMF648 "formal price offer" component of the order-to-cash scope (`docs/ANALYSIS.md`
s.2.1, owner answer D to Q1, task `gap-025-order-to-cash-scope`). First slice: create a quote from a
cart that Pricing priced, give it a validity window, and accept it. Hexagonal layout like the other
Postgres services (`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM,
golang-migrate migrations. It publishes `evt.quote.accepted` through a transactional outbox (s.6).

## 1. Where the priced cart comes from (decision)
`docs/design/01_architecture_eda.md` and `03_cart_pricing_flow.md` make Pricing the owner of prices
and the cart the holder of its priced result: Pricing answers `cmd.cart.price.update`, the cart
applies it and publishes **`evt.cart.session.priced`** carrying the whole priced cart. Quote consumes
that existing event into its own replica (`priced_carts`, one row per cart) and never calls Pricing
or the cart synchronously.

* Rejected: a REST/RPC read of the cart or of Pricing at quote time (a new synchronous dependency
  that breaks the design's "pure EDA, no RPC" rule and makes quote creation fail when the cart
  service is down); asking Pricing to price again for a quote (changes `services/pricing`, which
  another task is changing, and duplicates the pricing rules).
* The replica row is replaced only by the same or a newer cart `version`
  (`WHERE priced_carts.version <= excluded.version`): redelivery and reordering are harmless.
* The event is only published with `CART_PRICING_SOURCE=pricing` (compose default, **off** in the
  chart until Pricing is deployed); with inline pricing no cart is quotable.
* Queues `q.quote.cart.priced` (bound to `ex.domain.commerce` with `evt.cart.session.priced`) and
  `q.quote.cart.updated` (with `evt.cart.session.updated`, s.7), each with a dead-letter queue, are
  provisioned by `scripts/rabbitmq/definitions.json` (pinned by
  `cmd/server/topology_test.go`). A payload that is not JSON or has no cart id is dead-lettered
  (`rabbitmq.Permanent`); a database failure is retried. Contract: `docs/interfaces/quote.json`
  (pinned by `internal/usecase/contract_test.go`, including the cart's JSON tags).

## 2. Quote lifecycle
```
POST {cartId}  -> quote (approved), snapshot of the priced cart, validFor = now .. now+QUOTE_VALIDITY
PATCH {state: accepted} -> accepted (idempotent)
unaccepted and now >= validFor.endDateTime -> reads as cancelled, accept is 409 quoteExpired
```
* **Snapshot.** Items, totals (net, tax, gross, rate, currency), customer and cart version are
  copied into the quote; later cart changes do not alter it. A cart without items cannot be quoted.
* **Validity.** `QUOTE_VALIDITY` (Go duration, default `720h`, must be positive; an invalid value
  stops the service at start). Expiry is evaluated on read, not by a job: the stored state stays
  `approved` and the API reports `cancelled` (TMF648 has no expired state). The end of the window
  itself is already expired.
* **Accept is idempotent.** Accepting an accepted quote returns it unchanged, keeping the first
  acceptance time (`effectiveQuoteCompletionDate`), even after the validity ended. The write is
  `UPDATE ... WHERE state = 'approved'`, so concurrent accepts cannot overwrite each other.
* The writes are audited (`audit.logged_actions`) as the caller's user (`X-User-ID`), else
  `system.quote`.

## 3. REST API (`/tmf-api/quoteManagement/v4/quote`)
`POST` (body `{cartId}`, 201 + Location; 400 bad body; 409 `cartNotPriced`, 409 `cartPricingPending`), `GET` (`offset`,
`limit` <= 500, newest first, `X-Result-Count`, `relatedParty.id=<customerId>`), `GET /{id}`
(unknown or non-UUID id is 404), `PATCH /{id}` (`{"state":"accepted"}` only; 409 `quoteExpired`).
Fields: `id`, `href`, `state`, `quoteDate`, `validFor`, `effectiveQuoteCompletionDate`, `cartId` and
`cartVersion` (vendor extensions: the cart and the cart version the prices are for), `relatedParty`, `quoteItem` (`productOffering`, `quantity`, unit net price as
`dutyFreeAmount`), `quoteTotalPrice` (`dutyFreeAmount` net, `taxIncludedAmount` gross, `taxRate`).
Errors are `{code, reason}`. The API has no authentication and no gateway route yet (published on
`127.0.0.1` in the compose stack only).

## 4. Operation
* `DB_URL` (required), `RABBITMQ_URL`, `QUOTE_VALIDITY`, `QUOTE_CART_REPLICA_TTL` (Go duration,
  default `720h`, must be positive; an invalid value stops the service at start), `HTTP_PORT` (default 8080; the REST API and
  the probes `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_quote_db` (`scripts/db-init.sql`, fresh volume only), host port `QUOTE_PORT`
  (default 8086).

## 5. Not covered (follow-ups)
* Helm chart and gitops deployment (`gap-025-quote-chart`), including the `q.quote.cart.updated`
  queue and its binding in the gitops RabbitMQ topology and `QUOTE_CART_REPLICA_TTL` in compose.
* A consumer of `evt.quote.accepted` and checkout-from-quote (s.6).
* Other TMF648 states and transitions (rejected, cancelled by the customer, pending approval),
  negotiation, authentication of the API, BFF/UI access.

## 6. Accepted-quote handover: `evt.quote.accepted`
`PATCH {state: accepted}` writes the event to `outbox_events` in the same transaction as the state
change (`UPDATE ... WHERE state = 'approved'`, then the insert only when that update changed a row),
so exactly one request queues it however often or concurrently the quote is accepted. The outbox
worker (the pattern of `services/order-management`: `FOR UPDATE SKIP LOCKED` batches of 10 every
500 ms, at-least-once) publishes it to **`ex.domain.sales`** with routing key `evt.quote.accepted`
(contract in `docs/interfaces/quote.json`; consumers must be idempotent on `quoteId`). The payload
is the snapshot an order is started from: quote id, cart id and version, customer, `acceptedAt`,
`validUntil`, items and totals.
* **Decision: no consumer and no checkout-from-quote here.** Starting an order from a quote is a
  separate piece of work (Order Management / POCV take their input from the cart through the
  checkout saga today, and the BFF/UI have no quote screen), tracked as its own task. Until a queue
  is bound the broker drops the event (a non-mandatory publish to a topic exchange). That loses
  nothing a consumer needs, because it can read the accepted quotes through `GET /quote`.
* Rejected: publishing to `ex.domain.order` (it is Order Management's command exchange, and the
  quote is a sales-domain artefact); publishing synchronously after the commit (an event lost on a
  crash between commit and publish); outbox headers (REST requests carry no identity into the
  service today, so the column would always be empty).
* Published rows stay in `outbox_events` (as in order-management); the volume is one row per
  accepted quote.

## 7. Staleness window and replica pruning
* **Staleness is closed, without changing the cart.** `evt.cart.session.updated` already carries the
  whole cart including `version` (the cart marshals its aggregate; `CartUpdatedEvent` in the cart's
  domain is an unused type, which is why this looked like it needed a cart change). Quote binds
  `q.quote.cart.updated` to it and keeps the highest version seen per cart (`cart_versions`, the
  same "newer or equal version wins" upsert as the replica). `POST /quote` is refused with 409
  `cartPricingPending` while that version is newer than the priced replica's: a quote never takes
  prices older than the cart as the service last heard of it. No consumer of the event (Pricing,
  the BFF debug consumer, the e2e tests) is affected, since the payload is unchanged.
* The remaining window is only event latency: a cart change not yet delivered to Quote cannot be
  seen. The quote records `cartVersion` and the REST response exposes it, so a client can compare
  it with the cart's current version.
* **Pruning.** The cart publishes no closed or checked-out event (`CartStatusClosed` is never set),
  so closed and abandoned carts cannot be told from idle ones by an event. A `CartReplicaPruner`
  (the pattern of Pricing's `PendingCartPruner`) deletes, once an hour, the `priced_carts` and
  `cart_versions` rows not written for `QUOTE_CART_REPLICA_TTL`. A live cart is rewritten on every
  change, and one idle for longer is re-created by its next change; quotes already created are
  snapshots and are never touched.
