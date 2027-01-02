# 05. Promotion service (TMF671) and the `evt.campaign.*` producer

> Status: design (task `design-tmf677-promotion-campaign-producer`; the id keeps the old, wrong API number).
> Implementation tasks: section 9. Consumer side: `services/pricing/docs/ARCHITECTURE.md` section 2 "Campaigns".
> Event contract: `docs/interfaces/promotion.json`.

**API number.** Promotion Management is **TMF671**. TMF677 is Usage Consumption (owner correction,
2026-12-24); `docs/ANALYSIS.md` still says "TMF677" for promotions, which the follow-up task
`promotion-fix-tmf-number-in-analysis` corrects (that file is a shared area, so it is not edited here).

Sources relied on: the published TMF671 **v4.1.0** OpenAPI (swagger,
`TMF671_Promotion_Management_API_v4.1.0_swagger.json`) from `github.com/tmforum-apis/TMF671_Promotion`,
checked against the v4.0.0 file in the same repository.

- Resources: `Promotion`, `PromotionPattern`, `PromotionAction`, `PromotionCriteriaGroup`,
  `PromotionCriteria`, `TimePeriod`, `EntityRef`.
- Paths: `/promotion`, `/promotion/{id}`, `/hub`.
- Hub event types in v4.1.0 (four): PromotionCreate, PromotionDelete, PromotionAttributeValueChange,
  PromotionStateChange.
- v4.0.0 vs v4.1.0 differences that matter here:
  - v4.0.0 also had the PromotionInformationRequired event; v4.1.0 dropped it.
  - The `Promotion` resource no longer lists `required: [name]` in v4.1.0 (`Promotion_Create` still does).
  - The `actionType` description is unchanged.

The text of the TMF671 user guide
was not fetched; only what the OpenAPI descriptions state is cited.

## 1. Why

Pricing (gap-023) consumes `evt.campaign.created|updated|deleted` from `tmf.events` into its
`campaigns` replica, but no service owns promotions or publishes them, so Pricing prices without
campaigns. This design adds the owner: a **promotion service** that exposes TMF671 and publishes
the campaign events, plus the visibility of the campaign effect on the cart and order.

## 2. Service

`services/promotion`, a Go hexagonal service like its siblings (`internal/core/domain|ports`,
`usecase`, `adapter/handler|repository`), own database `tmf_promotion_db` (golang-migrate, audited
tables, no AutoMigrate), transactional outbox relayed to `tmf.events` at-least-once, probes
`/healthz` `/readyz` `/health`, chart `releases/charts/promotion`, compose service. Campaigns are
catalogue data with no customer: no personal data, nothing to erase (`PERSONAL_DATA.md` is only
referenced; the implementation records that in the service docs).

Rejected: putting campaigns inside Pricing (the owner chose a TMF671 owner; Pricing stays a pure
replica consumer) and inside the catalog (TMF620 `priceAlteration` on a price is the permanent
price, not a time-boxed promotion).

## 3. REST API (TMF671 v4)

Base path `/tmf-api/promotionManagement/v4`, as in the TMF671 `basePath`:

| Method and path | Behaviour |
|---|---|
| `GET /promotion`, `GET /promotion/{id}` | list (filter by `lifecycleStatus`, paging as the other services) and retrieve |
| `POST /promotion` | create (`Promotion_Create`), `201` with `id`, `href`, `lastUpdate` |
| `PATCH /promotion/{id}` | partial update (`Promotion_Update`, merge-patch) |
| `DELETE /promotion/{id}` | delete, `204` |
| `POST /hub`, `DELETE /hub/{id}` | listener registration: **not built** (see section 8, `promotion-tmf-hub`) |

Auth: `pkg/apiauth` bearer tokens, scopes `promotion:read` and `promotion:write` (read for GET,
write for the rest), enforced like the other TMF APIs (`gap-010-backend-scope-enforcement`).
Validation errors are `400`/`422` with the TMF `Error` body.

## 4. Supported subset of the Promotion resource (decision record)

The owner chose the subset on 2026-12-24 (question on the task): one unconditional
percentage-off action; additive after the tier discount and not compounding; `validFor` start
inclusive and end exclusive; no coupons, fixed amounts or targeting. Each point below is mapped
onto TMF671, and where TMF671 is silent the owner's choice stands (the workspace rule: TMF first,
then the owner).

