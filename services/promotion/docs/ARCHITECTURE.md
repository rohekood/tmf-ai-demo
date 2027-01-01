# Architecture: Promotion Service

## Overview
The promotion service owns **promotions** (TMF671 Promotion Management, `/tmf-api/promotionManagement/v4/promotion`)
in its own database `tmf_promotion_db`. Design and decisions: `docs/design/05_promotion_campaign_flow.md`
(sections 2 to 4 are what this service implements today); event contract: `docs/interfaces/promotion.json`.

This is the **scaffold slice** (`promotion-service-scaffold`): the REST CRUD, the validation of the
owner-agreed subset, the migrations and the bearer-token authentication. Not built yet, each on the board:

| Not yet | Task |
|---|---|
| Publishing `evt.campaign.created\|updated\|deleted` (the outbox writer and relay; the `outbox_events` table already exists, nothing writes to it) and the strictly increasing per-promotion timestamps | `promotion-campaign-event-producer` |
| Broker user and permissions, contract test against Pricing | `promotion-rabbitmq-wiring` |
| Helm chart, compose service, database init | `promotion-chart-and-compose` |
| `/hub` listener registration and notifications | `promotion-tmf-hub` |

The binary therefore does not talk to RabbitMQ, and its readiness checks the database only.

Campaigns are catalogue data with **no customer: no personal data**, nothing to erase
(`docs/architecture/PERSONAL_DATA.md` is only referenced). No column of any table holds a customer,
party or contact; the audit log and the outbox hold promotion data only.

## 1. Layout
`cmd/server` wires the service; `internal/core/domain` (model and the rules of the subset),
`internal/core/ports`, `internal/usecase`, `internal/adapter/handler` (REST), `internal/adapter/repository`
(GORM, migrations embedded in the binary), `internal/adapter/health` (`/healthz`, `/readyz`, `/health`),
`internal/adapter/httpserver`.

## 2. Model and the supported subset
`Promotion {id, name, description, promotionType, lifecycleStatus, validFor, lastUpdate, pattern[]}`;
`PromotionPattern {name, description, priority, criteriaGroup, action[]}`;
`PromotionAction {actionType, actionValue, actionEntityRef}`. Every rule is `domain.Promotion.Validate`
(one test each in `internal/core/domain/promotion_test.go`) and answers `422` with the TMF `Error` body:

| Rule | Error |
|---|---|
| `name` 1..200 characters (counted as characters) | 422 |
| `promotionType` is `Discount` (default); Award and Reduction | 422 |
| `lifecycleStatus` one of draft, test, waitForApproval, release, suspend, retirement (default draft) | 422 |
| `validFor` end after start (start inclusive, end exclusive, either open) | 422 |
| exactly one pattern; a pattern `validFor` is refused; `priority` accepted and ignored | 422 |
| any `PromotionCriteria` in `criteriaGroup` is refused (the response always has `criteriaGroup: []`) | 422 |
| at least one action; `actionType` is `percentage`; `actionValue` a decimal string in (0, 100] | 422 |
| all actions carry the same `actionValue` (compared as numbers: `15` equals `15.0`) | 422 |
| `actionEntityRef.id` is a uuid and `@referredType` is `ProductOffering` (or absent); an offering named by two actions is refused | 422 |
| a scoped action (with `actionEntityRef`) next to a global one (without) | 422 |
| `retirement` is terminal: a PATCH that moves a retired promotion to another status | 422 |

Malformed JSON, a bad date, a number where TMF has a string, a bad `offset`/`limit` or an unknown
`lifecycleStatus` filter are `400`; an unsupported PATCH media type is `415`; a body over 1 MiB `413`.
The database repeats the checks that do not need a join (status and type lists, action type, validFor
order) as constraints, so a defect in a use case cannot store what the domain refuses.

**Ids and timestamps.** The id is server-assigned (a random UUID; a client `id` is ignored). `lastUpdate`
is stamped in the use case in UTC at microsecond precision, the precision Postgres keeps, so the value a
client reads is the stored one. Making it strictly greater than the previous one for the promotion
(design section 5) is the producer task's.

## 3. REST API
| Method and path | Scope | Behaviour |
|---|---|---|
| `GET /promotion` | `promotion:read` | list, newest first; `lifecycleStatus`, `offset`, `limit` (default 100, max 500); `X-Total-Count`, `X-Result-Count` |
| `GET /promotion/{id}` | `promotion:read` | retrieve, 404 for an unknown id |
| `POST /promotion` | `promotion:write` | create, `201` with `id`, `href`, `lastUpdate` and `Location` |
| `PATCH /promotion/{id}` | `promotion:write` | JSON merge patch (`application/merge-patch+json` or `application/json`): an absent field is left alone, `validFor: null` opens both ends, `pattern` replaces the list |
| `DELETE /promotion/{id}` | `promotion:write` | `204`, 404 for an unknown id |

`POST /hub` and `DELETE /hub/{id}` are not built (`promotion-tmf-hub`). Unknown paths are a JSON 404.

## 4. Authentication
`pkg/apiauth` bearer tokens (`AUTH_ISSUER_URL` and `AUTH_AUDIENCE`), **opt-in, never open** like Pricing's
usage endpoint: with neither set the service starts and every path but the three probes answers **503**
(a token or not), with a warning in the log; with only one set it does not start. It can never serve its
API unauthenticated. With both set, every path but the three probes needs a valid token
(401, also for an unknown path); a token without the operation's scope is 403 before the body or the id
is read. The scopes are an operator's or a calling service's (no customer variant: there is no customer).
The **audit user** of a write is the authenticated token subject, never a request header.

## 5. Persistence
Database `tmf_promotion_db`, golang-migrate, no AutoMigrate, migrations in
`internal/adapter/repository/migrations` (embedded), each with a down file (`docs/architecture/MIGRATIONS.md`):

| Version | Content |
|---|---|
| `000001_init_schema` | `promotions`, `promotion_patterns` (one row per promotion today, keyed `(promotion_id, position)` so TMF671's list shape is kept), `promotion_actions` (`offering_id` NULL: every offering) |
| `000002_audit` | `audit.logged_actions`, the pinned `audit.if_modified_func()` and an `audit_trigger` on the three tables |
| `000003_outbox_events` | `outbox_events` (id, routing_key, payload, headers, status PENDING/PUBLISHED/FAILED/DEAD, attempts, next_attempt_at) with the partial indexes of the relay and the pruner. Not audited (transient bookkeeping), like service-catalog's |

Writes run in `TransactionManager.Run`, which sets the audit user (`app.current_user`, the token subject,
else `system.promotion`) on the transaction; every repository write takes `WriteTx`, so a write outside
a transaction fails with `ErrNoTransaction` instead of being audited as the database login (a runtime
test and a source scan pin it). A PATCH reads the row with `SELECT ... FOR UPDATE`, so two patches
serialise and neither is lost.

## 6. Configuration
`DB_URL` (required), `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (both or neither; neither: the API answers 503), `HTTP_PORT` (default 8080), the `DB_*`
pool settings of `pkg/dbpool`. Image: built by `.github/workflows/promotion-ci.yml` and pushed to
`ghcr.io/<owner>/promotion` by the shared service template, like every service.
