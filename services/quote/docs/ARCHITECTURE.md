# Architecture: Quote Service

## Overview
Quote is the TMF648 "formal price offer" component of the order-to-cash scope (`docs/ANALYSIS.md`
s.2.1, owner answer D to Q1, task `gap-025-order-to-cash-scope`). First slice: create a quote from a
cart that Pricing priced, give it a validity window, and accept it. Hexagonal layout like the other
Postgres services (`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM,
golang-migrate migrations. It publishes no events yet, so there is no outbox.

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
* Queue `q.quote.cart.priced`, bound to `ex.domain.commerce` with `evt.cart.session.priced`, with a
  dead-letter queue, is provisioned by `scripts/rabbitmq/definitions.json` (pinned by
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
`POST` (body `{cartId}`, 201 + Location; 400 bad body; 409 `cartNotPriced`), `GET` (`offset`,
`limit` <= 500, newest first, `X-Result-Count`, `relatedParty.id=<customerId>`), `GET /{id}`
(unknown or non-UUID id is 404), `PATCH /{id}` (`{"state":"accepted"}` only; 409 `quoteExpired`).
Fields: `id`, `href`, `state`, `quoteDate`, `validFor`, `effectiveQuoteCompletionDate`, `cartId`
(vendor extension), `relatedParty`, `quoteItem` (`productOffering`, `quantity`, unit net price as
`dutyFreeAmount`), `quoteTotalPrice` (`dutyFreeAmount` net, `taxIncludedAmount` gross, `taxRate`).
Errors are `{code, reason}`. The API has no authentication and no gateway route yet (published on
`127.0.0.1` in the compose stack only).

## 4. Operation
* `DB_URL` (required), `RABBITMQ_URL`, `QUOTE_VALIDITY`, `HTTP_PORT` (default 8080; the REST API and
  the probes `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_quote_db` (`scripts/db-init.sql`, fresh volume only), host port `QUOTE_PORT`
  (default 8086).

## 5. Not covered (follow-ups)
* Helm chart and gitops deployment (`gap-025-quote-chart`).
* An `evt.quote.accepted` event (transactional outbox) so Order Management / POCV can start an order
  from an accepted quote, and checkout-from-quote.
* Staleness: the replica holds the last priced version; if the cart changed and Pricing has not yet
  answered, a quote taken in that window uses the older prices (the quote records `cartVersion`).
  Invalidating on `evt.cart.session.updated` needs the version in that event, which is a change to
  the cart.
* Pruning replica rows of closed or abandoned carts.
* Other TMF648 states and transitions (rejected, cancelled by the customer, pending approval),
  negotiation, authentication of the API, BFF/UI access.
