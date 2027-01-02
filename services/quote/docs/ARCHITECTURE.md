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

### 1.1 The one-time fee (decision, task `gap-008-onetime-fee-quote`)
The quote carries prices, taken from the priced cart event it already consumes (never from Pricing
directly, per the rejection above). Owner decision 2026-12-24: an install fee is a separate price of
priceType `oneTime` next to the recurring total; VAT applies, the customer-tier discount and
campaigns do not; it is charged once, with the first bill. The cart publishes it additively
(`cartTotalPrice[]` and `items[].itemPrice[]` with a `oneTime` entry only when there is a fee); the flat
recurring fields never include it.
* `ParsePricedCart` reads the `oneTime` entries into `Totals.OneTime` (`net`, `tax`, `gross`,
  `taxRate`) and `Item.OneTime` (`unitAmount`, `taxRate`, `netAmount`, `taxAmount`); nil without a fee.
  Item fees live in the existing `items` JSONB; the total in a new nullable `one_time` JSONB column of
  `priced_carts` and `quotes` (migration 5). A repricing without a fee clears it (the upsert assigns
  the column from the new event).
* REST: `quoteTotalPrice` gets `{priceType: oneTime, dutyFreeAmount (net), taxIncludedAmount (gross),
  taxRate}` after the `total` entry; an item with a fee gets `{priceType: oneTime, dutyFreeAmount (net
  fee of one unit), taxRate}` after its `unitPrice`. Entries only when there is a fee, so a quote
  without one is unchanged. `total` stays the recurring price.
* `evt.quote.accepted` carries `items[].oneTime` and `totals.oneTime` additively (omitted without a
  fee). POCV does not consume them yet and still charges `totals.gross` (the recurring gross): that
  is a separate follow-up task, since POCV is being changed by another PR.
* Rejected: folding the fee into `total` or the unit price (the owner wants it separate and a recurring
  total that is only recurring); a new event or REST field outside the TMF648 price lists (the
  `quoteItemPrice` / `quoteTotalPrice` arrays already take any priceType).

