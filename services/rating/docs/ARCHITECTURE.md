# Architecture: Rating Service

## Overview
Rating turns what a customer ordered into **charge records on the customer's billing account**
(`docs/ANALYSIS_BROADBAND.md` s.1.1 Billing: Rating; `docs/ANALYSIS.md` s.2.2; owner answer D to Q1
on `gap-025-order-to-cash-scope`). This is the **first slice**: the recurring and one-time charges
of a completed order. **Usage rating (TMF635)** is the second slice (`gap-025-rating-usage`, section 7): a
usage source posts usage records to a REST endpoint and Rating stores one `usage` charge per record, priced
by Pricing.

Northbound: the TMF678 `appliedCustomerBillingRate` read API and the TMF635 usage ingest, both behind a
bearer token (`gap-025-rating-api-auth`, section 4). Southbound: only Pricing, asked for the price of a
usage record (section 7); the order charges need no call. The service publishes `evt.billing.charge.created` per stored
charge and `evt.billing.charge.reversed` per reversed one (section 9) through a transactional outbox (section 8), and keeps no replica.

```
ex.domain.order  evt.order.management.completed -> q.rating -> one charge per order item and type
                 (dead letters: q.rating.dlx -> q.rating.dlq)
                 evt.order.management.cancelled -> q.rating.cancel (optional, section 9) -> a reversal of every charge of the order
                 (dead letters: q.rating.cancel.dlx -> q.rating.cancel.dlq)
```

## 1. Rating never prices
Pricing is pure EDA (no RPC, `services/pricing/docs/ARCHITECTURE.md`): it answers every cart change
with `cmd.cart.price.update`, the cart stores the answer on its items, and the order carries the
items exactly as the cart had them. So the order event already holds Pricing's answer; Rating
reuses it and has no price list, no tier discount, no campaign and no tax table of its own (a call
back to Pricing would need a new RPC that duplicates its state). It only multiplies by the quantity
and rounds.

| Charge | Read from the item's `itemPrice` (`docs/interfaces/shopping-cart.json`) | Amounts |
| --- | --- | --- |
| `recurring` | the `recurring` entry: `unitPrice` (net, after tier discount and campaigns), `taxRate` | net = `unitPrice` x `quantity`; tax = `round(net x taxRate)`, half a cent up; gross = net + tax |
| `oneTime` | the `oneTime` entry (the install fee): `taxRate`, `netAmount`, `taxAmount` | as Pricing answered them (its `taxAmount` is authoritative); no discount, no campaign; own VAT |

* The fee is a **separate line**, charged once, with the first bill (owner decision 2026-12-24).
  Whether the fee is per unit or per cart line, and how it is collected before bills exist, are
  **open owner decisions** (`gap-008-onetime-fee-payment`): Rating follows whatever Pricing returns
  (`netAmount` is `unitPrice` x quantity today) and adds no payment or billing behaviour; the
  charge's `billed` flag stays false until invoicing (`gap-025-invoicing`) picks it up.
* **VAT** is the rate Pricing resolved from the offering's catalog tax category. The cart's recurring
  `itemPrice` entry did not carry it before this service; shopping-cart migration 000006 stores
  Pricing's `itemPrices[].taxRate` per item and the entry now has `taxRate`.
* An item without a price entry of a type has no charge of that type; a price of zero (free) has no
  charge. Amounts are cents; money is never a float after parsing (`math/big`).
* The tax of a recurring line is rounded per line; Pricing rounds the cart's tax per rate over the
  sum of the nets, so the sum of the lines' tax can differ from the cart's `totalTaxAmount` by a
  cent. **Accepted tolerance (decision, reconciled with invoicing, `gap-025-invoicing`):** the charge
  records are the billing truth. Billing and Invoicing consumes the charges as they are, recomputes no
  tax and sums the per-line taxes into the bill (`services/billing-invoicing/docs/ARCHITECTURE.md`
  s.4, "VAT is Rating's per-charge rate"); the only place the cart's own rounding matters is a
  payment taken at checkout against the cart's total, and there Billing allocates it to the order's
  lines within `domain.RoundingBound`, `(k+1)/2` cents per VAT rate of `k` recurring lines, and
  reports the difference (`rounding`, `writtenOff[]`; same document, s.4a). So the difference is at
  most that bound, is never lost silently, and Rating does not change its rounding to chase Pricing
  (rounding per rate over the sum would need the order's lines together and would stop a charge being
  a self-contained record). Rejected: allocating the cent to a line, which would make a charge differ
  from `quantity x unitPrice x (1 + rate)`.
