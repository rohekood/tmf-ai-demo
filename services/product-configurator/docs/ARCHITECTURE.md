# Architecture: Product Configurator and Policy Management

## Overview
The Product Configurator answers one question about a basket: **is this combination of product
offerings allowed** (TMF C027, `docs/ANALYSIS.md` s.2.1 and s.2.6; owner answer D to Q1 on
`gap-025-order-to-cash-scope`). The rules it applies live in a small **policy repository**, a
TMF644-style Policy Management subset the same service serves. This is the **first slice**.
Promotion rules stay with the Pricing campaigns (`gap-023-pricing-service`).

* **PostgreSQL** (`tmf_configurator_db`, `DB_URL`): the `policies` table, migrations at start
  (`internal/infrastructure/postgres/migrations`, golang-migrate), audit trigger on it.
* **Catalog reads over RabbitMQ request-reply**: `query.catalog.offering.list` and
  `query.catalog.category.list` on `catalog_events`, the queries the catalog already answers. The
  service declares **no queue and no binding of its own** (nothing in
  `scripts/rabbitmq/definitions.json`) and **publishes no event**.
* One HTTP port (`HTTP_PORT`, default 8080) serves both REST APIs and the probes.
* The check is **stateless**: nothing about a check is stored, no id or href is issued.

## 1. Rules and policies (`internal/core/domain`)
A policy is `{id, name, description, lifecycleStatus (Active | Inactive), version, policyRule[]}`.
Only `Active` policies are evaluated. A rule is one of:

| `ruleType` | Violated when | Violation code |
|------------|---------------|----------------|
| `requires` | the configuration holds an offering matching `subject` but no **other** offering matching `target` | `DEPENDENCY_MISSING` |
| `excludes` | it holds an offering matching `subject` and a **different** one matching `target` | `INCOMPATIBLE_OFFERINGS` |
| `maxQuantity` | the quantities of the offerings matching `subject` add up to more than `max` | `QUANTITY_LIMIT_EXCEEDED` |

`subject` and `target` are selectors: `{"offering": "<id or exact name>"}` (the name is matched
case-insensitively, the id exactly) or `{"category": "<category name>"}` (case-insensitive). The demo
catalog generates its offering ids, so seeded rules name the offerings. `message` optionally
replaces the generated violation message. A policy holds 1 to 20 rules; every rule is validated
when the policy is written, so a stored policy is always evaluable. A `requires` or `excludes` rule
whose `subject` and `target` are the same offering (compared case-insensitively) is refused with a
400: a line is never compared with itself, so the `excludes` could never fire and the `requires`
would always fire. The same category on both sides is allowed (two offerings of one category).

Catalog reasons, reported before the rules: `OFFERING_UNKNOWN` (no such id in the catalog; the id
takes no part in the rules, it has no categories) and `OFFERING_UNAVAILABLE` (not `Active`, not
sellable, or outside `validFor`; it still takes part in the rules, so one problem is not
reported twice). Lines naming the same offering are merged (quantities add up) and reported once.

Order of the violations: catalog reasons in the order the offerings are first mentioned, then the
rule violations by policy (name, then id) and rule index. **Any violation means `invalid`.**

### Reference policies (`scripts/seed/product-configurator-policies.sql`, over `scripts/seed/seed-catalog.sh`)
| Policy id | Rule |
|-----------|------|
| `router-requires-access` | `Wifi 6 Router` requires an offering in category `Internet` (a missing dependency) |
| `single-access-line` | `Fiber Internet 1000` excludes `Fiber Internet 500 Installed` (an incompatibility) |
| `one-device-per-order` | at most 1 offering quantity in category `Devices` |

They are ordinary rows: edit, deactivate or delete them through the API. A catalog without those
names never matches them. **No migration inserts them any more**: a new database has no policy, and
an operator loads these with `scripts/seed/seed-reference-data.sh policies` (`CONFIGURATOR_PSQL` names
the psql command; see `scripts/seed/README.md`). The seed is idempotent (`ON CONFLICT (id) DO
NOTHING`: an edited policy is kept), audited, and a policy deleted through the API **comes back on the
next run**, so it is run once at install, never on a schedule. Compose runs it through the
`catalog-seed` service. Migration `000003_demo_policies` is a no-op (`SELECT 1`) kept only because
databases that applied it store version 3 and golang-migrate fails on a missing version; on those
databases the three rows stay (docs/architecture/MIGRATIONS.md s.2, removal of fixture rows from an
applied file). No operator step is needed on an existing database; an operator who does not want
the policies deletes them through the API.

