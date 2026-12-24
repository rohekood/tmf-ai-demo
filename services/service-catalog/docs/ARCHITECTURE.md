# Architecture: Service Catalog Management Service

## Overview
Service Catalog Management (TMF633) defines the **services a product is delivered by**: the
Customer Facing Service (CFS) the customer buys and the Resource Facing Services (RFS) that realise
it. It is the Service Domain "Service Catalog" component of the order-to-cash scope
(`docs/ANALYSIS.md` s.2.4 and s.2.6, `docs/ANALYSIS_BROADBAND.md` s.3.2; owner answer D to Q1 on
`gap-025-order-to-cash-scope`). This is the **first slice**: the specifications can be created, read,
patched, listed and deleted over REST, and the broadband specifications are seeded. Nothing calls it
yet: order decomposition (`gap-025-order-decomposition`) is the first consumer, and it maps a product
offering to the CFS/RFS it needs.

It is the first service in the repository whose northbound interface is a **REST API** rather than
RabbitMQ commands (owner answer D: the order-to-cash services expose TMF Open APIs). Inter-service
traffic stays asynchronous (`docs/architecture/GENERAL_STANDARDS.md` s.3); the events that make the
catalog consumable without calling it are a follow-up (`gap-025-service-catalog-events`, section 6).

## 1. Model (`internal/core/domain`)
A `ServiceSpecification` has an id, `name`, `description`, `version`, a type, a `lifecycleStatus`,
`isBundle`, `validFor`, a list of **characteristics** (`serviceSpecCharacteristic`: the parameters a
service instance carries, for `CFS_HSI` the `ProfileID` and `VlanID`) and a list of **relationships**
(`serviceSpecRelationship`) to other specifications.

* **Type** (`@type`, required, fixed after creation): `CustomerFacingServiceSpecification` (CFS) or
  `ResourceFacingServiceSpecification` (RFS). The TMF633 spec has no CFS/RFS flag on the base
  resource; its two subclasses are what the type names.
* **lifecycleStatus**: `In study`, `In design` (the default), `In test`, `Active`, `Rejected`,
  `Launched`, `Retired`, `Obsolete`. `version` defaults to `1.0`; `(name, version)` is unique.
* **Relationships**: `{id, name, relationshipType, role}` where `id` is the related specification.
  `relationshipType` is `dependency`, `exclusivity`, `migration` or `substitution`. A **CFS depends
  on the RFSs that realise it** (`CFS_HSI` -> `RFS_GPON`, type `dependency`). Rules, all checked in
  one transaction with the write (`internal/usecase`):
  * the related specification must exist (a missing one is a 400 naming the list index);
  * a specification cannot relate to itself, nor twice with the same type;
  * an RFS cannot relate to a CFS (the decomposition runs from customer-facing down to resources);
  * `dependency` relationships cannot form a cycle (a patch that would close one is a 400).
    `exclusivity` is symmetric by nature and is not checked;
  * a specification other ones still relate to cannot be deleted (409): the database enforces it with
    a foreign key too, so two concurrent writes cannot leave a dangling relationship.
* The id is **server-assigned** (a random UUID; TMF treats it as read-only), so a client-supplied `id`
  is ignored. The seeded specifications have the fixed ids `CFS_HSI` and `RFS_GPON`.

## 2. REST API (`internal/adapter/handler`)
Base path `/tmf-api/serviceCatalogManagement/v4` (the TMF633 v4 path), resource `serviceSpecification`:

| Method and path | Result |
|-----------------|--------|
| `GET /serviceSpecification` | 200, JSON array. Filters `name`, `version`, `lifecycleStatus`, `@type` (exact match); `offset` (default 0) and `limit` (default 100, 1 to 500). `X-Total-Count` is the number of matches, `X-Result-Count` the size of the page. Ordered by name, version. |
| `POST /serviceSpecification` | 201 with the resource and a `Location` header. 400 invalid, 409 duplicate `(name, version)`. |
| `GET /serviceSpecification/{id}` | 200 or 404. |
| `PATCH /serviceSpecification/{id}` | 200 with the updated resource. A JSON merge patch: a field that is present replaces the value, an absent one is left; the two lists replace the whole list. `@type` may be restated but not changed. |
| `DELETE /serviceSpecification/{id}` | 204, 404, or 409 while another specification relates to it. |

* Errors use the TMF error body `{"code", "reason", "message", "status"}`. `code` is `badRequest`
  (not JSON), `invalidBody` (a rule above), `notFound`, `conflict`, `payloadTooLarge` (body over 1 MiB)
  or `internalError` (the cause is logged, never sent). A 405 from the router is the router's plain
  text.
* Unknown JSON fields and the read-only `id`, `href` and `lastUpdate` are ignored on input.
* `href` is **relative** (`/tmf-api/.../serviceSpecification/{id}`): the service does not know the
  public host it is reached under (a BFF or gateway may sit in front), and a relative href resolves
  against whatever host the client used.
* Not supported in this slice: the TMF `fields` projection, `PUT`, the `/hub` event subscription
  (see section 6) and the other TMF633 resources (`serviceCategory`, `serviceCandidate`,
  `serviceCatalog`, `importJob`, `exportJob`).
* **No authentication in the service**: like every service behind the BFF it trusts its caller, so
  the chart keeps the Service `ClusterIP` and the network policy lists the allowed callers. The
  acting user is the `X-User-ID` header and the trace is `X-Correlation-ID` (generated when absent,
  always echoed), as everywhere (`docs/architecture/GENERAL_STANDARDS.md` s.4).