* **A free entry needs no `taxRate`** (`unitPrice` 0, or a price that rounds to zero cents): it has
  no charge, so there is no VAT to know, and a pre-migration cart's free line must not dead-letter
  the whole order. Any entry that does produce a charge still needs the rate (an absent rate is
  never read as 0%), and a rate that is present is validated even on a free entry.

## 2. Model (`internal/core/domain`)
**Charge** = TMF678 `AppliedCustomerBillingRate`: `type` (`recurring` | `oneTime` | `usage`), the order, the
order item (`itemKey` = the item's id, `#<position>` for an item without one), the offering, the
quantity, unit amount, net, VAT rate, tax, gross (cents), currency, `billed` (false) and `ratedAt`.
A `usage` charge has no order or item but a `usageId`, `usageType` and `usageDate` (section 7).

**The billing account is Account Payment's TMF666 account.** A charge's `billingAccount` is a TMF678
`BillingAccountRef` to the customer's `BillingAccount` by that account's own uuid and href
(`/tmf-api/accountManagement/v4/billingAccount/<id>`, `@referredType` `BillingAccount`), in the read API and
in `evt.billing.charge.created`. Account Payment keeps one account per customer in its own database and
Rating reads no other service's database, so Rating asks it over HTTP (`internal/adapter/accounts`:
`GET .../billingAccount?relatedParty.id=<customer>`, the lookup Billing and Invoicing already uses; the API
asks for no credential yet, `gap-025-account-payment-api-auth`). The account is **not stored**: the customer
has one account for good, so Rating looks it up when it rates (before the transaction opens, so no
transaction waits on Account Payment) and when it reads, one call per request. The charge keeps its
customer id, which the ownership check and the list's selector use.
* A customer without an account is not rated: an order is retried (the event is redelivered until the
  account exists, then dead-lettered like any failure), a usage record is refused (`422 noBillingAccount`).
  Free usage needs no account: it is never announced. A read of an already stored charge whose customer has
  no account (stored before this lookup) names the customer id, without an href, instead of failing.
* Account Payment unreachable: an order is retried, a usage record or a read is `502 accountUnavailable`.
* `ACCOUNT_PAYMENT_URL` (absolute http(s) URL) is optional so the image rolls out ahead of its
  configuration: unset, charges name the customer id as before (a warning is logged).
* The request side still names the customer: the list's `billingAccount.id` filter, the usage record's
  `billingAccount.id` and Billing and Invoicing's `billRun` are the customer id (see section 4), because
  billing-invoicing keys its bills on it; moving them is tracked in
  `gap-025-billing-invoicing-account-id-tmf666`.

An order is rated **as a whole or not at all**: an item that cannot be rated (a malformed or
negative amount, a quantity that is not a positive integer, a priced (non-free) entry without `taxRate`, a
duplicate item id, a currency that is not three capital letters) fails the event with
`ErrInvalidEvent`, which is dead-lettered to `q.rating.dlq` for an operator. A completed order
without a `customerId` is logged and dropped (no account to charge).

## 3. Idempotency
`charges` has `UNIQUE (order_id, item_key, type)` and the insert is `ON CONFLICT (order_id,
item_key, type) DO NOTHING`, all charges of an order in one transaction. A redelivery, a duplicate
event or a second replica inserts nothing (the first record is never replaced); a retry after a
failure inserts what is missing. Pinned by `TestCreateCharges_AreInsertedOncePerOrderItemAndType`,
`TestCreateCharges_ConcurrentRedeliveriesInsertOnce` and the end-to-end test.
The table also refuses what the domain must never produce (`gross = net + tax`, net > 0, a rate
between 0 and 1, a positive quantity, a known type).

## 4. REST API (`internal/adapter/handler`)
Read-only (plus the usage ingest of section 7), on the same port as the probes (`HTTP_PORT`, default 8080):
* `GET /tmf-api/customerBillManagement/v4/appliedCustomerBillingRate?billingAccount.id=<customer id>[&offset=&limit=]`
  newest first, `X-Total-Count`; `billingAccount.id` is required (1-128 characters). The filter takes the
  customer id (section 2); the `billingAccount` each charge returns is the TMF666 account ref.