| Point | TMF671 says | Decision |
|---|---|---|
| Resource and name | `Promotion` (`name` required for create: `Promotion_Create` in v4.1.0), `description`, `lastUpdate`, `lifecycleStatus`, `promotionType`, `pattern[]`, `validFor` | `name` becomes the discount's name on the price (`discounts[].name`), 1..200 characters, required (name-required is our own validation on every write, not a TMF rule on the `Promotion` resource, which v4.1.0 no longer marks required); `description` stored, not published |
| Type of promotion | `promotionType`: "basic type are Award/Discount/Reduction"; Discount: `actionValue` is "the value of the discount", `actionEntityRef` "is the product offering" | only `promotionType = "Discount"` (the default when omitted); Award and Reduction are rejected `422` (Reduction is a fixed amount, which the owner excluded) |
| Percentage | `PromotionAction.actionType` is a free string with examples (voice, data, bonus point, voucher, promotion code, an existing offering, currency); `actionValue` is a string | `actionType = "percentage"`, a **TMF extension of the open string**: TMF671 types `actionType` as a free `string` whose description only gives examples ("can be one of the following": voice, data, SMS, bonus point, physical gift, voucher, promotion code, an existing offering, currency), so `percentage` is not in that list but is a legal value of the open field; clients that only know the examples must not be expected to understand it, `actionValue` a decimal string in the open interval (0, 100], e.g. `"15"`. Any other `actionType` (voucher, promotion code, currency, offering, data...) is rejected `422`, which is how "no coupons, no fixed amounts" is enforced |
| Which offerings | Discount: `actionEntityRef` is the product offering (`EntityRef`: `id` required, `@referredType`) | one action per offering with `actionEntityRef {id: <offering uuid>, @referredType: "ProductOffering"}`. An action **without** `actionEntityRef` applies to every offering (maps to `offeringIds: []`); it cannot be mixed with offering-scoped actions. All actions of a promotion must carry the same `actionValue` (one percentage per campaign, the event has one `discountPercent`); otherwise `422`. Offering ids are not checked against the catalog (Pricing ignores an unknown id; no RPC from the promotion service) |
| Criteria / targeting | `PromotionPattern.criteriaGroup` (required) of `PromotionCriteria {criteriaParameter, criteriaOperator, criteriaValue}` | "unconditional" is `criteriaGroup: []`; any criterion is rejected `422` (no targeting: customer segment, channel, cart value...). The shape is kept so targeting can be added later without a new resource |
| Pattern count | `pattern[]` with `priority` ("smaller number means high"), `validFor` per pattern | exactly one pattern. `priority` accepted and ignored (campaigns add up, there is no precedence); a pattern-level `validFor` is rejected `422`, only the promotion's `validFor` counts |
| Validity | `validFor: TimePeriod {startDateTime, endDateTime}` (RFC 3339); inclusivity not stated | `startDateTime` inclusive, `endDateTime` exclusive (owner; TMF silent), both optional (open bound), end must be after start; stored and published in UTC |
| Compounding with the tier discount | not addressed by TMF671 | additive after the tier discount, percentage of the **list** price, never compounding, total capped at the list price (owner; implemented by Pricing, unchanged) |
| Lifecycle | `lifecycleStatus`: "our suggestion would be draft/test/waitForApproval/release/suspend/retirement" | accepted set exactly those six values (default `draft`). **Only `release` is live**: the campaign exists for Pricing while the promotion is `release`; every other status means Pricing has none. Free transitions (a promotion can go release -> suspend -> release); `retirement` is terminal (further PATCH of status `422`). The owner's subset has no approval workflow, so `test` and `waitForApproval` are only labels |

Resource example (create):

```json
{
  "name": "Winter 15",
  "description": "15 % off broadband",
  "promotionType": "Discount",
  "lifecycleStatus": "release",
  "validFor": {"startDateTime": "2027-01-01T00:00:00Z", "endDateTime": "2027-03-01T00:00:00Z"},
  "pattern": [{
    "name": "winter-15",
    "criteriaGroup": [],
    "action": [
      {"actionType": "percentage", "actionValue": "15",
       "actionEntityRef": {"id": "5b7e0d0a-0000-4000-8000-000000000001", "@referredType": "ProductOffering"}}
    ]
  }]
}
```

## 5. Campaign events (producer)

Mapping, per `docs/interfaces/promotion.json` (payload unchanged from what Pricing reads today):

| Promotion state change | Event | Payload |
|---|---|---|
| first time a promotion is `release` (created as `release`, or `draft` -> `release`) | `evt.campaign.created` | whole campaign |
| any change to a promotion that stays in `release` (name, validFor, actions) | `evt.campaign.updated` | whole campaign |
| back to `release` from `suspend`/`test`/... after having left it | `evt.campaign.updated` | whole campaign (Pricing treats created and updated alike and a newer timestamp reactivates the tombstone) |
| a `release` promotion leaves `release` (suspend, retirement, back to draft) | `evt.campaign.deleted` | `{id, deletedAt}` |
| `DELETE /promotion/{id}` of a promotion that was published (is `release`) | `evt.campaign.deleted` | `{id, deletedAt}` |
| anything while the promotion is not `release` (a draft is created, edited, deleted) | none | |

Field mapping: `id` = promotion id (UUID, Pricing dead-letters any other), `name`, `discountPercent`
= the one `actionValue` as a number, `offeringIds` = the `actionEntityRef.id`s (empty: every
offering), `validFrom` = `validFor.startDateTime`, `validTo` = `validFor.endDateTime` (omitted =
open), `updatedAt` = `lastUpdate`. Time-based expiry (`validTo` passes) publishes nothing:
Pricing evaluates the window at pricing time.