## 3. Persistence (`internal/adapter/repository`)
PostgreSQL through GORM; the schema is owned by SQL migrations, embedded in the binary
(`migrations/`, applied by `repository.Migrate` on startup, no `AutoMigrate`):

* `000001_init_schema`: `service_specifications` (characteristics in a `jsonb` column: they are only
  ever read and written with their specification) and `service_specification_relationships`
  (`source_id` cascades on delete, `target_id` does not; unique `(source_id, target_id,
  relationship_type)`, a `position` column keeps the order the client sent).
* `000002_seed_broadband_specs`: `RFS_GPON` (`OltID`, `SlotPort`), `CFS_HSI` (`ProfileID`, `VlanID`)
  and the `CFS_HSI` -> `RFS_GPON` dependency, from `docs/ANALYSIS_BROADBAND.md` s.3.2. Idempotent
  (`ON CONFLICT DO NOTHING`), so a restart never duplicates or resets them; a deleted seed is not
  restored. It runs before the audit triggers exist, so the seed is not in the audit log.
* `000003_audit`: the `audit.logged_actions` table and trigger on both tables
  (`docs/architecture/POSTGRES_STANDARDS.md` s.5).

The domain model carries no `gorm` tags; the repository maps it to DAOs. Writes run inside
`TransactionManager.Run`, which sets the transaction-local `app.current_user` first (the `X-User-ID`
header, else `system.service-catalog`) so each audit row names the acting user; the repository takes
its write handle from `WriteTx`, which refuses a context without a transaction
(`write guard`: a runtime test per write method and a source scan, as in the other services). The
connection pool is bounded from the `DB_*` variables (`pkg/dbpool`).

## 4. Operations
* Config (environment only): `DB_URL` (required), `HTTP_PORT` (default 8080; the API and the probes
  share it), `DB_MAX_OPEN_CONNS`, `DB_MAX_IDLE_CONNS`, `DB_CONN_MAX_LIFETIME`, `DB_CONN_MAX_IDLE_TIME`.
  There is no broker connection.
* Probes: `/healthz` (liveness, no dependency), `/readyz` and `/health` (database ping).
* Logging: structured JSON (`log/slog`), one line per request (method, path, status, duration,
  correlation id, user), none for the probes.
* Local: `docker compose up -d --build service-catalog postgres`; the API is on
  `http://localhost:${SERVICE_CATALOG_PORT:-8083}/tmf-api/serviceCatalogManagement/v4/serviceSpecification`.
  `scripts/db-init.sql` creates `tmf_service_catalog_db` on a fresh Postgres volume only.
* Chart: `releases/charts/service-catalog` (a `Service` plus the deployment, HPA, PDB and network
  policy that are off by default), disabled by default in the `tmf-platform` umbrella. Cluster
  deployment items (the database, the `SERVICE_CATALOG_DB_URL` secret key, the image) belong to
  tmf-gitops (`raise-gitops-service-catalog-deployment-items`).

## 5. Decisions of the first slice
* **REST over its own port, not a RabbitMQ RPC behind the BFF.** The owner's answer D makes the
  order-to-cash services real TMF Open API services; a REST API can be exercised with curl and is
  what an outside system would call.
* **Not exposed through the BFF or the demo UI.** No page or checkout step needs the service catalog
  yet; it exists for order decomposition, a backend consumer. The UI would only gain an admin page
  for a few seeded rows, and `services/demo-ui` is under other tasks. Exposing it is a decision for
  the task that needs it (a later admin or operator view).
* **PostgreSQL columns for the scalar fields and relationships, `jsonb` for characteristics.** A
  characteristic is never queried on its own and has no identity; a table would add a join per read.
  Relationships are rows because the database must enforce that the target exists and block deleting
  a target.
* **Dependency cycles are rejected, other relationship types are not.** A cycle in `dependency` would
  make decomposition loop forever; `exclusivity` and `substitution` are legitimately mutual.
* **One advisory lock serialises the writes that read the graph.** A create with relationships and
  every patch start with `pg_advisory_xact_lock` on a fixed key (`SpecificationRepo.LockWrites`),
  released at commit or rollback. Without it two concurrent patches that each add half of a cycle
  both read the old graph and both pass the check, and two patches of one row lose an update (a
  patch replaces the whole row it read). One lock for the catalog, not per graph: it is a small,
  rarely written table. Reads and deletes do not take it (the foreign key guards a delete).
* **PATCH media types.** `Content-Type` must be `application/merge-patch+json` or `application/json`
  (parameters such as `charset` are ignored); anything else, or none, is a 415 with the TMF error body.

## 6. Not in this slice
* **Events** (`evt.service.specification.created|updated|deleted` through the transactional outbox,
  `docs/architecture/POSTGRES_STANDARDS.md` s.3, and the `/hub` subscription): the first consumer
  (order decomposition) can read over REST, and publishing needs the relay, the exchange and queue
  bindings and the tmf-gitops topology. Tracked as `gap-025-service-catalog-events`; until it lands
  the standard's "every state change has an outbox event" is deliberately not met (the exception is
  recorded in `docs/architecture/POSTGRES_STANDARDS.md` s.3).
* The Resource catalog (TMF634) is part of `gap-025-resource-allocation`; the `serviceCategory`,
  `serviceCandidate` and `serviceCatalog` resources are added when a consumer needs them.
* Specification versioning workflow (cloning a version, retiring the previous one on launch) and
  per-characteristic value specifications (`serviceSpecCharacteristicValue`).