## 2. REST APIs (`internal/adapter/handler`)
Errors are the TMF error body `{code, reason, message, status}`.

### Policy repository, `/tmf-api/policyManagement/v4/policy`
| Method and path | Result |
|-----------------|--------|
| `GET /policy?lifecycleStatus=&offset=&limit=` | 200 list ordered by name, id (`limit` 1 to 500, default 100; `X-Result-Count`) |
| `POST /policy` | 201 + `Location`; body `{name, description?, lifecycleStatus? (default Active), policyRule[]}`; id, version and `lastUpdate` are the service's |
| `GET /policy/{id}` | 200 or 404 |
| `PATCH /policy/{id}` | 200; merge patch of `name`, `description`, `lifecycleStatus`, `policyRule` (the whole list is replaced); the version is bumped; an empty patch is 400 |
| `DELETE /policy/{id}` | 204 or 404 |

POST and PATCH answers carry a `warning` list, described below; it never fails the write (see the
decisions below).

| Field | Meaning |
|-------|---------|
| `warning` (POST 201 and PATCH 200 only, absent when empty, never on a read) | One entry per rule reference (`policyRule[i].subject\|target`) that the catalog has no offering (id or name) or category for. When the check could not run, one entry says so: "the catalog is unavailable" (the catalog call failed) or "the catalog did not answer in time" (the check has its own deadline of 2 seconds for both catalog calls, `usecase.WarningDeadline`, so a hung catalog delays the answer by at most 2 seconds, not by two 5-second RPC timeouts). Either way nothing was checked and the row is stored. |

Errors: 400 for an invalid policy (the message names the field, e.g. `policyRule[0].max`), 404 for
an unknown id or an id that cannot be one (1 to 64 characters of `A-Za-z0-9_.:-`). Last write wins
(no `If-Match`).

### Configuration check, `POST /tmf-api/productConfigurationManagement/v4/checkProductConfiguration`
The shape follows TMF760 Product Configuration's `checkProductConfiguration`, reduced.
```
request   {"configurationItem": [{"productOffering": {"id": "<offering id>"}, "quantity": 1}]}
          quantity is optional (default 1, 1 to 1,000,000); 1 to 200 items
200       {"@type": "CheckProductConfiguration", "state": "valid" | "invalid",
           "violation": [{"@type": "ConfigurationViolation", "code": "...", "message": "...",
                          "policy": {"id", "href", "ruleIndex"},      // absent for a catalog reason
                          "productOffering": [{"id": "..."}]}]}
400       malformed body or item (blank id, quantity out of range, no items)
502       the catalog did not answer; never "valid" on a guess (detail logged, not returned)
```
**An invalid configuration is a 200 with `state: "invalid"`**: the verdict is the resource, and a
caller reads `state` and shows `violation[].message`. 4xx/5xx mean "no verdict".

## 3. Contract for the shopping cart ("cart can call the configurator")
The cart (or any client) calls `checkProductConfiguration` with the offerings of its lines
(`productOffering.id` is the catalog offering id the cart already holds, `quantity` its line
quantity) and:

* `state == "valid"`: proceed.
* `state == "invalid"`: refuse the add or the checkout and surface `violation[].code` (stable, to
  switch on) and `message` (for the user).
* any transport error, 5xx (502 included) or timeout: **fail closed** (the same rule the BFF applies
  to the credit check): do not treat it as valid.

Cluster-internal URL: `http://product-configurator:8080` (compose service `product-configurator`).

**Implemented by the shopping cart (`gap-025-cart-calls-configurator`)**, see
`services/shopping-cart/docs/ARCHITECTURE.md` "Configuration check": the cart checks **per add**
(its lines plus the new one, under the cart lock), only when `CART_CONFIGURATOR_URL` is set (compose
sets it; empty means no check), with a 3s timeout, failing closed. A refusal reaches the user as
`evt.cart.item.add_failed` (reason `CONFIGURATION_INVALID`, `message` = the `violation[].message`
texts); no verdict is `CONFIGURATOR_UNAVAILABLE`. A checkout-time check is not done: an invalid cart
cannot be built.