## 2. Quote lifecycle
```
POST {cartId}  -> quote (approved), snapshot of the priced cart, validFor = now .. now+QUOTE_VALIDITY
PATCH {state: accepted}  -> accepted  (from approved; idempotent)
PATCH {state: rejected}  -> rejected  (from approved; idempotent)
PATCH {state: cancelled} -> cancelled (from approved; idempotent)
approved and now >= validFor.endDateTime -> reads as cancelled, accept/reject is 409 quoteExpired
```
accepted, rejected and cancelled are final. Any transition out of a final state into another is
409 `invalidTransition` (accepting a rejected quote, rejecting an accepted one, cancelling a
rejected one, ...); repeating the transition a quote is already in returns it unchanged (200,
nothing written). The write is `UPDATE ... WHERE state = 'approved'` for every transition, so
concurrent requests cannot overwrite each other: the loser re-reads the quote and answers 200 if the
winner made the same transition, else 409 `invalidTransition`. An approved quote past its validity
already reads as `cancelled`, so cancelling it is a 200 no-op (nothing written; the stored state
stays `approved`), while rejecting it is 409 `quoteExpired` like accepting it.
* **Snapshot.** Items, totals (net, tax, gross, rate, currency), customer and cart version are
  copied into the quote; later cart changes do not alter it. Each item also keeps its own VAT rate
  (`Item.TaxRate`, from the `taxRate` of the cart's recurring `itemPrice` entry, as Pricing answered it
  for the item's offering); the totals' one rate cannot stand in for it. It lives in the `items` JSONB,
  so it needs no migration: a row stored before has no `taxRate` in its items and reads as nil =
  unknown (never 0, which is a real 0% rate; VAT comes from the catalog's tax category, so an unknown
  rate is not invented). `evt.quote.accepted` carries it as `items[].taxRate`, omitted when unknown;
  POCV puts it on the order's recurring entry, which Rating needs (an unknown rate leaves the order
  dead-lettered there; replaying the dead letter cannot fix it, an operator rates that order by hand). A cart without items cannot be quoted.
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
(unknown or non-UUID id is 404), `PATCH /{id}` (`{"state":"accepted" | "rejected" | "cancelled"}`,
any other state is 400; 409 `quoteExpired`, 409 `invalidTransition`).
Fields: `id`, `href`, `state`, `quoteDate`, `validFor`, `effectiveQuoteCompletionDate`, `cartId` and
`cartVersion` (vendor extensions: the cart and the cart version the prices are for), `relatedParty`, `quoteItem` (`productOffering`, `quantity`, unit net price as
`dutyFreeAmount` with the line's own VAT `taxRate` when known (lines of one quote can have different rates; absent, never 0, when unknown), plus a `oneTime` price when the item has an install fee), `quoteTotalPrice` (`dutyFreeAmount` net, `taxIncludedAmount` gross, `taxRate`, plus a `oneTime` entry when the cart has a fee, s.1.1).
Errors are `{code, reason}`. The API has no authentication and no gateway route yet (published on
`127.0.0.1` in the compose stack only); see s.5.

## 4. Operation
* `ERASURE_REF_KEY` (hex, at least 32 bytes, the same value in every service: `docs/PRODUCTION_SECRETS.md`):
  the service refuses to start without it unless `APP_ENV` is `dev`, `development`, `test` or `local` (compose
  defaults to `local`, the public development key and a warning). The Helm chart reads it from the `tmf-secrets`
  key `ERASURE_REF_KEY` and does not start the pod without it.
* `DB_URL` (required), `RABBITMQ_URL`, `QUOTE_VALIDITY`, `QUOTE_CART_REPLICA_TTL` (Go duration,
  default `720h`, must be positive; an invalid value stops the service at start),
  `QUOTE_OUTBOX_RETENTION` (same rules, default `168h`: how long a PUBLISHED outbox row is kept, s.6), `HTTP_PORT` (default 8080; the REST API and
  the probes `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_quote_db` (`scripts/db-init.sql`, fresh volume only), host port `QUOTE_PORT`
  (default 8086).

## 5. Not covered (follow-ups)
* Helm chart and gitops deployment (`gap-025-quote-chart`), including the `q.quote.cart.updated`
  queue and its binding in the gitops RabbitMQ topology and `QUOTE_CART_REPLICA_TTL` in compose.
* Authentication of the API (task `gap-025-quote-api-authentication`): no shared backend JWT
  validation exists to reuse (`pkg/` has none; customer-management and party-management only check
  that an Authorization header is present, on RabbitMQ), and the scope names and the validation come
  from `gap-010-jwt-roles-scopes-authorization` and `gap-010-backend-scope-enforcement`, which are
  open and do not cover this service. It is therefore not invented here.
* BFF/UI access, negotiation.
* **Decision: other TMF648 states.** Built: `rejected` and `cancelled` (the customer's answers to
  an approved quote, s.2). Both are transitions only out of `approved`, produce no event (no consumer
  needs them: `GET /quote` shows them, and `evt.quote.accepted` is the only handover), and keep
  `effectiveQuoteCompletionDate` unset (it is the acceptance time). Out: `pendingApproval`, `inProgress`,
  `pendingCancellation` and the other TMF648 states, because a quote is created already priced and
  `approved` by Pricing: nothing in the flow needs an internal approval step, and a state nothing can
  enter or leave is dead surface. They return 400 until a flow needs them.

## 6. Accepted-quote handover: `evt.quote.accepted`
`PATCH {state: accepted}` writes the event to `outbox_events` in the same transaction as the state
change (`UPDATE ... WHERE state = 'approved'`, then the insert only when that update changed a row),
so exactly one request queues it however often or concurrently the quote is accepted. The outbox
worker (the pattern of `services/order-management`: `FOR UPDATE SKIP LOCKED` batches of 10 every
500 ms, at-least-once) publishes it to **`ex.domain.sales`** with routing key `evt.quote.accepted`
(contract in `docs/interfaces/quote.json`; consumers must be idempotent on `quoteId`). The payload
is the snapshot an order is started from: quote id, cart id and version, customer, `acceptedAt`,
`validUntil`, items and totals.
* **Decision: the quote service has no consumer and no checkout-from-quote; POCV starts the order.**
  `services/pocv` consumes the event from `q.pocv.quote.accepted` (bound to `ex.domain.sales` with
  `evt.quote.accepted`, dead-letter queue `q.pocv.quote.accepted.dlq`) and runs the same checkout
  saga as a cart checkout, from the quote's snapshot (`services/pocv/docs/ARCHITECTURE.md`
  s.2.2). Before the consumer existed the broker dropped the event (a non-mandatory publish to a
  topic exchange).
* Rejected: publishing to `ex.domain.order` (it is Order Management's command exchange, and the
  quote is a sales-domain artefact); publishing synchronously after the commit (an event lost on a
  crash between commit and publish); outbox headers (REST requests carry no identity into the
  service today, so the column would always be empty).
* **Published rows are pruned.** The relay never deletes what it published, so the shared `tmf/pkg/outbox.Pruner`
  (the same pattern as the `CartReplicaPruner`, s.7) deletes, once an hour, the PUBLISHED rows created more
  than `QUOTE_OUTBOX_RETENTION` ago (default 7 days; Go duration parsed by `pkg/envconfig`, must be positive, an invalid value
  stops the service at start). PENDING rows are never deleted, however old. The age is the row's
  `created_at` (there is no published-at column; a row is relayed within a second of creation, so
  the difference is negligible), served by the partial index `idx_outbox_published` (migration 4).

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

## 8. GDPR erasure: `evt.customer.deleted`
Contract: `docs/architecture/PERSONAL_DATA.md` s.4 and s.3.7. Quote consumes `evt.customer.deleted`
(`customer.events`) from its **own durable queue `q.quote.customer.erasure`** (dead-letter exchange
`q.quote.customer.erasure.dlx`, queue `q.quote.customer.erasure.dlq`, both in
`scripts/rabbitmq/definitions.json`) through the kit's `erasure.Handler`: a malformed body is dead-lettered
without retries, a database failure is retried, the message is acknowledged after the commit.

`Eraser.EraseCustomer` (`internal/adapter/repository/erase.go`) is **one transaction**, idempotent:
1. `set_config('app.current_user', 'system.quote')` is its **first statement**: the erase is a write of the
   system whoever is in the message context (a self-service deletion carries the customer's own id, and
   the audit row of the erase names the system, never the customer), then the customer's advisory lock.
2. The customer's quote rows are locked (`FOR UPDATE`), then accepted quotes are **anonymised** (`customer_id` becomes
   one `erased-<uuid>` per run; items, prices, state and times are not personal and stay; `cart_id` is a
   **kept link column**, the cart itself is erased by shopping-cart) and every other quote (approved, rejected,
   cancelled) is **deleted**. Locking first means an accept that is committing as the erase runs finishes
   first: that quote is anonymised, not deleted, and none that is accepted keeps the customer's id.
