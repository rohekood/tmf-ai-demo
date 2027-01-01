# Architecture: Recommendation Service

## Overview
The Recommendation service answers one question about a customer: **which offers should we put in
front of them** (TMF680 Recommendation Management, `docs/ANALYSIS.md` s.2.1 and s.2.6;
`docs/ANALYSIS_BROADBAND.md` s.1.1, "Recommender rules"; owner answer D to Q1 on
`gap-025-order-to-cash-scope`). This is the **first slice**: rule-based up-sell and cross-sell. AI
ranking of the rule candidates is an optional port, off by default (section 5a).

* **Stateless and read-only.** No database, no events published, no RabbitMQ queue or binding of
  its own (nothing added to `scripts/rabbitmq/definitions.json`). A recommendation is computed per
  request and not stored.
* It reads **the catalog** and **the customer** over the RPC queries those services already answer,
  and **the customer's products** over Product Inventory's TMF637 REST API.
* One HTTP port (`HTTP_PORT`, default 8080) serves the API and the probes.

## 1. Data it reads (`internal/usecase`, `internal/adapter`)
| Data | Source | How |
|------|--------|-----|
| Customer tier and status | Customer Management | RPC `query.customer.get` on `customer.events` (`{"customerId"}` -> `{id, tier, segment, status}`); a `NOT_FOUND` reply is an unknown customer |
| Offerings: lifecycle, sellable flag, validity, prices, category ids | Product Catalog | RPC `query.catalog.offering.list` on `catalog_events` |
| Category names | Product Catalog | RPC `query.catalog.category.list` on `catalog_events` |
| Offerings the customer holds | Product Inventory | `GET /tmf-api/productInventory/v4/product?relatedParty.id=<customer>` with the service's bearer token (all pages; a `terminated` or `cancelled` product does not count) |

The catalog read (offerings and categories together) is cached for `CATALOG_CACHE_TTL` (s.7); the
customer and the holdings are read on every request. The RPC client uses the broker's direct reply-to, so no reply queue is declared. Each query has a
5 s timeout (the inventory call too). The customer is read first, so an unknown customer fails
before anything else is read. **Any failed read fails the request** (502): offering an acquisition
to a customer whose holdings could not be read would be a wrong answer, not a partial one.

An offering is **available** when it is `Active`, sellable and inside its `validFor` period.
Its price is the first `recurring` price (else the first price, as Pricing reads a one-time-only
offering). An offering with no price at all, or a price without a currency, is **unpriced** (`Offering.Priced` false), which is not
the same as a price of 0. Categories are matched by name, case-insensitively.

## 2. Rules (`internal/core/domain`)
Terms: *access* offering = in category `Internet` or `Fiber`; *device* offering = in category
`Devices`; the customer *holds* an offering when one of their products refers to it (a held offering
that was retired since still counts: it is looked up in the whole catalog, not only the available
part).

| Rule id (`reasonCode`) | Type | Applies when | Recommends |
|------------------------|------|--------------|------------|
| `UPSELL_NEXT_TIER` | up-sell | holds access; tier is not Premium or VIP | the cheapest available access offering dearer than the dearest access offering held, in the held currency |
| `UPSELL_PREMIUM_TIER` | up-sell | holds access; tier is `Premium` or `VIP` (any letter case) | the dearest available access offering, if dearer than the dearest held, in the held currency |
| `CROSSSELL_DEVICE` | cross-sell | holds access, holds no device | every available device offering, cheapest first |
| `STARTER_ACCESS` | acquisition | holds no access offering (a customer with no products, or with devices only) | every available access offering, cheapest first |

Common to all rules:
* An offering the customer holds, or that is not available, is never recommended.
* Order: up-sell, then cross-sell, then acquisition (the last two never both apply); within a rule
  cheapest first, ties by offering id, so the answer is deterministic. `priority` is the 1-based
  position.
* **Unpriced offerings are skipped**: an offering without a price is never recommended (it would
  rank as the cheapest and be offered first as the starter line, and never be up-sold). A held
  unpriced access offering still counts as holding access (no starter offer, device cross-sell
  applies) but gives no price baseline, so there is no up-sell for a customer whose only access
  offering is unpriced. Rejected: ranking unpriced offerings last (still offers something Pricing
  cannot quote).
* **Prices are compared only within one currency** (codes compared case-insensitively). The
  up-sell looks only at offerings in the held access offering's currency; a customer holding access
  in several currencies is compared in the first currency alphabetically (deterministic). The
  starter-access and device lists are ranked per currency: currency code first, then price, then
  id. Rejected: converting currencies (no rates available) and filtering the catalog to one
  currency (the service has no home currency).
