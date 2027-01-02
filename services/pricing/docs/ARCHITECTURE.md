# Architecture: Pricing Service

## Overview
Pricing answers every cart change with a price. It is pure EDA (no RPC to other services, no shared database): it
keeps a **local replica** of the data it prices from, fed by events, and keeps **no durable cart state** beyond the pending carts of section 3a.
The one synchronous API is the usage price endpoint Rating calls (section 2a); it reads the same replicas and calls nobody.
Design: `docs/design/03_cart_pricing_flow.md`; plan: `docs/plans/FINAL_IMPLEMENTATION_PLAN.md` 3.2
(owner decision Q2: Pricing is its own service).

## 1. Flow

```
catalog_events      evt.catalog.offering.#            -> q.pricing.catalog.sync   -> price_lookup
tmf.events          evt.customer.created|updated      -> q.pricing.customer.sync  -> customer_tiers (tier and the country of the postal address)
                    (customer-management publishes to customer.events; definitions.json forwards evt.customer.# from it to tmf.events)
tmf.events          evt.campaign.created|updated|deleted -> q.pricing.campaign.sync -> campaigns
ex.domain.commerce  evt.cart.session.updated          -> q.pricing.cart.events    -> price the cart
                    cmd.cart.price.update  <- outbox  (bound to q.cart.commands, consumed by the cart)
customer.events     evt.customer.deleted              -> $PRICING_ERASURE_QUEUE (q.pricing.customer.erasure) -> GDPR erase (section 7)
                    evt.privacy.customer.erased  <- outbox  (published to privacy.events, consumed by customer-management)
```

Queues, dead-letter exchanges/queues and bindings are provisioned by
`scripts/rabbitmq/definitions.json` (pinned by `cmd/server/topology_test.go`).

## 2. Pricing rules (`internal/core/domain/pricing.go`)
* Unit price = the offering's list price from `price_lookup` (the recurring price, else the
  one-time price; usage prices are never a unit price; a one-time price next to a recurring one is
  the fee, below) less the **customer-tier discount**:
  VIP 20 %, Premium 10 %, Standard/unknown 0 %. The discount rates were ported from
  `services/qualification` (`usecase/pricing.go`); removing them there is
  `gap-023-tier-discounts-to-pricing`. The discount is listed by name on the item price.
* **Which catalog price is the unit price** (`unitPriceTypes` in the catalog handler, mirrored by
  the cart's `cartPriceTypes`): the first `recurring` price in the offering's
  `productOfferingPrice` list wins; only if there is none, the first `one_time` price. Several
  recurring prices are never summed, and prices in different currencies are never converted: the
  winner keeps its own currency, which becomes the row's currency (pinned by
  `TestHandleCatalogEvent_FirstRecurringPriceWinsAcrossCurrencies`).