3. The customer's `priced_carts` are deleted. `cart_versions` hold a cart id only and are left to the pruner.
4. `audit.redact_subject` (migration 000007) redacts the audit rows of the customer in place; the outbox rows
   whose payload names the customer (`evt.quote.accepted`) are scrubbed (`{"redacted": true}`; a PENDING row
   becomes `DEAD` and is never relayed); the tombstone is written to `erased_customers` (migration 000006,
   keyed by the HMAC, never the id).
5. `evt.privacy.customer.erased` is queued in the outbox in the same transaction; the relay publishes it to
   `privacy.events`. The outbox table has **no header column** and the relay publishes with its own context, and
   for the confirmation with a context that holds no values (cancellation only), because the broker layer copies
   X-User-ID, user and Authorization from the context into the headers. The confirmation therefore carries no
   user identity at all (the correlation id is not stored in the outbox, so none is sent either).
   **Decision (task `real-gdpr-erasure-quote-followups`): no correlation id on the confirmation.** A nullable `headers`
   column holding only the correlation id would need a migration, a change of the relay and of the eraser, for a value
   nothing reads: Customer Management's completion ledger matches a confirmation by the HMAC ref and service, not by
   correlation, and the erase is traceable by the `evt.customer.deleted` delivery in the consumer's own log. Rejected
   until an operator asks for it; if one does, add the column (correlation id only, never the user) and publish from it.

**Late writes** (a delivery after the erase, a redelivered or delayed event), each checked against the ledger under
the same per-customer advisory lock the erase takes, so there is no race:
* `evt.cart.session.priced` of an erased customer: the priced cart is **dropped** (acknowledged, not stored).
* `POST /quote` for an erased customer's cart: refused as `cartNotPriced` (the text names no customer); an
  unaccepted quote is not a legal record, so none is created.
* A state change (accept, reject, cancel) of a quote whose customer link is a tombstone id (what is left when an erase raced a
  create) runs as `system.quote`: the quote's row is read `FOR UPDATE`, and `app.current_user` is switched before the
  first write, so the audit row never names the caller. **Defence in depth, not a live path today:** the REST layer of
  quote puts no user into the context (the smoke run of `real-gdpr-erasure-quote` showed every audit row as
  `system.quote`, even with `X-User-ID` set), so no audit row of a quote names a self-service customer yet. The switch
  is there for the day `gap-025-quote-api-authentication` adds the caller's identity to the context.