* `GET .../appliedCustomerBillingRate/{id}`.

Amounts are TMF `Money` (`{"unit":"EUR","value":119.98}`, always two decimals).

**Authentication** (`pkg/apiauth`, `docs/architecture/API_AUTH.md`). Every path but the probes
(`GET /healthz`, `/readyz`, `/health`) needs a valid bearer JWT; an unknown path is a `401` too, so it is not a map of the API.
The service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (checked before the database is opened). The scope
is checked before the query string or the id is read.

| Scope | Allows |
| --- | --- |
| `charge:read` | a customer's own charges: the token needs the customer claim, and the charges are those of that customer (its one billing account) |
| `charge:read:any` | the charges of every billing account: operators and calling services. Billing and Invoicing holds a client-credentials token with it to read the account it bills, so that credential can read every customer's charges: keep its secret to that service |

Ownership: a customer lists its own account (the `billingAccount.id` filter may be left out); naming another account is `403`
whether or not it has charges, an empty `billingAccount.id=` is `400` (never "everyone"). A charge by id of another account answers
the same `404` as an unknown id. An operator names the account (the use case refuses a missing one with `400`). A missing scope (or
a customer token without the customer claim) is `403` with `error="insufficient_scope"`. The read API writes no audit
row; the order consumer's writes keep their own audit user (`system.rating`), the usage ingest's is the token's subject (section 7), and `X-User-ID` is ignored.

## 5. Operations
* **Runbook: usage answers `502`.** Pricing could not answer (down, token refused, an answer Rating cannot
  read; the log line says which). Nothing was stored: the usage source resends the same record (same
  `id`). `422` means Pricing has no usage price for that offering and usage type: fix the catalog, then
  resend. `409` is a bug of the source (an id reused with other content).
* **Runbook: `q.rating.dlq` is not empty.** Alert `RatingDlqNotEmpty` (chart `rating`, `prometheusRule.enabled`,
  off by default; needs the Prometheus Operator CRDs and the RabbitMQ Prometheus plugin's per-queue metrics,
  `prometheusRule.dlq.metric`, default `rabbitmq_detailed_queue_messages_ready{queue="q.rating.dlq"}`). A message
  there is a completed order that was **not rated**: its customer is not billed for it. The cluster side
  (scraping the broker, enabling the rule) is tracked for tmf-gitops (on hold) in the
  `raise-gitops-rating-dlq-alert` task (`task/raise-gitops-rating-dlq-alert.json`) for this alert; until it lands the alert does not fire in the cluster and the queue depth is read by hand.
  1. Read the message in the RabbitMQ management UI (Get messages, requeue on) and the rating log line (ERROR,
     it names the item and the reason). Note the order id.
  2. Decide the cause. **Fixable by replay:** the data was fixed elsewhere or the cause was on this side (a bug
     fixed and deployed, such as a free item without `taxRate`, which is rated since this change). **Not fixable
     by replay:** the order carries no VAT rate (quote-started orders priced before the quote kept the rate,
     pre-migration carts, section 6) or is malformed: the event stays invalid and is dead-lettered again.
     Rate it with the operator endpoint (section 6, "Orders without a VAT rate"): take the `orderId` from the
     dead-lettered message and post only `{orderId, taxRates}` (the customer and the items are read from Order
     Management, never from the message; a copied event body is a `400`), for example
     `curl -X POST .../tmf-api/rating/v1/orderRating -H "Authorization: Bearer $OPERATOR_TOKEN" -H 'Content-Type: application/json'
     -d '{"orderId":"<orderId of the message>","taxRates":{"<item id>":0.22}}'`. Purge the message only after a
     `201` (or a `200` with `[]`, the charges exist already). Malformed orders stay dead-lettered.
  3. Replay goes **through the default exchange to the consumer's own queue** (routing key `q.rating`), never
     through `ex.domain.order`, which would fan the event out to every other consumer of
     `evt.order.management.completed` a second time. Use the shovel ("Move messages" in the management UI, or
     the `rabbitmqctl set_parameter shovel` command with `src-queue` `q.rating.dlq` and `dest-queue` `q.rating`) or
     the save/publish/verify/purge fallback of `services/order-decomposition/docs/ARCHITECTURE.md` (section on
     replaying the dead letters, same steps with the queue names swapped). The shovel needs the
     `rabbitmq_shovel` and `rabbitmq_shovel_management` plugins (enabled in the compose image; the gitops
     broker does not enable them yet, `raise-gitops-rabbitmq-shovel-plugins`).
  4. Replay is safe to repeat: `charges` is unique per (order, item, type) and the insert does nothing for
     a charge that exists, so a replayed order is rated once and a half-rated one cannot happen (all
     charges of an order go in one transaction). Check the result with
     `GET .../appliedCustomerBillingRate?billingAccount.id=<customer id>`.