## 4. Logging, privacy and auth
The service logs counts, the verdict and dependency errors; no names, no contact data. Policy
content is not logged. **Auth (TODO):** the APIs are unauthenticated and cluster-internal like the
other order-to-cash services, and the compose port is bound to 127.0.0.1. A policy write changes
what customers can buy, so this matters more here than for a read API:
`gap-025-configurator-api-auth` (after `gap-010-backend-scope-enforcement`) requires a scope on the
policy writes and the check.

## 5. Layout and configuration
Hexagonal: `internal/core/domain` (pure rules), `internal/core/ports`, `internal/usecase`,
`internal/adapter/{handler,repository,rpc}`, `cmd/server` (wiring; seams for tests).

| Variable | Default | Meaning |
|----------|---------|---------|
| `DB_URL` | required | policy store; the `DB_*` pool variables apply (`docs/architecture/POSTGRES_STANDARDS.md` s.4) |
| `RABBITMQ_URL` | `amqp://guest:guest@localhost:5672/` | broker for the catalog queries |
| `HTTP_PORT` | `8080` | APIs and probes (`/healthz`, `/readyz`, `/health`); readiness is the database and the broker connection |

Compose: service `product-configurator`, host port `${PRODUCT_CONFIGURATOR_PORT:-8099}` (bound to
127.0.0.1). Graceful shutdown: SIGTERM cancels the run context, the HTTP server, the RPC client and
the database pool are closed.

## 6. Decisions
* **Catalog read per check, not cached.** One check reads the offering list and the category list
  (two RPCs, 5 s timeout each). Recommendation caches for 30 s because it serves a browsing UI; a
  check gates a purchase and must see a retired offering at once. Rejected: a cache with a TTL
  (stale verdict on a purchase gate), per-offering `query.catalog.offering.get` calls (N round trips,
  and categories still need the list).
* **Rules are data, evaluated per request.** Policies are read per check (`Active` only), so a
  PATCH takes effect on the next check, with no reload and no cache to invalidate.
* **Rules name offerings and categories, not ids**, because the catalog's ids are generated. A rule on
  an offering id works too. Rejected: rules keyed on ids only (the reference rules could not ship in a
  seed script that runs before the catalog exists).
* **Unknown rule references are warnings, not a 422.** The use case reads the catalog (`ports.Catalog`)
  after a create or patch and `domain.UnknownReferences` (pure) lists what matches nothing. Rejected:
  a 422, because the catalog gains offerings after policies are written (the policy seed can run
  before the catalog seed) and a policy write must not depend on a catalog round trip being up.
  The write is stored first; the catalog read after it only adds warnings, and it has its own
  2-second deadline (`usecase.WarningDeadline`): on expiry the answer is the "did not answer in time"
  warning. Rejected: waiting for the two RPC timeouts (up to 10 seconds) or a setting for the deadline
  (the repo's catalog timeout, `rpc.Timeout`, is a constant too).
* **A self-referencing offering rule is a 400, not a warning**: it is wrong whatever the catalog holds
  (see section 1), unlike a missing name which can become right.
* **Policies are seeded by an operator script, not by a migration** (task
  `real-seed-out-of-migrations`: migrations are schema only, catalog and policy data belong to the
  operator). Rejected: keeping the migration (a new production database would start with demo
  policies) and a new migration deleting the rows (it would delete an operator's own edited policy on
  every existing database). They are editable data.
* **No outbox event on policy changes.** Nothing consumes one; a consumer (a cart replica of the
  rules) would need the event and is not in this slice.
* **TMF644 subset**: no `validFor`, `policyRule` conditions/actions grammar, `policyType`,
  `relatedParty` or `If-Match` versioning; the rule vocabulary above is the extension.
* **Helm chart and cluster deployment are split**: the chart is `releases/charts/product-configurator`
  (`gap-025-configurator-chart`; umbrella `product-configurator.enabled` false by default). The
  cluster items live in tmf-gitops (on hold, tracked by `raise-gitops-product-configurator-chart-items`):
  RabbitMQ user permission to publish to `catalog_events` and use direct reply-to, a
  `tmf_configurator_db` database and credentials.
