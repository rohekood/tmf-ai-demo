# Design 03: Async Cart & Pricing (Reactive)

> **Status: partly built.** Owner decision Q2 (2026-12-21): pricing is a separate
> `services/pricing` service as described here. Built (task `gap-023-pricing-service`): the service
> (price and customer-tier replicas, tier discounts ported from qualification, versioned
> `cmd.cart.price.update`), and the cart consuming `cmd.cart.price.update` with stale-version
> protection. Built (task `gap-023-pricing-cart-reactive`): the cart records `customerId` from
> `cmd.cart.item.add` and stores Pricing's gross, net, tax and rate; with `CART_PRICING_SOURCE=pricing`
> (on in compose, **off by default** in code and in the chart, because Pricing is not deployed in the
> cluster) it adds items unpriced (status `Pricing`) and waits for Pricing's answer, then publishes
> `evt.cart.session.priced`. **Not yet built**: removing the cart's inline pricing and `product_prices`
> (`gap-023-pricing-cart-inline-removal`, after Pricing is deployed), the replica backfill, and net/tax/gross in
> self-service (follow-up tasks). Campaigns are built (`gap-023-pricing-campaigns`, s.5 step 3). Tax is built
> (`gap-023-tax-calculation`): one configurable VAT rate, exclusive, see s.5. Customer-tier discounts moved out of
> `services/qualification` (`gap-023-tier-discounts-to-pricing`): qualification offers carry the catalog base
> price for every caller and only Pricing applies tiers, so with `CART_PRICING_SOURCE=inline` (being removed) the
> cart no longer gets a tier discount.
> Details: `services/pricing/docs/ARCHITECTURE.md`. `evt.cart.session.priced` has a consumer since
> `gap-025-quote-management`: `services/quote` replicates it and quotes from it (`services/quote/docs/ARCHITECTURE.md`).

## 1. Overview
The Shopping Cart is a **Reactive State Machine**. It does not calculate prices itself. Instead, it maintains the list of items and reacts to `cmd.cart.price.update` commands sent by a dedicated Pricing Service (after it consumed `evt.cart.session.updated`). This decoupling allows complex pricing rules (tax, bundles, discounts) to evolve independently of the Cart.

## 2. The Logic Flow (Event Ping-Pong)
This pattern is known as **Choreography**.

```mermaid
sequenceDiagram
    participant BFF
    participant C as Cart Svc
    participant P as Pricing Svc
    
    BFF->>C: cmd.cart.item.add (Fiber Deal)
    activate C
    C->>C: Add Item (Price = 0 / Unknown)
    C->>P: evt.cart.session.updated (Items, CustID)
    deactivate C
    
    activate P
    note over P: Look up Price in local price_lookup replica<br>Apply Bundle Discount<br>Calculate VAT
    P->>C: cmd.cart.price.update (CartID, Total: 50EUR)
    deactivate P
    
    activate C
    C->>C: Update Totals
    C->>BFF: evt.cart.session.priced (Ready for Checkout)
    deactivate C
```

## 3. Topics & Payloads

### 3.1 Command: `cmd.cart.item.add`
**Queue**: `q.cart.command`
**Payload**:
```json
{
  "cartId": "CART_123",
  "offeringId": "PO_FIBER_1G",
  "quantity": 1
}
```

### 3.2 Event: `evt.cart.session.updated` (The Trigger)
Broadcast when the user modifies structure.
**Payload**:
```json
{
  "cartId": "CART_123",
  "items": [
    {"id": "metrics-1", "offeringId": "PO_FIBER_1G", "params": {...}}
  ],
  "customer": {"id": "CUST_555", "region": "EU_DE"}
}
```

### 3.3 Command: `cmd.cart.price.update` (The Callback)
Sent by Pricing Service back to Cart Service. An offering with a one-time fee (an install fee) adds an
optional `oneTime` price to the item and to `totalPrice` (delivered in Pricing and stored by the cart, see
section 5); full schema in `docs/interfaces/pricing.json`.
**Payload**:
```json
{
  "cartId": "CART_123",
  "itemPrices": [
    {
      "itemId": "metrics-1", 
      "unitPrice": 50.00,
      "discounts": [{"name": "Bundle Promo", "amount": -10.00}]
    }
  ],
  "totalPrice": {
    "amount": 48.00,
    "netAmount": 40.00,
    "taxAmount": 8.00,
    "taxRate": 0.20,
    "currency": "EUR"
  }
}
```

## 4. Handling Race Conditions
Since the user might add Item B while Pricing is calculating Item A:
*   **Version Check**: `evt.cart.session.updated` includes a `version` (int).
*   **Optimistic Locking**: `cmd.cart.price.update` includes `for_version`.
*   **Logic**: If Cart is now at Version 5, but Pricing sends prices for Version 4, the Cart **discards** the price update. (The Cart knows a new `evt.cart.session.updated` for V5 was already sent and a new Price is coming).