**Ordering.** Pricing keeps a row only when the event's `updatedAt`/`deletedAt` is strictly newer
than the stored one (an equal timestamp is a no-op), so the producer must stamp every change of a
promotion with a timestamp **strictly greater than the previous one for that promotion** (clock
time, bumped by 1 microsecond if the clock did not advance), and `deletedAt` greater than the last
`updatedAt`. `lastUpdate` on the resource is that same value, so REST and events agree. The one
exception to "strictly greater" is the startup republish of section 6, which repeats the stored
value (it is not a change). The timestamp is set in the transaction that changes the promotion and
the event is written to the outbox in the **same transaction** (never a dual write); redelivery is
harmless (Pricing is idempotent per timestamp).

**Rejected alternatives**: (a) emit a status-carrying event instead of `deleted` on suspend:
would change Pricing's contract, and the owner said to keep the payload. (b) Publish TMF671's own
`PromotionCreateEvent` envelopes on `tmf.events`: those are the hub (listener) notifications for
REST subscribers, not the internal routing contract; they are a later slice.

Topology: `tmf.events` and the bindings `evt.campaign.created|updated|deleted ->
q.pricing.campaign.sync` already exist in `scripts/rabbitmq/definitions.json`; the promotion
service needs no queue of its own, only publish permission for its broker user (task
`promotion-rabbitmq-wiring`).

## 6. Backfill and bootstrap

On a fresh environment the replica is empty. Like the catalog replicas (Pricing section 3a), the
producer republishes the whole campaign on an update: re-saving a promotion (PATCH with its
current name) republishes it. In addition, on
startup with `PROMOTION_REPUBLISH_ON_START=true` the service queues one `evt.campaign.updated` per
`release` promotion in the outbox (idempotent for Pricing). Default off. The republished event reuses the
**stored `lastUpdate` as `updatedAt`**, with no bump: a bumped timestamp would break the rule that
`updatedAt` equals the resource's `lastUpdate` (section 5), and the republish changes no resource. The
consequence is that it is a no-op for Pricing rows that already exist (not newer than the stored one)
and fills an empty replica; it cannot overwrite a newer row.

## 7. Cart and order visibility (TMF `priceAlteration`)

Owner: the cart and order should show the campaign effect as a TMF `priceAlteration`. Checked
2026-12-31: **they did not; built by `cart-order-price-alteration`** (see the end of this section).
Pricing's `cmd.cart.price.update` carries
`itemPrices[].discounts [{name, amount}]` (tier discount and campaigns, named), but the cart,
quote and order contracts (`docs/interfaces/shopping-cart.json`, `quote.json`,
`order-management.json`) have no `priceAlteration`; only the catalog's `productOfferingPrice`
carries one (TMF620). Tracked as `cart-order-price-alteration` (cart/quote/order map each
`discounts[]` entry to a TMF622/TMF663 `priceAlteration` with `name`, `priceType`,
`price.dutyFreeAmount` (negative) and `applicationDuration`; the campaign is recognisable by its name,
which is the promotion's name; no extra field in the Pricing contract).

As built: the cart maps each `discounts[]` entry to one `priceAlteration` on the **recurring**
`itemPrice` entry of its item (TMF663 cartItem / TMF622 orderItemPrice): `name` as Pricing sent it,
`priceType: recurring`, `price.dutyFreeAmount {unit: the item's currency, value: Pricing's amount}`,
negative, per unit, net, copied without rounding again (Pricing rounds to the cent). `unitPrice` stays
the price after the alterations (TMF: `price` is what the customer pays, the alterations explain it).
`applicationDuration` is omitted: Pricing states no duration and TMF622 makes it optional, so the
alteration lasts as long as the price. A repricing replaces the list, so an ended campaign
disappears. The cart stores the list on `cart_items.price_alterations` (jsonb, migration 000011),
the quote carries it in its items (`items[].priceAlteration`, no migration: the items are JSON) and
shows it as TMF648 `quoteItemPrice[].priceAlteration` on the `unitPrice` entry, POCV puts it back on
the recurring entry of the order's cart snapshot, and Order Management stores and returns it as
received (`productOrderItem[].itemPrice[].priceAlteration`).

## 8. Out of scope (documented, not built)

Coupons and promotion codes, fixed-amount reductions (TMF671 `Reduction`), awards, criteria and
targeting, per-pattern validity and priority precedence, caps and usage limits, `/hub` listener
notifications (`PromotionStateChangeEvent` etc., task `promotion-tmf-hub`), a UI for campaigns.

## 9. Implementation tasks (on the board)

1. `promotion-service-scaffold`: service, migrations, domain validation of the subset, REST CRUD.
2. `promotion-campaign-event-producer`: outbox publisher and the lifecycle-to-event mapping.
3. `promotion-rabbitmq-wiring`: broker user/permissions and the contract test against Pricing.
4. `promotion-chart-and-compose`: chart, compose service, database init.
5. `promotion-api-auth`: scopes on the API.
6. `cart-order-price-alteration`: section 7.
7. `promotion-tmf-hub`: TMF671 listener registration and notifications (optional slice).
8. `promotion-fix-tmf-number-in-analysis`: correct TMF677 to TMF671 in the shared docs.