* A customer whose status is not `Active` (`Suspended`, `Closed`) gets an empty list.
* The result is cut to `limit` (default 5, 1 to 20).
* Tiers are the ones Customer Management stores and Pricing discounts (`Standard`, `Premium`,
  `VIP`), matched case-insensitively (the reason text uses the canonical spelling); an unknown or
  missing tier is treated as `Standard`.

Each rule is covered by `internal/core/domain/domain_test.go`.

With the demo catalog seed (Fiber Internet 1000 at 49.90, Fiber Internet 500 Installed at 29.90,
Wifi 6 Router at 4.90): a customer without products gets both fiber lines, 500 first; a holder of
Fiber 500 gets Fiber 1000 (up-sell) then the router (cross-sell); a holder of Fiber 1000 and the
router gets nothing.

## 3. REST API (`internal/adapter/handler`)
| Method and path | Result |
|-----------------|--------|
| `POST /tmf-api/recommendationManagement/v4/queryProductRecommendation` | 201 `QueryProductRecommendation`. Body `{"relatedParty": [{"id": "<customer>", "role": "customer"}], "limit": 5}`: the customer is the first party with role `customer`, else the first without a role; `limit` is optional. The answer is `{id, @type, relatedParty, recommendationItem: [...]}`; an item is `{id, @type: ProductRecommendationItem, priority, productOffering: {id, name}, recommendationType (up-sell, cross-sell, acquisition), reasonCode (the rule id), reason, recurringPrice: {value, unit}}`. `limit`, `recommendationType`, `reasonCode`, `reason` and `recurringPrice` are extensions. No recommendation is an empty list, still 201. |

Errors are the TMF error body `{code, reason, message, status}`:
* **400**: body is not JSON, no customer party, a customer id that is not 1 to 128 plain identifier
  characters (letters, digits, `_ . : -`, starting with a letter or digit; the id is passed on to
  other services), or `limit` outside 1 to 20.
* **404**: the customer does not exist.
* **502**: the catalog, the customer service or Product Inventory did not answer or answered
  something unusable. The detail is logged, never returned.

The resource is not stored, so there is no `GET` and no `href`. `queryServiceRecommendation` is not
implemented (s.8). The API is unauthenticated and cluster-internal like the other order-to-cash services
(platform-wide scope enforcement is `gap-010-backend-scope-enforcement`).

## 4. Logging and privacy
The service logs the opaque customer id and counts, nothing else: no names, no contact data, no
offering prices. Errors from dependencies are logged with their error chain (which holds no
customer data) and are not echoed to the caller.

## 5. Layout and configuration
Hexagonal: `internal/core/domain` (the rules, pure), `internal/core/ports`, `internal/usecase`,
`internal/adapter/{handler,rpc,inventory,ranker}`, `cmd/server` (wiring; seams for tests).

| Variable | Default | Meaning |
|----------|---------|---------|
| `RABBITMQ_URL` | `amqp://guest:guest@localhost:5672/` | broker for the catalog and customer queries |
| `PRODUCT_INVENTORY_URL` | `http://localhost:8085` | Product Inventory base URL (compose sets `http://product-inventory:8080`) |
| `AUTH_TOKEN_URL` | required | the issuer's token endpoint (Auth0 `https://<domain>/oauth/token`; dev-auth `http://token-issuer:9000/token`) |
| `AUTH_AUDIENCE` | required | the API audience of the token asked for |
| `PRODUCT_INVENTORY_CLIENT_ID` / `_CLIENT_SECRET` | id required, secret empty only for the dev-auth issuer | the service credential: Product Inventory's read API answers a bearer token only, so the service reads holdings as itself with an OAuth2 client-credentials token for `product:read:any` (`docs/architecture/API_AUTH.md`); it does not start without the first three |
| `CATALOG_CACHE_TTL` | `30s` | how long one catalog read is reused (Go duration; `0` disables the cache) |
| `RECOMMENDATION_RANKER` | `rule` | `rule` keeps the rule order; `mock` a deterministic test double (refused with `APP_ENV=production` unless `RECOMMENDATION_RANKER_ALLOW_MOCK=true`); `http` an external ranking service |
| `RECOMMENDATION_RANKER_URL` / `_API_KEY` | none | for `http` only: the provider's URL (https with `APP_ENV=production`) and its bearer key, the key from a secret (tmf-gitops, SOPS), never in the repository |
| `RECOMMENDATION_RANKER_TIMEOUT` | `2s` | per-call bound; a slower provider means the rule order |
| `HTTP_PORT` | `8080` | API and probes (`/healthz`, `/readyz`, `/health`); readiness is the broker connection |

Compose: service `recommendation`, host port `${RECOMMENDATION_PORT:-8093}`. The Helm chart is `releases/charts/recommendation` (off by default in the
`tmf-platform` umbrella; the cluster items are tracked in `raise-gitops-recommendation-chart-items`); the BFF and UI do not call
the service yet (`gap-025-recommendation-bff-integration`).