## 5. Pricing Engine Internals
The Pricing Service owns a local price replica (pure EDA, no RPC, plan 3.2) and keeps no cart state
beyond `pending_carts`: the latest version of a cart it could not price because a replica row was
missing, priced when the row arrives and pruned when abandoned (`services/pricing/docs/ARCHITECTURE.md` 3a).
1.  **Catalog Lookup**: query the local `price_lookup` replica, fed by `evt.catalog.offering.*`
    (order-safe by the offering's `lastUpdate`; a delete or a price-less update deactivates the row).
    One unit price per offering: the first `recurring` price, else the first `one_time` price (several
    recurring prices are not summed or converted; the winner keeps its currency). A one-time fee next to a
    recurring price (an install fee) is **delivered in Pricing** (`gap-008-onetime-fee-pricing`, owner
    decision 2026-12-24): the replica keeps the offering's one-time price (amount, currency, tax
    category) beside the recurring one and the answer carries it as a separate `oneTime` price on the
    item and a `oneTime` entry in `totalPrice`, next to the recurring amounts (which never include it);
    VAT applies to it at the rate of the fee's own tax category, the tier discount and campaigns do
    not; it is charged once, with the first bill. An offering with *only* a one_time price is still priced as its
    recurring unit price (no fee). Today that means a device sold outright is a recurring amount: it is in
    the recurring total (the self-service shows it under "Total per month"), the credit check receives it as
    `monthlyAmount`, and billing treats it as recurring; the checkout saga captures that recurring gross
    once at checkout only because bills do not exist yet. Pricing it as a fee instead is deferred because a fee-only cart would have a recurring total of 0, which payment
    (amount > 0), the credit check and the UI cannot handle until the fee is charged
    (`gap-008-onetime-fee-payment`); then `pricing-one-time-only-offering-as-fee` prices it as a fee
    (`oneTime` only; the cart's always-present recurring entry carries 0). Wire shape: `docs/interfaces/pricing.json`. **Delivered in the
    cart** (`gap-008-onetime-fee-cart`): it stores the item and total fee next to the recurring
    price and exposes them in the TMF663 cart (`cartTotalPrice[]`, recurring first and a `oneTime`
    entry only when there is a fee, and `items[].itemPrice[]`, always present on an item: recurring first, a `oneTime` entry only with a fee; the flat recurring fields are
    unchanged; a repriced cart that loses its fee loses the entry; any item change clears the fee
    until Pricing answers) and in `evt.cart.session.updated` / `.priced`; shape in
    `docs/interfaces/shopping-cart.json`. **Still planned (other tasks):** the order, quote and
    payment carrying it, the UI and the seed data (`gap-008-onetime-fee-order`, `-quote`, `-payment`,
    `-ui`, `-seed`). See
    `services/pricing/docs/ARCHITECTURE.md` section 2.
    Customer-tier discounts are applied here (moved out of qualification, which now returns the
    catalog base price only).
    Money rule: every amount (discount, unit price, total) is rounded to cents; a VIP 19.99 is 15.99;
    see `services/pricing/docs/ARCHITECTURE.md` 2.
2.  **Tax Calculation** (internal rule, built): exclusive VAT, list prices and item unit prices are net.
    The catalog (TMF620) puts a tax category on an offering's price (`tax[].taxCategory`); Pricing maps
    category (and region, once a cart carries one) to a rate from its own table (`PRICING_TAX_RATES`),
    and an offering without a category takes the default `PRICING_VAT_RATE` (a fraction, default 0).
    Tax is `round2(net of a rate x rate)` per rate on the net after the tier discount, summed;
    `totalPrice.amount` (the "taxIncluded" value of the original sketch) is the gross
    `round2(net + tax)`, with `netAmount`, `taxAmount` and `taxRate` alongside (the effective rate when
    the rates are mixed) and a `taxRate` on each item price. With mixed rates `totalPrice.taxRate` is informational: readers use `taxAmount`/`netAmount` and never recompute tax from it (119.98 x 0.1234 = 14.81 vs the real 14.80). An external tax provider is out of scope.
3.  **Campaign Check**: Apply active campaigns from Pricing's own event-fed `campaigns` replica (no RPC): `evt.campaign.created|updated|deleted` on `tmf.events` -> `q.pricing.campaign.sync`. Matching, in-window campaigns become named discounts alongside the tier discount. Until a promotion service publishes these events, Pricing prices without campaigns.

This design ensures the Cart is "fast & dumb" while Pricing is "slow & smart".