* Configuration: `DB_URL`, `RABBITMQ_URL`, `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (all required; for dev-auth runs
  `AUTH_ISSUER_URL=http://token-issuer:9000/`, refused in Kubernetes or with `APP_ENV=production`; `CUSTOMER_ID_CLAIM_KEY` optional), `HTTP_PORT`, the `DB_*` pool settings.
* `/healthz` liveness, `/readyz` and `/health` report the database, the broker connection and the
  consumer. Shutdown on SIGTERM stops the consumer, then the HTTP server, then the pool.
* Migrations are embedded (`internal/adapter/repository/migrations`): 000001 `charges`, 000002 the
  audit trigger (`audit.logged_actions`; the acting user comes from the context, else
  `system.rating`), 000003 usage charges (section 7). **Rolling back past 000003 is lossy**: its down migration deletes every
  usage charge (`-- LOSSY:` first line), so take a backup first (`docs/BACKUP_RESTORE.md`,
  `docs/architecture/MIGRATIONS.md` s.4). The up file sets `lock_timeout = '5s'` and is tested as an
  upgrade from version 2 with order charges in place.
* Optional `RATING_ORDER_CANCEL_QUEUE` (a queue name, `q.rating.cancel`) switches on the cancel consumer of section 9; unset, it is off.
  The apps declare their queues passively, so the queue, its dead-letter chain and its binding must exist in the broker first
  (`scripts/rabbitmq/definitions.json`; the cluster side is `raise-gitops-rating-cancel-queue`).
* Optional `ACCOUNT_PAYMENT_URL` (absolute http(s) URL of Account Payment): charges name the customer's TMF666 billing account (section 2).
* Optional `PRICING_URL` (absolute http(s) URL of Pricing) enables usage rating; with it `AUTH_TOKEN_URL`,
  `AUTH_AUDIENCE` and `PRICING_CLIENT_ID` (and `PRICING_CLIENT_SECRET`) are required, else the service does
  not start. Without it the usage endpoint answers `503` and everything else works as before.
* Compose: service `rating` (port 8098), database `tmf_rating_db` from `scripts/db-init.sql`.
  Chart and gitops mirror: `gap-025-rating-chart` (tmf-gitops is on hold).

## 6. Decisions and limits of the first slice
* **Event**: `evt.order.management.completed` (not `created`, which carries no items; not a held
  order, which is not a sold order yet). Product Inventory consumes the same event.
* **No `charge created` event in the first slice.** Nothing consumed it then; invoicing reads the
  records it needs over the API. The event and its outbox were added later: section 8
  (`gap-025-rating-charge-created-event`).
* **Orders started from an accepted quote** are rated like cart-started ones: the quote keeps
  Pricing's per-item rate (`items[].taxRate`), `evt.quote.accepted` carries it and POCV puts it on the
  recurring `itemPrice` entry of the order's cart snapshot (`gap-025-rating-quote-order-tax-rate`); the
  one-time fee entry always had its own `taxRate`. A quote created from a cart priced before that rate
  existed, or accepted before the quote carried it, has an unknown rate: its order still omits `taxRate`
  and is dead-lettered. VAT comes from the catalog's tax category and is never defaulted to 0%, and a
  replay cannot fix it (the order carries no rate): an operator rates that order through
  `POST /tmf-api/rating/v1/orderRating` (next item).