## 5a. AI ranking behind a port
The rules stay the candidate generator and the guard rails (a held, unavailable, unpriced or
other-currency offering is never a candidate). `ports.Ranker.Rank(ctx, domain.RankRequest)` only
re-orders the candidates the rules produced; the `limit` applies after the re-ordering.
`domain.Reorder` rejects an id that is not a candidate or is repeated, and a ranker can never add
an offering. On any error, timeout or bad answer the use case logs a warning and returns the rule
order, so the ranker is never a new failure mode of the API. With fewer than two candidates it is not
called. Adapters (`internal/adapter/ranker`): `RuleOrder` (the default), `Mock` (dearest first per
currency, a test double) and `HTTP` (the provider contract is
`docs/interfaces/external/recommendation-ranker.md`). No provider is chosen and no credential exists:
see the open question on `gap-025-recommendation-ai-ranker-provider`.

Privacy boundary (TMF680 asks only for the related party and the context to recommend from): a
`RankRequest` holds the customer's **tier**, the **categories** of what they hold (not ids) and the
candidates (id, categories, type, rule, price, currency). It carries **no customer id, name,
contact data or address**; the ranking needs none, and leaving the id out means nothing at the
provider is linkable to a customer, so erasure (GDPR) has nothing to propagate there. A test
asserts the request body of a full run contains none of them.

## 6. Not in this slice
TMF680 gaps against the standard:
* The query resource is not stored: the 201 has no `href`, there is no `GET` of it and no
  `Location` header.
* `queryServiceRecommendation` is **deliberately not implemented** (decision of `gap-025-recommendation-service-query`, s.8).
* The customer is the `relatedParty` with role `customer`, else (fallback) the first party
  without a role; a party with another role is never taken.
* `limit` and the item's `priority`, `reasonCode`, `reason`, `recommendationType` and
  `recurringPrice` are extensions of the standard schema.

Also out: a learned model trained in-service (no behaviour data exists yet), per-customer history and
behaviour signals, promotions and campaigns as inputs (no producing service exists), a rules
table kept in Policy Management or configuration (the rules are code), authentication
(`gap-025-recommendation-api-auth`, after `gap-010-backend-scope-enforcement`).

## 7. Decisions of the follow-up slice
* **Catalog cache** (`internal/adapter/cache`): the catalog read is kept for `CATALOG_CACHE_TTL`
  (default `30s`; `0` reads on every request). Invalidation is by age, so a price or lifecycle
  change shows after at most the TTL; a failed read is never cached (the caller sees the error
  and the stale entry is dropped); concurrent requests on an expired entry share one read. Event
  feeding (`catalog_events`) was rejected: it needs a queue and a consumer for a service that
  declares none, and a bounded staleness of seconds is acceptable for an offer list.
* **Offering with a price but no currency** is treated as unpriced: never recommended and never
  an up-sell baseline (a held one still counts as held). Ranking it last was rejected: its price
  cannot be compared with any other, so there is no honest place for it in the list.
* **Customer holding access in several currencies**: the documented rule is kept (the first
  currency alphabetically, deterministic). "The dearest" cannot be decided across currencies
  and the held products carry no purchase date here; the customer's billing currency is the
  better answer once Customer Management exposes one.
* **Logging**: a customer id that does not exist is an expected `NOT_FOUND` reply of
  Customer Management's `query.customer.get`; it is logged there at Info, not Error, so a
  recommendation for an unknown id does not raise error alerts.

## 8. Decision: queryServiceRecommendation is out of scope
The service recommends **product offerings** only. TMF680's second operation, recommending
service specifications, is not built, for these reasons:
* **No consumer and no rules.** No document says who would ask for a service recommendation or by
  which rules; a rule set would be invented.
* **Specifications are not sold.** A CFS/RFS (for example `RFS_GPON`) is a technical definition
  behind an offering (the `productOffering` link in Service Catalog). Recommending the offering,
  as `queryProductRecommendation` does, already leads to its specifications through order
  decomposition.
* **No clean address-level contract.** What is serviceable at an address is answered per session
  by Qualification (`query.qual.session.get` needs an existing session) and by GIS
  (`query.gis.geography.check`); reading either would couple this stateless service to the
  qualification flow.
* Rejected: recommending Active specifications the customer does not hold (no service holdings
  to read, invented rule), and an endpoint that always answers an empty list (a false claim of
  TMF680 conformance).

Revisit when an owner names a consumer and rules and Qualification exposes an address-level
serviceability query; the read side would then be Service Catalog's
`GET /tmf-api/serviceCatalogManagement/v4/serviceSpecification`.
