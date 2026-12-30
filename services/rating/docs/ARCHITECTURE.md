# Architecture: Rating Service

## Overview
Rating turns what a customer ordered into **charge records on the customer's billing account**
(`docs/ANALYSIS_BROADBAND.md` s.1.1 Billing: Rating; `docs/ANALYSIS.md` s.2.2; owner answer D to Q1
on `gap-025-order-to-cash-scope`). This is the **first slice**: the recurring and one-time charges
of a completed order. **Usage rating (TMF635) is a later split** (`gap-025-rating-usage`).

Northbound: a read-only REST API (TMF678 `appliedCustomerBillingRate`) behind a bearer token
(`gap-025-rating-api-auth`, section 4). Southbound: nothing. The service publishes no events (so it has no
outbox, see the decisions below), calls no other service and keeps no replica.

```
ex.domain.order  evt.order.management.completed -> q.rating -> one charge per order item and type
                 (dead letters: q.rating.dlx -> q.rating.dlq)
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
  cent. The charge records are the billing truth from here on; this is accepted for the first slice.

## 2. Model (`internal/core/domain`)
**Charge** = TMF678 `AppliedCustomerBillingRate`: `type` (`recurring` | `oneTime`), the order, the
order item (`itemKey` = the item's id, `#<position>` for an item without one), the offering, the
quantity, unit amount, net, VAT rate, tax, gross (cents), currency, `billed` (false) and `ratedAt`.

**The billing account is the customer id.** Account Payment keeps one billing account per customer
(`billing_accounts.customer_id` is unique) in its own database, and Rating reads no other service's
database, so a charge names its account by the customer id (`billingAccount.id`).

An order is rated **as a whole or not at all**: an item that cannot be rated (a malformed or
negative amount, a quantity that is not a positive integer, a recurring entry without `taxRate`, a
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
Read-only, on the same port as the probes (`HTTP_PORT`, default 8080):
* `GET /tmf-api/customerBillManagement/v4/appliedCustomerBillingRate?billingAccount.id=<customer id>[&offset=&limit=]`
  newest first, `X-Total-Count`; `billingAccount.id` is required (1-128 characters).
* `GET .../appliedCustomerBillingRate/{id}`.

Amounts are TMF `Money` (`{"unit":"EUR","value":119.98}`, always two decimals).

**Authentication** (`pkg/apiauth`, `docs/architecture/API_AUTH.md`). Every path but the probes
(`GET /healthz`, `/readyz`, `/health`) needs a valid bearer JWT; an unknown path is a `401` too, so it is not a map of the API.
The service does not start without `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (checked before the database is opened). The scope
is checked before the query string or the id is read.

| Scope | Allows |
| --- | --- |
| `charge:read` | a customer's own charges: the token needs the customer claim, and the billing account is the one whose id is that customer id (one account per customer) |
| `charge:read:any` | the charges of every billing account: operators and calling services. Billing and Invoicing holds a client-credentials token with it to read the account it bills, so that credential can read every customer's charges: keep its secret to that service |

Ownership: a customer lists its own account (the `billingAccount.id` filter may be left out); naming another account is `403`
whether or not it has charges, an empty `billingAccount.id=` is `400` (never "everyone"). A charge by id of another account answers
the same `404` as an unknown id. An operator names the account (the use case refuses a missing one with `400`). A missing scope (or
a customer token without the customer claim) is `403` with `error="insufficient_scope"`. The API only reads, so it writes no audit
row; the order consumer's writes keep their own audit user (`system.rating`) and `X-User-ID` is ignored.

## 5. Operations
* Configuration: `DB_URL`, `RABBITMQ_URL`, `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (all required; for dev-auth runs
  `AUTH_ISSUER_URL=http://token-issuer:9000/`, refused in Kubernetes or with `APP_ENV=production`; `CUSTOMER_ID_CLAIM_KEY` optional), `HTTP_PORT`, the `DB_*` pool settings.
* `/healthz` liveness, `/readyz` and `/health` report the database, the broker connection and the
  consumer. Shutdown on SIGTERM stops the consumer, then the HTTP server, then the pool.
* Migrations are embedded (`internal/adapter/repository/migrations`): 000001 `charges`, 000002 the
  audit trigger (`audit.logged_actions`; the acting user comes from the context, else
  `system.rating`).
* Compose: service `rating` (port 8098), database `tmf_rating_db` from `scripts/db-init.sql`.
  Chart and gitops mirror: `gap-025-rating-chart` (tmf-gitops is on hold).

## 6. Decisions and limits of the first slice
* **Event**: `evt.order.management.completed` (not `created`, which carries no items; not a held
  order, which is not a sold order yet). Product Inventory consumes the same event.
* **No outbox, no `charge created` event.** Nothing consumes it yet; invoicing will read the
  records it needs, and an outbox (a migration and a relay) is added with its first consumer
  (`gap-025-rating-charge-created-event`).
* **Orders started from an accepted quote** are rated like cart-started ones: the quote keeps
  Pricing's per-item rate (`items[].taxRate`), `evt.quote.accepted` carries it and POCV puts it on the
  recurring `itemPrice` entry of the order's cart snapshot (`gap-025-rating-quote-order-tax-rate`); the
  one-time fee entry always had its own `taxRate`. A quote created from a cart priced before that rate
  existed, or accepted before the quote carried it, has an unknown rate: its order still omits `taxRate`
  and is dead-lettered. VAT comes from the catalog's tax category and is never defaulted to 0%, and a
  replay cannot fix it (the order carries no rate): an operator has to rate that order by hand.
* **Carts priced before** the cart migration 000006 have an unknown (NULL) rate on their items
  until repriced (any cart change reprices): the cart omits `taxRate` from their recurring entry
  (a real 0% rate is emitted as 0 and rated), so an order of such a cart is dead-lettered rather
  than rated without VAT.
* No billing period or proration: a recurring charge is "one period of the item"; periods belong to
  invoicing.