**What no log or error says.** The eraser's database handle has gorm's logger switched off (gorm logs a failed
statement with its arguments, the customer's id among them); the errors it returns are the driver's and name no
customer; the refusal above names none.

Audit `user_name` (migration `000008`, the kit's `PseudonymiseActor` opt-in, owner decision 2026-12-29): `audit.redact_subject`
replaces an `audit.logged_actions.user_name` equal to the customer's id (exact, case-sensitive match) with the tombstone id, so the
customer's own self-service writes made before the erase no longer name them; a staff or system name stays. `erase_test.go` pins the
migration against the kit's template and proves it on Postgres, including a case-different actor that stays.

Indexed audit lookup (migrations `000009` to `000012`, task `real-gdpr-erasure-audit-redact-index-quote`): the kit's opt-in indexed
lookup is adopted. `000009` and `000010` create `audit.audit_redact_original_customer_id` and `audit.audit_redact_new_customer_id`
(expression indexes on `original_data ->> 'customer_id'` and `new_data ->> 'customer_id'`), `000011` creates
`audit.audit_redact_user_name` (the actor is pseudonymised), each a single `CREATE INDEX CONCURRENTLY` file (no transaction, no
`lock_timeout`, MIGRATIONS.md section 3), and `000012` re-renders `audit.redact_subject` with `IndexedLookup` (the kit measured 13 to
24 ms instead of 4 to 6 s over 1 000 000 audit rows). The files are the kit's rendering
(`TestMigrations000009To000012AreTheKitsIndexedLookup`); the erase redacts the same rows with and without them
(`TestMigrations000009To000012_IndexesAreValidAndEraseRedactsTheSameRows`). Rolling back past the function migration needs nothing:
the older function works with the indexes in place, and the index downs only drop indexes (no data lost). A build that fails leaves an
`INVALID` index that `IF NOT EXISTS` skips: drop it by hand (`DROP INDEX CONCURRENTLY audit.<name>`) and rerun. The indexes add three
index entries to every audited write.

### 8.1 A DEAD `evt.quote.accepted`: the quote stays accepted, no order starts
Erasing a customer scrubs the outbox rows that name them (step 4). A `evt.quote.accepted` still PENDING at that
moment becomes `DEAD` with the payload `{"redacted": true}`, so it is never relayed and **POCV never receives it**.
* **Decision: the erase cancels the hand-over.** The quote stays `accepted` (anonymised: a legal record, s.8 step 2), but
  no order is started for a customer who asked to be erased. PERSONAL_DATA.md 4.5.3 lets a running saga finish; a quote
  has no saga until POCV consumes the event, so there is nothing to finish. Rejected: relaying the event with the
  payload kept (it carries the customer id, which the erase must remove), and relaying a payload with the tombstone id
  (POCV needs the real customer for the credit check and would refuse it).
* **No customer is charged.** POCV takes payment only inside the saga it starts from the event, and a quote handover carries
  no payment token, so a quote whose event died produced no charge. Nothing has to be refunded.
* **Operator query** (quote database), for the operator who must tell whether an accepted, erased quote ever became an order:
  ```sql
  -- hand-overs that died with an erase (the payload is redacted, so no row names a quote)
  SELECT count(*) FROM outbox_events WHERE topic = 'evt.quote.accepted' AND status = 'DEAD';
  -- the anonymised accepted quotes that could be among them (oldest first)
  SELECT id, cart_id, accepted_at FROM quotes
   WHERE state = 'accepted' AND customer_id LIKE 'erased-%' ORDER BY accepted_at;
  ```
  Then, in the POCV database, a quote that was handed over before the erase has a saga whose id is the quote id:
  `SELECT id, status FROM saga_instances WHERE id IN (<quote ids>) UNION ALL SELECT saga_id, 'alias' FROM saga_aliases WHERE alias_id IN (<quote ids>)`; a quote id with neither never started an order
  (the DEAD case). The query needs no customer id and prints none.

Not done here, on purpose: the topology mirror of
`q.quote.customer.erasure` in `tmf-gitops` (on hold; task `raise-gitops-quote-erasure-items`) and the deletion of the
anonymised quotes when the 7-year period ends (task `real-data-retention-quote-accepted`).