* **One-time fee (decided 2026-12-24, delivered by `gap-008-onetime-fee-pricing`)**: an offering
  that has a recurring price *and* a one-time price (a monthly fee plus an install fee) answers the
  one-time price as a **separate line**, its own price of `priceType` `oneTime` next to the
  recurring price, never summed into it. Decisions:
  * **Replica.** `price_lookup` keeps the first `one_time` price next to the recurring winner
    (`one_time_amount`, `one_time_currency`, `one_time_tax_category`, migration 000007; NULL
    amount = no fee), written with the row and ordered by `lastUpdate` like it; a newer event
    without a one-time price clears the fee. The replica is fed by Pricing's own consumer of
    `evt.catalog.offering.*`, so the catalog service needs no change. An offering with only a
    one-time price keeps today's behaviour: that price is the unit price and there is no fee. Today a
    device sold outright is therefore a recurring amount: it sits in the cart's recurring total (the
    self-service shows it under "Total per month"), the credit check receives it as `monthlyAmount` and
    billing treats it as recurring; the saga captures that recurring gross once at checkout only because
    bills do not exist yet. This is deliberate for now (decision on
    `pricing-one-time-only-offering-fee-vs-unit-price`): pricing it as a fee would give the cart a recurring total of 0, and the saga charges the recurring gross only, so
    account-payment (amount must be greater than zero) would decline a device-only checkout; the
    credit check (`monthlyAmount`) and the self-service ("Total per month") would also show 0. Until the
    fee is charged (`gap-008-onetime-fee-payment`), a device sold outright must be modelled as a
    recurring price plus a one_time fee, like the seed's Wifi 6 Router. The switch is the follow-up
    `pricing-one-time-only-offering-as-fee`. A fee of zero (or one that rounds to zero cents) is no fee.
  * **Amounts.** Fee of a line = `round2(round2(fee) x quantity)`; no tier discount and no
    campaign ever applies to it. A fee that is zero, rounds to zero, has an empty
    currency or is not in the recurring price's currency (Pricing never converts) is dropped
    and the recurring part is priced as before: a fee never fails a cart. The WARN (offering id
    and both currencies) is logged **once per catalog change**, when the replica is synced
    (such a fee is not stored); the product catalog also rejects such an offering at write
    time (a `one_time` price must be in the currency of the offering's recurring price). The
    per-reprice guard in `Calculate` only covers rows stored before that and logs at debug.
  * **Per unit (decided 2026-12-31 from TM Forum intent, task `gap-008-onetime-fee-pricing-followups`).**
    The fee is charged per unit: quantity N is N installs, and two cart lines of the same
    offering are the sum of both. TMF663 Shopping Cart and TMF622 Product Order price an item per
    unit (`itemPrice`) and the line reflects the quantity (`itemTotalPrice`), and a TMF620
    `ProductOfferingPrice` of `priceType` one-time is the charge for each instance of the
    product acquired. Pinned by `TestCalculate_OneTimeFeeIsChargedPerUnitAcrossLines`.
  * **VAT** at the rate of the *fee price's* tax category (its own `tax[].taxCategory`, the same
    `PRICING_TAX_RATES` table and region rule as section 2 "Tax"), not the recurring price's. The
    fee tax is computed per rate on the fee nets, separately from the recurring tax.
  * **Wire.** `itemPrices[].oneTime` `{priceType, unitPrice, currency, taxRate, netAmount,
    taxAmount}` and `totalPrice.oneTime` `{priceType, amount (gross), netAmount, taxAmount,
    taxRate, currency}`, both omitted without a fee; schema in `docs/interfaces/pricing.json`.
    Everything outside `oneTime` is recurring-only (the fee is never in `unitPrice` or
    `totalPrice.amount`), so the fields are additive; the cart decodes the answer with plain
    `json.Unmarshal` and stores them (delivered by `gap-008-onetime-fee-cart`, pinned by a test in
    the cart's handler).
  * It is **charged once, with the first bill**; that is for the order, quote and billing tasks
    (`-order`, `-quote`, `-payment`, `-ui`, `-seed`; the cart is delivered), not for Pricing.
* **Campaigns** (`gap-023-pricing-campaigns`): each campaign of the `campaigns` replica that
  applies at the time of pricing is a named discount (the campaign's `name`) after the tier
  discount. A campaign is `discountPercent` (above 0, at most 100) off the list price of the
  offerings in `offeringIds` (empty: every offering) between `validFrom` (inclusive) and `validTo`
  (exclusive; a missing bound is open). Every discount is a percentage of the **list** price, so
  tier and campaigns add up (no compounding), and together they never take a unit price below
  zero (the last one is cut to what is left). Campaigns are applied at the moment a cart version
  is priced: a campaign that starts or ends later changes the price at the cart's next change, and
  a campaign event never reprices pending carts (it only lowers a price, it cannot make a cart
  priceable). Source of campaigns: no service owns promotions today. Decision: Pricing keeps the
  replica and consumes `evt.campaign.created|updated` (the whole campaign: `id`, `name`,
  `discountPercent`, `offeringIds`, `validFrom`, `validTo`, `updatedAt`) and `evt.campaign.deleted`
  (`id`, `deletedAt`) from `tmf.events`; whichever service later owns promotions
  (TMF671, `docs/ANALYSIS.md`) publishes them. Until then nothing publishes them and Pricing
  prices without campaigns. An event that is not a valid campaign (including an id that is not a UUID) is dead-lettered; the cart, catalog and customer events are dead-lettered for a non-UUID id too (a cart's `customerId` is optional: a cart without one is valid and skipped by the use case, so it is validated only when present).
* **Rounding (the intended rule for money)**: every amount is rounded half away from zero to
  cents, step by step: the discount is rounded (`-round2(list x rate)`), the unit price is
  `round2(list + discount)`, and the total is `round2(sum of unit price x quantity)`, so a line's
  unit price is always a whole number of cents. A VIP unit price of 19.99 is therefore 15.99.
  Pricing is authoritative for this rule; `services/qualification` (`usecase/pricing.go`
  CalculatePrice) was aligned to the same two rounding steps (it used to return 15.992), so both
  give the same amount until the cutover (`gap-023-tier-discounts-to-pricing`) removes
  qualification's copy.
* The net total is the sum of `unit price x quantity`.
* **Tax (VAT)**: `PRICING_VAT_RATE` is the default rate, a fraction from 0 to 1 (`0.2` is 20 %;
  unset or empty is 0, i.e. no tax; anything else is a startup error). Tax is **exclusive**: the
  catalog's list prices are net, item unit prices stay net, and tax is added after the tier
  discount.
  * **Rate per tax category.** The catalog (TMF620) names the *kind* of supply on an offering's
    price (`productOfferingPrice[].tax[].taxCategory`, e.g. `reduced`); Pricing owns the *rates*
    in its own small table, `PRICING_TAX_RATES`: comma-separated `category=rate` or
    `category@REGION=rate` entries (`reduced=0.10,zero=0,reduced@FI=0.14`), each rate a fraction
    from 0 to 1; categories are case-insensitive, regions upper-cased; a malformed or duplicate
    entry is a startup error. Resolution for an item: the category's rate for the cart's region,
    else the category's rate everywhere, else `PRICING_VAT_RATE` (an offering with no category,
    or one the table does not list, is taxed at the default). No external tax service.
  * **Category replica.** `price_lookup.tax_category` (migration 000006, `''` = none) holds the
    `taxCategory` of the price Pricing chose as the unit price (the first non-blank `taxCategory`
    of its `tax[]`; `taxRate`/`taxAmount` on the wire are ignored). It is written like the price,
    order-safe by `lastUpdate`; a newer event without a category clears it.
  * **Mixed rates.** Each item gets its rate (`itemPrices[].taxRate`). The tax is computed per
    rate, on that rate's net, like the tax lines of an invoice:
    `tax = sum over rates of round2(net of the rate x rate)`, `total = round2(net + tax)`;
    `round2` rounds half up to the cent, also for a half cent that binary floats hold a hair low
    (0.35 x 10 % is 0.035, tax 0.04). With a single rate this is `round2(net x rate)` as before.
    `totalPrice.taxRate` is that rate when all items share it, else the effective rate
    `taxAmount / netAmount` to 4 decimals (0 for a zero net); `taxAmount` is authoritative.
    `totalPrice.taxRate` is informational when rates are mixed: readers must use `taxAmount`/`netAmount`
    and never recompute tax as `totalPrice.taxRate` x net (119.98 x 0.1234 = 14.81, the real tax is 14.80).
  * **Region.** The region of a cart (and of a usage quote) is the **country of the customer's
    postal address**, as customer-management carries it in `evt.customer.created|updated`
    (`contactMediums[]` with `mediumType` `postal`, TMF629 contact medium / TMF632 geographic
    address): the preferred postal medium that names a country, else the first that does. The
    consumer stores it in `customer_tiers.country` next to the tier (migration 000011, `''` =
    none; written under the same `lastUpdate`/`updatedAt` order guard and deleted with the row on
    erasure) and `price` passes it as `CartSession.Region`. The value is compared as text,
    case-insensitively and trimmed: write the `category@REGION` keys with the country exactly as
    customer-management holds it (ISO 3166-1 alpha-2, for example `EE`, is the convention; the
    service does not validate it, so a customer stored as "Estonia" matches only a `reduced@ESTONIA`
    entry). A customer without a postal country, or whose country the table does not list, is taxed
    at the category's rate for every region, else `PRICING_VAT_RATE`. Customers replicated before
    migration 000011 have no country until their next customer event. A change of address changes
    the rate of carts priced afterwards; a cart already priced keeps its answer until its next change
    (no repricing is triggered by an address change).
  The answer's `totalPrice` is
  `{amount (gross, the design's "taxIncluded" value), netAmount, taxAmount, taxRate, currency}`;
  the cart stores `amount`, `netAmount`, `taxAmount` and `taxRate` and ignores the per-item
  `taxRate` for now.
* Items with a quantity of zero or less are not priced.
* **All or nothing**: Pricing answers only when it can price the whole cart. A cart without a
  customer, a customer whose tier is not replicated, an offering without a replicated price, a
  cart with mixed currencies or an empty cart gets **no answer** (logged): the cart keeps the
  prices it has, and the next cart change is priced again. It never guesses a price.

## 2a. Usage prices (`gap-025-pricing-usage-price-api`)
Rating asks what a quantity of usage costs (`services/rating/docs/ARCHITECTURE.md` s.7). The contract is
`docs/interfaces/pricing-usage-price.json`; Pricing's handler test replays its cases against the real use
case and Rating's client test (`internal/adapter/pricing/contract_test.go`) sends and reads the same cases,
so neither side can change the wire alone.

`POST /tmf-api/pricing/v1/usagePrice` on the service's HTTP port (`HTTP_PORT`, shared with the probes), bearer
token of the scope `usage:price` (client credentials, `pkg/apiauth`; no customer token carries it), body
`{customerId, offeringId, usageType, quantity, usageDate}`:

| Answer | Meaning |
| --- | --- |
| `200` | `{currency, netAmount, taxAmount, taxRate}` for the **whole quantity**: JSON numbers, amounts with two decimals |
| `400` | a field is missing or malformed (ids are UUIDs, `usageType` 1-64 of letters, digits, `.`, `_`, `-`, `quantity` a whole number from 1 to 10^12, `usageDate` RFC 3339); Rating reads it as a failure |
| `401` / `403` | no valid token / no `usage:price` scope (checked before the body is read) |
| `404` | the offering has no usage price for the usage type (or was deleted): the only answer Rating reads as "no price" |
| `503` | usage prices are not configured (no `AUTH_ISSUER_URL`/`AUTH_AUDIENCE`), or the customer is not replicated yet (`Retry-After`; never a 404, which Rating would read as "no price") |

**Decisions.**
* **Replica: a table of its own, one row per offering.** The catalog's usage price is a TMF620
  `productOfferingPrice` of `priceType` `usage` whose `unitOfMeasure` is the **usage type** (`data-mb`, `sms`)
  and whose `price` is the price of **one unit** of it. `price_lookup` cannot hold it (that row is the unit
  price of a cart, and an offering with only usage prices has none), so migration 000008 adds `usage_prices`:
  `offering_id` (PK), `prices` JSONB `[{usageType, unitAmount, currency, taxCategory}]`, `source_updated_at`,
  `active`, audited. The whole set of an offering is one row, so an offering event replaces it atomically and is
  ordered by `lastUpdate` like every replica (an older or repeated event changes nothing; a delete leaves a
  tombstone, also for an offering never seen, so a late update cannot bring the prices back; an update without
  usage prices clears them). Rejected: a row per (offering, usage type) (replacing a set needs a second statement
  and a separate tombstone to be order-safe); extra columns on `price_lookup` (its `active` means "has a unit
  price" and the cart reads it). The first price of a usage type wins; an entry with no valid `unitOfMeasure`, no
  currency or an amount that is negative, has more than six decimals or is not below 10^8 is skipped with a WARN
  and never stops the rest of the offering from replicating. The unit amount is read from the event's number text
  and stored as an exact decimal string (`NUMERIC` semantics, six decimals): a unit price is often a fraction of a
  cent (0.0005 per MB), and no float touches it.
* **Tiered and per-block prices are not applied: a usage price is flat per unit.** The catalog's price is a
  single money value with a unit of measure (`Money` and `unitOfMeasure`, no tiers, blocks or allowances), so
  there is nothing to tier; inventing a structure in Pricing that no producer can fill would be dead code and a
  second source of truth. The price of the quantity is `unit x quantity`. When the catalog models tiers or blocks
  (a TMF620 price with a `pricingLogic` / `PriceTier`), the extension is a new field in the stored JSON and a
  step in `domain.QuoteUsage`, not a change of the wire. Free usage inside an allowance is a price of zero
  (answered `200` with net 0), as Rating expects.
* **Money.** Exact arithmetic (`math/big` rationals), **rounded once**, half up to cents, never per unit:
  `net = round2(unit x quantity x (100 - discount%) / 100)`, `tax = round2(net x rate)`, gross = net + tax; the
  tax amount is authoritative, Rating adds no rule. The discount is a **percentage of the list price**, exactly
  like a cart line (section 2): the customer's tier discount first, then every campaign that applies, added up
  (no compounding) and never beyond 100 %. Differences from the cart that follow from the quantity: the discount
  is applied to the whole quantity (a cart rounds it per unit, which a sub-cent unit price cannot), and campaigns
  are evaluated **at `usageDate`** (the moment of the usage), not at the time of the call, so a late-rated
  record gets the campaign of its day; the tier is the one replicated now (no history is kept). VAT is the rate
  of the price's tax category (`PRICING_TAX_RATES`, else `PRICING_VAT_RATE`), exclusive, by the customer's country like a cart (the same `category@REGION` rule).
* **Authentication is opt-in by configuration, never open.** With `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` set the
  endpoint validates the token (`pkg/apiauth`); with neither set it answers `503` (so compose and deployments
  without usage rating need no issuer and keep starting); with only one set the service does not start.
  Rejected: requiring them always (it would stop every existing deployment, including compose, from starting).
* **The customer must be replicated.** A customer whose tier is not in the replica yet is a `503`, never a guess
  at Standard (a cart gets no answer in the same case). No usage price is a `404` whoever asks, so it is decided
  before the customer is looked at.

## 3a. Pending carts and replica backfill
A cart Pricing cannot price because a replica row is missing (the customer's tier not replicated,
an offering without a price, or mixed currencies that a price change could fix) is remembered in
`pending_carts` (latest version per cart: `cart_id`, `customer_id`, `version`, `items`; audited). A
cart with no customer or nothing to price is not remembered: only a new cart version can change that.

When a replica row is written (`SyncCustomerTier`, `SyncOffering`), the use case then prices the
pending carts of that customer / holding that offering (`RepriceUseCase`, the same pricing code as
`PriceCart`). A cart that is priced is deleted from `pending_carts` (only when the stored version is
not newer than the priced one); one that still misses a row stays. The answer is the usual
`cmd.cart.price.update` for the pending version, so the stale-price protection of section 3 applies
unchanged. A failure while repricing fails the replica message, which is retried (the replica
write is idempotent and a repeated answer for a version is applied once by the cart). Repricing
also runs for an older or repeated replica event (a no-op write): harmless, the answer is the
same.

**Backfill of customers and offerings that existed before Pricing was deployed.** Decision: no
change to customer-management or product-catalog-management, no new command or bulk-export API.
Their events carry the whole customer / offering, so a one-off republish is an update of the row
(any `evt.customer.updated`, `evt.catalog.offering.updated`; e.g. re-saving each customer and
offering through its API) and fills the replica; Pricing then prices the carts waiting for it.
Pending carts only exist for carts that arrived after this slice is deployed. **Carts already left
in `Pricing` before it was deployed** (decision `gap-023-pricing-replica-backfill-followups`): no
one-off re-pricing is built. Pricing keeps no record of those carts, and republishing
`evt.cart.session.updated` is the cart service's job (a new command or script in another service)
for a demo-scale, short-lived state; such a cart is priced at its next change (any edit bumps its
version and republishes the event), as before. A cart can be recovered by hand by editing it.

**Pruning.** A pending cart still unpriced after `PRICING_PENDING_CART_TTL` (a Go duration, default
`720h`, 30 days; unset or empty is the default, a value that is not a positive duration stops the service
at startup with `invalid PRICING_PENDING_CART_TTL ...`, via `pkg/envconfig`) since it was last written is abandoned: `PendingCartPruner` deletes such rows once
at start and then every hour. A cart that changes is rewritten with a fresh timestamp and one that
is priced is deleted at once, so the prune only ever removes rows nothing will complete.

A pending cart that is not edited for the TTL is pruned even if the missing replica row would
still have arrived later: when it does, nothing is left to price, so a long-lived untouched cart is
priced only at its next edit (which republishes the event).

**The republish is real.** `customer-management` (`HandleUpdateCustomer`) and
`product-catalog-management` (`UpdateProductOfferingUseCase`) publish `evt.customer.updated` /
`evt.catalog.offering.updated` on every successful update, whether or not a value changed, and the
offering is stamped with a fresh `lastUpdate` (so the replica's order check accepts it); both are
pinned by a test (`TestHandleUpdateCustomer_Flows`, `TestUpdateOffering_ResavingUnchangedStillPublishesWithAFreshLastUpdate`).
Runbook: re-save every customer (PATCH with its current name) through the API; each emits the event and
fills the replica. For offerings run `scripts/republish-offerings.sh` (all offerings, or
`--usage-prices-only`) instead of re-saving each one.

## 3. Stale-price protection
`evt.cart.session.updated` carries the cart (`id`, `customerId`, `version`, `items`).
`cmd.cart.price.update` carries `forVersion`, the version it priced. The cart applies an answer only
when `forVersion` is its current version and drops it otherwise (the newer version's own event
already triggered a newer price).

## 4. `cmd.cart.price.update` payload
Schema: `docs/interfaces/pricing.json`.
```json
{
  "cartId": "...", "forVersion": 4,
  "itemPrices": [{"itemId": "...", "unitPrice": 40.00, "currency": "EUR", "taxRate": 0.24,
                  "discounts": [{"name": "VIP tier discount", "amount": -10.00}],
                  "oneTime": {"priceType": "oneTime", "unitPrice": 99.00, "currency": "EUR",
                              "taxRate": 0.10, "netAmount": 198.00, "taxAmount": 19.80}}],
  "totalPrice": {"amount": 99.20, "netAmount": 80.00, "taxAmount": 19.20, "taxRate": 0.24, "currency": "EUR",
                 "oneTime": {"priceType": "oneTime", "amount": 217.80, "netAmount": 198.00,
                             "taxAmount": 19.80, "taxRate": 0.10, "currency": "EUR"}}
}
```
`totalPrice.amount` is the recurring gross total (tax in section 2); the `oneTime` objects are the
separate fee price and are absent when no item has a fee. The cart ignores `discounts` and, until
`gap-008-onetime-fee-cart`, the `oneTime` objects.

## 5. Persistence
Postgres, golang-migrate (`internal/infrastructure/postgres/migrations`), no AutoMigrate:
`price_lookup` (with the one-time fee columns, migration 000007), `customer_tiers`, `campaigns`, `pending_carts`, `usage_prices` (section 2a, migration 000008) (all audited), `outbox_events`, and the GDPR `erased_customers` ledger (section 7, migration 000009; not audited, it holds only HMACs).

**Replicas are order-safe.** Each replica row carries `source_updated_at`, the producer's own
timestamp of the state it holds: the offering's `lastUpdate` (`evt.catalog.offering.*`), the
customer's `updatedAt` (`evt.customer.created|updated`) and the campaign's `updatedAt`/`deletedAt` (a
delete leaves a tombstone, `active = false`); an event without one is ordered by its
receipt time (last-write-wins, as before). The upsert is conditional
(`ON CONFLICT ... DO UPDATE ... WHERE row.source_updated_at < EXCLUDED.source_updated_at`), so an
older or out-of-order event changes nothing and a redelivery of the same event (equal timestamp)
is a no-op. The cart's `product_prices` replica has the same last-write-wins pattern; it is a
different service and is not changed here.

**Offering price removal.** An `evt.catalog.offering.deleted`, or an `updated` with no
recurring or one_time price, *deactivates* the `price_lookup` row (`active = false`) instead of
deleting it. The row stays as a tombstone with its `source_updated_at`, so an older event
arriving later cannot bring the price back (a plain delete could not give that). Pricing then
treats the offering as having no price: a cart containing it gets no answer (all or nothing,
section 2), and carts that already hold a price keep it. A delete carries the catalog's own
`deletedAt`, so it is ordered like every other write, on the catalog's clock. A delete event
without `deletedAt` (one published before the field existed) has no safe order, so it is
dead-lettered (`rabbitmq.Permanent`) instead of being ordered by its receipt time, which let a
delayed or replayed delete deactivate an offering re-created since. A newer `updated` with a price reactivates the row. The
delete key is covered by the existing `evt.catalog.offering.#` binding of
`q.pricing.catalog.sync` in `scripts/rabbitmq/definitions.json` (pinned by
`cmd/server/topology_test.go`).

The answer is written to the
transactional outbox and relayed by the outbox worker to `ex.domain.commerce`, with the
`X-User-ID`/`X-Correlation-ID` of the message that caused it (never an Authorization token).

## 6. Operations
* Config: `DB_URL` (required), `RABBITMQ_URL`, `PRICING_VAT_RATE` (service default 0, see 2; the compose file and the chart set the demo value 0.24), `PRICING_TAX_RATES` (rate table per tax category, default empty; the demo value is `reduced=0.10,zero=0`), `PRICING_PENDING_CART_TTL` (how long a pending cart waits before it is pruned, default 720h, see 3a), `PRICING_ERASURE_QUEUE` and `ERASURE_REF_KEY` (the GDPR erase, off while the queue is unset, see 7), `HTTP_PORT` (probe server and usage price endpoint, default 8080), `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (the usage price endpoint's token issuer, both or neither, see 2a; `CUSTOMER_ID_CLAIM_KEY` and `APP_ENV` as in `pkg/apiauth`), `DB_*` pool.
* Backfill of usage prices: an offering's usage prices arrive with its next `evt.catalog.offering.*`, and offerings that existed before migration 000008 answer `404 no usage price` until then. Run `scripts/republish-offerings.sh --usage-prices-only` once after deploying this slice (and after restoring a database): it sends `cmd.catalog.offering.republish` (product-catalog-management, section 3.5 of its ARCHITECTURE.md), which re-emits `evt.catalog.offering.updated` with a fresh `lastUpdate` for every offering that has a usage price, and this service's consumer fills `usage_prices` from them. It is idempotent, so a repeat is harmless, and it needs no re-save of the offerings. Migration 000008's down file drops the table (`-- LOSSY`: a rollback past it needs the republish again).
* Rating reaches the endpoint at `PRICING_URL` (the pricing release's Service, `http://<release>-pricing:8080`, chart `service.enabled`) with a client-credentials token of the scope `usage:price`.
* Probes: `/healthz` (liveness), `/readyz` and `/health` (database and broker).
* Known limits: a cart that Pricing could not price is priced when the missing replica row
  arrives (section 3a), but only if it became pending after that slice was deployed (carts
  stuck in `Pricing` before are priced at their next edit), and replica rows of customers and
  offerings that existed before Pricing was deployed need a one-off republish (section 3a).
  Pending rows of abandoned carts are pruned after the ttl. The cart records
  `customerId` and stores gross/net/tax/rate (`gap-023-pricing-cart-reactive`).

## 7. GDPR erasure (`real-gdpr-erasure-pricing`)
Contract: `docs/architecture/PERSONAL_DATA.md` section 4; event shapes `docs/interfaces/customer-erasure.json`.
Pricing holds two kinds of personal data, both D2 (operational, no legal retention duty), so both are
**deleted**, not anonymised: the customer's `customer_tiers` row (its `id` is the customer id) and their
`pending_carts` (`customer_id`, the items). `price_lookup`, `usage_prices` and `campaigns` are catalogue data
with no customer. Pricing keeps no financial record: the price it answers is stored by the cart and the quote,
which anonymise their own copies.

* **Consumer.** `evt.customer.deleted` (`{"id": ...}`) on the exchange `customer.events`, on the service's own
  durable queue named by `PRICING_ERASURE_QUEUE` (`q.pricing.customer.erasure`, dead-letter exchange
  `q.pricing.customer.erasure.dlx`, DLQ `.dlq`, binding `customer.events -> q.pricing.customer.erasure :
  evt.customer.deleted`). A malformed body is dead-lettered without retries, a database failure is retried
  (`erasure.Handler`). **The consumer is off while `PRICING_ERASURE_QUEUE` is unset** (a warning is logged at
  start): the queue, its DLQ and the binding must first be provisioned in `scripts/rabbitmq/definitions.json`
  and the chart must set the variable and `ERASURE_REF_KEY`, because production declares queues passively and
  a queue missing from the definitions would stop every consumer of the service. That wiring is the task
  `real-gdpr-erasure-pricing-followups`; until it lands nothing is erased and no ledger is checked.
* **One transaction** (`repository.Eraser.EraseCustomer`, as `system.pricing`, under the customer's advisory lock):
  deletes the `customer_tiers` row and the `pending_carts`; redacts the customer's `audit.logged_actions` rows in
  place (`audit.redact_subject`, migration 000010: a redacted tier row keeps `tier` and the timestamps, a
  redacted cart row keeps only `cart_id`, `version` and `updated_at`; `user_name` equal to the customer's id
  becomes the tombstone id, PERSONAL_DATA.md 4.8); scrubs the `outbox_events` rows written on behalf of the
  customer (`headers` name them as `X-User-ID` or `user`: the payload of `cmd.cart.price.update` names a cart,
  never a customer): payload replaced by `{"redacted": true}`, a still-pending row becomes `DEAD` (never relayed;
  the column has no CHECK constraint, so no migration), and the user is removed from the headers of every such
  row; inserts the customer into `erased_customers` (the HMAC `customer_ref`, never the id); queues
  `evt.privacy.customer.erased` in the outbox (the relay publishes it to `privacy.events` with a context that
  holds no values). An id in another form (upper case, braces) is the same customer (`erasure.CanonicalCustomerID`);
  an id that is not a uuid cannot be in the uuid columns, so only the ledger, audit and outbox steps run.
* **Indexed audit lookup**: `audit.redact_subject` finds the customer's audit rows through five expression indexes on
  `audit.logged_actions` (`original_data ->> 'customer_id'` and `'id'`, the same two on `new_data`, and `user_name`;
  migrations `000012` to `000016`, one `CREATE INDEX CONCURRENTLY` file each, the kit's `AuditRedactIndexMigrations`)
  instead of reading every audit row (measured by the kit: 4 to 6 s over 1 000 000 audit rows scanning, 13 to 24 ms
  indexed); migration `000017` re-renders it with `IndexedLookup`. Rolling back past `000017` needs nothing: the older
  function is correct with the indexes, only slow; a failed index build leaves an `INVALID` index to drop by hand
  (MIGRATIONS.md s.3). `audit_index_migrations_test.go` pins the files to the kit's rendering and the upgrade with audit rows in place.
* **Redelivery** changes nothing (the audit rows no longer match, the rows are gone) and confirms again with outcome
  `nothing_found`; an unknown customer is `nothing_found` and still gets the tombstone.
* **Late writes** check the ledger under the same lock: a late or redelivered `evt.customer.created|updated` does not
  recreate the tier (`UpsertCustomerTier`), a cart change of an erased customer is not remembered as pending
  (`SavePendingCart`), and a write whose acting user is an erased customer is audited as `system.pricing` with no user in
  the outbox headers (`withActor`, `SaveEvents`), so the id never comes back in a row no later erase would redact.
* **Not changed.** There is still no outbox pruner (PERSONAL_DATA.md 3.11), so PUBLISHED rows stay; the scrub covers
  all of them (retention horizon of a century) and clears their headers. Messages already published (the cart events
  that carry the customer id) are not rewritten; the DLQ purge is the runbook's (`docs/ERASURE_RUNBOOK.md`).