* **Orders without a VAT rate: the operator endpoint (`gap-025-rating-quote-order-tax-rate-followups`).**
  `POST /tmf-api/rating/v1/orderRating` is a **custom operator endpoint, not a TM Forum operation** (no TMF API
  rates an order by hand), so its path is no TMF conformity claim. Scope `order:rate` (an operator's; no customer token carries it, `403`
  otherwise). The body is `orderId` and `taxRates` and **nothing else**: an object from item key (the item's `id`,
  or `#<position>` for an item without one) to the rate, a fraction from 0 to 1, for that item's **recurring**
  price. A body with any other member (`customerId`, `items`, a quantity, a price) is a `400`, so the caller can
  never name a customer or an amount. Rating reads the order itself from Order Management, TMF622
  `GET productOrder/{id}`, with its own client-credentials token (scope `order:read:any`): the customer is the
  order's `relatedParty` with role `customer` and the items are its `productOrderItem`, the same items
  `evt.order.management.completed` carries. It fills the recurring entries that carry no rate and rates the order
  exactly as the consumer does (same charges, same `evt.billing.charge.created` through the outbox, same account
  lookup), attributed in the audit trail to the operator's token subject.
  Answers: `201` with the charges it stored; `200` with `[]` when a racing consumer stored them first (storing is
  idempotent per order, item and type, so nothing is charged twice); `400` for a body that is not exactly
  `{orderId, taxRates}` or rates that do not fit (an item key that matches no item, an item without a recurring
  price, a rate outside 0 to 1, an order with several `customer` parties (refused, not rated for the first), a recurring entry that carries a rate already: the rate of an order is never
  overridden; an `orderId` that is no UUID; an order without a customer); `404` for an unknown order; `409` for an
  order that is not `completed` (only a completed order is rated, as only its completed event triggers the
  consumer) or that has charges already (an order is rated once); `422` when the order still cannot be rated;
  `501` when Order Management is not configured; `502` when it cannot be read.
  Configuration: `ORDER_MANAGEMENT_URL` switches the endpoint on; without it the endpoint answers `501` and nothing
  else changes (the order charges and usage do not need it). With it `AUTH_TOKEN_URL`, `AUTH_AUDIENCE` and
  `ORDER_MANAGEMENT_CLIENT_ID` (with `ORDER_MANAGEMENT_CLIENT_SECRET`) are required, like `PRICING_URL`. The chart
  values, the client and the `order:read:any` grant are not wired yet (follow-up
  `gap-025-rating-quote-order-tax-rate-followups-followups`).
  Decision: the order, and with it the customer and every price, comes from the **stored order** and not from the
  request, so an `order:rate` holder can only rate what the customer was really sold (TMF622 `ProductOrder` is the
  system of record of an order's parties and item prices). Rejected: accepting the dead-lettered event as the body
  (it lets an operator invent a customer or an amount, and turns a billable charge into caller input); Rating
  storing the dead-lettered event itself (a second copy of the order that can drift from Order Management, and a
  new table and migration in a service whose consumer dead-letters before it stores anything).
  The rate is the **operator's reading of the catalog tax category of the offering** (Pricing's rate table),
  supplied explicitly; Rating never guesses it and never defaults to 0%. Rejected: a one-off backfill of
  the quote items (the price the customer accepted is not re-derived afterwards: TMF648 quote and TMF622 order
  item prices carry `taxRate` with the price, and a stored quote is not rewritten); a Pricing lookup by offering
  (Pricing has no such endpoint, and VAT is due at the rate in force when the supply is billed, so a current catalog
  reading by the operator is as right as one Pricing would give). Follow-up
  `gap-025-rating-order-tax-rate-from-pricing` makes Rating ask Pricing for the offering's rate so the operator need
  not supply it. The `order:rate` scope is enforced in Rating only and **must be granted** to operators in the
  token issuer (Auth0, like `usage:write`): until it is, the endpoint answers `403` to every token
  (`gap-025-rating-quote-order-tax-rate-followups-followups` tracks the grant). No migration and no new consumer.
* **Carts priced before** the cart migration 000006 have an unknown (NULL) rate on their items
  until repriced (any cart change reprices): the cart omits `taxRate` from their recurring entry
  (a real 0% rate is emitted as 0 and rated), so an order of such a cart is dead-lettered rather
  than rated without VAT.
* No billing period or proration: a recurring charge is "one period of the item"; periods belong to
  invoicing.
* **A cancelled order** no longer stays charged: its charges are reversed (section 9, `gap-025-rating-reverse-on-cancel`).

## 7. Usage rating (TMF635, `gap-025-rating-usage`)
**Decisions.**
* **Source: a REST ingest, not an event.** `POST /tmf-api/usageManagement/v4/usage` takes one usage record
  from a usage source (a mediation system or an operator) with a client-credentials token of the scope
  `usage:write`; a customer token never may. Rejected: an event on the broker (`evt.usage.recorded`),
  because the exchange, queue and bindings live in the shared `scripts/rabbitmq/definitions.json`
  and no usage producer exists yet; a REST ingest needs no shared topology, answers the source
  synchronously (it learns of a failure and resends) and can be put behind a queue later without changing
  the charge. The body is a TMF635 `Usage` reduced to what rating needs: `id` (UUID, the source's id of the
  record), `usageDate` (RFC 3339), `usageType`, `quantity` (a whole number of the type's unit),
  `billingAccount.id` (the customer id) and `productOffering.id`.
* **Pricing prices; Rating stores the answer.** Pricing owns prices, tier discounts, campaigns and VAT
  (`services/pricing/docs/ARCHITECTURE.md` s.2: it keeps usage prices in its replica but never uses one as
  a unit price). Rating has no price table and does no usage arithmetic. The port `ports.UsagePricer` is
  implemented by `internal/adapter/pricing`, which calls Pricing's usage price endpoint:
  `POST {PRICING_URL}/tmf-api/pricing/v1/usagePrice`, bearer token of scope `usage:price` (Rating's
  client-credentials token), body `{customerId, offeringId, usageType, quantity, usageDate}`, answer `200
  {currency, netAmount, taxAmount, taxRate}` **for the whole quantity** (as for the install fee, Pricing's
  tax amount is authoritative, so no rounding rule is duplicated), `404` when the offering has no price for
  the usage type. **The Pricing side exists** (`gap-025-pricing-usage-price-api`, `services/pricing/docs/ARCHITECTURE.md` s.2a; the
  shared contract is `docs/interfaces/pricing-usage-price.json`, replayed by both services' tests); until the chart and
  compose carry `PRICING_URL` and the client credential, the endpoint answers `503`. Rejected: a request/reply pair
  of events over the broker (needs shared topology and an outbox on both sides, for a synchronous question),
  and copying the usage price into Rating (a second price source).
* **A usage charge** is a `charges` row of `type = 'usage'` (migration 000003): no order, no item, the
  source's `usage_id`, `usage_type` and `usage_date`, the quantity, Pricing's net, VAT rate, tax and gross,
  and `billed = false` for Invoicing to pick up like any charge. It has no unit amount (Pricing priced the
  quantity). Check constraints keep order charges and usage charges apart.
* **Idempotent per usage record.** `charges.usage_id` is `UNIQUE` and the insert is `ON CONFLICT
  (usage_id) DO NOTHING`. A record rated before answers its stored charge (`200`; the first price
  stays) without asking Pricing again; two replicas racing on one id insert once and both answer the
  stored charge. The same id with a different customer, offering, type, quantity or date is `409`
  and never replaces the record. The id is global: the source must use UUIDs.
* **Free usage** (Pricing answers a net amount of zero, e.g. within an allowance) is stored as a zero
  charge (net, tax and gross 0, `billed = true`: nothing to bill; not listed by the TMF678 list) and
  answers `204`. So the same idempotency holds: a resend answers `204` without asking Pricing again, and
  the same id with other content is `409`. Only usage charges may have net 0 (the check constraint).

| Answer | Meaning |
| --- | --- |
| `201` | rated now: the charge (TMF678 body), `Location` its URL |
| `200` | rated before: the stored charge |
| `204` | free usage (stored as a zero charge, nothing to bill) |
| `400` | not a usage record (the message names the field) |
| `409` | the id was used with other content |
| `422` | Pricing has no usage price for the offering and type |
| `502` | Pricing could not answer; nothing stored, resend |
| `422` `noBillingAccount` | the customer has no billing account |
| `502` `accountUnavailable` | Account Payment could not be asked |
| `503` | usage rating is not configured (`PRICING_URL` unset) |

The scope is checked before the body is read. The audit user of the insert is the token's subject (the
usage source). Usage charges are listed and read through the same TMF678 API as the order charges
(`type` `usage`, characteristics `usageId`, `usageType`, `usageDate`, `offeringId`, `quantity`).
Tests: `TestRateUsage_*` (use case), `TestCreateUsageCharge_*` (unique key, concurrency),
`TestRun_RatesUsageOnceAndARedeliveryAddsNothing` (end to end).

## 8. Event published: `evt.billing.charge.created` (`gap-025-rating-charge-created-event`)
Rating now tells the rest of the platform about every charge it stores, so a consumer can react
instead of polling `appliedCustomerBillingRate`.

* **Consumer, exchange and key (decision).** Consumer: Billing and Invoicing (`services/billing-invoicing`),
  the reader of the charges. It does not consume the event yet (its bill run pulls the charges over
  Rating's API), so **no queue is bound to the key yet**: an unconsumed queue would only grow. The
  broker drops a message no queue is bound for, so the relay's publish succeeds and nothing piles up. The
  consumer declares its queue and binding in `scripts/rabbitmq/definitions.json` (and tmf-gitops) when it
  is built; `TestDefinitionsDeclareTheBillingExchangeForTheChargeEvent` then fails on purpose, so the
  contract and that test are updated with it. Exchange: the existing topic exchange `ex.domain.billing`
  (where `evt.bill.issued` is published), already in `definitions.json`: the charge is a billing fact.
  Key: `evt.billing.charge.created`, in the project's `evt.<domain>.<entity>.<action>` form. The body
  is a TMF678 `AppliedCustomerBillingRate` (the resource the read API returns) under the key
  `appliedCustomerBillingRate`, in the project's event envelope, not TMF678's notification envelope
  (`eventId`, `eventType`, `event`). It is not free of personal data: `billingAccount.id` is the customer
  id (D7) and the outbox headers carry the acting user. Contract: `docs/interfaces/billing.json`.
* **Transactional outbox.** `RateOrder` and `RateUsage` record the event in the same transaction as the
  insert (`ports.EventPublisher`, adapter `internal/adapter/publisher`, written on the transaction of the
  context). A charge and its outbox row commit or roll back together; a charge the unique key skipped
  (`CreateCharges` returns only the charges it inserted, one statement per charge) has no event, so a
  redelivered order, a replayed usage record and a racing replica announce nothing. The relay
  (`internal/adapter/worker`, the pattern of `services/billing-invoicing`: `FOR UPDATE SKIP LOCKED`
  batches, retry with backoff, `DEAD` after 8 failures reported at error level) publishes the rows
  at-least-once, so a consumer is idempotent on `appliedCustomerBillingRate.id`; `pkg/outbox`'s pruner deletes the `PUBLISHED`
  rows older than `RATING_OUTBOX_RETENTION` (default 168h). Only `X-User-ID` and `X-Correlation-ID` are
  stored with a row, never a credential. `outbox_events` is migration 000004 and is not audited (transient
  relay bookkeeping).
* **Free usage is not announced.** A usage priced at zero is stored (so a redelivery is recognised) but
  there is nothing to bill and the read API hides it; an event for it would be noise for the consumer.
* **Tests.** `TestRateOrder_AnnouncesEachStoredChargeExactlyOnce`, `TestRateOrder_ChargesAndOutboxRowsRollBackTogether`,
  `TestRateOrder_AnAnnouncementRollsBackWithAFailedInsert`, `TestRateUsage_AnnouncesTheChargeOnceAndFreeUsageNever`
  (real PostgreSQL), `TestChargeCreatedPayloadMatchesTheInterfaceDocument` (field paths, constants and value
  types against `billing.json`; the href equals `handler.ChargePath`), `TestChargeCreatedEventIsTheReadAPIResource`
  (the event carries the read API's resource), and the end-to-end
  `TestRun_EndToEnd` (the relay publishes one event per charge to `ex.domain.billing`).

## 9. Reversal of a cancelled order (TMF622 `cancelProductOrder`, `gap-025-rating-reverse-on-cancel`)
Rating rates on `evt.order.management.completed`, so an order cancelled afterwards (Order Management s.1.5: a completed order whose
service order is not completed and that has no recorded installation) had its charges kept, and invoicing billed them. Rating now
consumes `evt.order.management.cancelled` from its own queue `q.rating.cancel` (bound to `ex.domain.order`, dead-letter chain
`q.rating.cancel.dlx` / `.dlq`, `scripts/rabbitmq/definitions.json`).

* **Gated off by default.** The consumer starts only when `RATING_ORDER_CANCEL_QUEUE` names the queue. The apps run with
  `RABBITMQ_PASSIVE_DECLARE=true` and Flux rolls images out on its own, so a consumer of a queue the cluster broker does not have yet
  would stop the pod from starting. The order is: topology in tmf-gitops (`raise-gitops-rating-cancel-queue`), then the variable
  (`env.extra` of the chart). It is a separate queue, not a second binding of `q.rating`, so an old broker topology keeps rating working.
* **Which events.** `result` `cancelled` or `already_cancelled` (the order existed; a redelivered cancel is `already_cancelled`, and
  Rating may be the first consumer to see it). `not_found`, an unknown result and an order with no charge change nothing. An `orderId`
  that is not a UUID, or a payload that is not JSON, is dead-lettered. Usage charges belong to no order and are never reversed.
* **What a reversal is (TMF678 has no reversal resource).** A row in `charge_reversals` (migration 000005: `charge_id` primary key
  referencing the charge, the order, `reversed_at`; audited) beside the charge. **Never a delete and never an update of the charge**: its
  amounts stay as rated, so the history and invoicing's credit note (below) stay consistent. The record is not a negative charge:
  a negative line would be picked up by every reader of the list as a new charge to bill. Idempotent per charge by the primary key
  (`INSERT ... SELECT ... ON CONFLICT DO NOTHING RETURNING`): a redelivery, a duplicate or a second replica reverses and announces
  nothing more, and a charge rated later for the same order is reversed by the next delivery. Rejected: an `isBilled`-style flag column
  on `charges` (an update of the charge, and invoicing needs the time too).
* **What consumers see.** Each reversal writes `evt.billing.charge.reversed` to the outbox in the same transaction (the created event's
  resource plus the characteristic `reversedAt`; `docs/interfaces/billing.json`), and the read API (list and by id) shows the same
  `reversedAt` characteristic on a reversed charge, which is still listed. An account with no Account Payment account still has its
  charges reversed (the account only names them); an Account Payment that cannot answer retries the event.
* **How a charge already invoiced is corrected versus one not yet invoiced (decision with billing-invoicing, TMF678).** TMF678 keeps the
  `AppliedCustomerBillingRate` and corrects a bill that was issued by an adjustment on a later bill (a credit note: Invoicing's
  `creditNote`, its ARCHITECTURE.md s.9, which already reverses terminated products the same way). So:
  * a reversed charge **not yet on a bill** is **not billed**: the bill run skips it (held, reason `orderCancelled`, like
    `productTerminated`), no credit note;
  * a reversed charge **already on a bill** is credited by **one credit note for its net, VAT and gross**, in full (the order was cancelled
    before installation, so no service was used: no pro-rata, unlike a termination), applied to the next bill like any credit note.
  Rating cannot tell the two cases apart (it is never told that a charge was billed, `isBilled` stays false), so it publishes the fact and
  Invoicing, which owns the bills, decides under the account's lock. Invoicing does not act on it yet: task
  `gap-025-invoicing-reverse-cancelled-charges`. Until it is built a reversed charge is still billed, as before this change, and an
  operator corrects the bill by a credit note.
* **Known limit: a cancel that overtakes its order's rating.** The cancel of an order that has no charge yet is a no-op, as the task
  requires (no tombstone). Order Management only cancels a completed order and publishes both events in order, so this needs the
  `q.rating` delivery of `completed` to be delayed past the whole cancel (a retry loop on `q.rating` while the cancel is processed): then
  the order is rated afterwards and stays charged. An operator replaying `q.rating.dlq` (section 5) should check the order is not cancelled first.
* Tests: `TestReverseOrder_*` (use case), `TestReverseOrderCharges_*` and `TestMigration5_*` (repository),
  `TestReverseOrder_*` in the publisher package (outbox, rollback together), `TestHandleOrderCancelled_*`,
  `TestRun_ReversesTheChargesOfACancelledOrder` (end to end) and the topology tests in `cmd/server`.
