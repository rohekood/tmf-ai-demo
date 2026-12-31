# Architecture: Service Catalog Management Service

## Overview
Service Catalog Management (TMF633) defines the **services a product is delivered by**: the
Customer Facing Service (CFS) the customer buys and the Resource Facing Services (RFS) that realise
it. It is the Service Domain "Service Catalog" component of the order-to-cash scope
(`docs/ANALYSIS.md` s.2.4 and s.2.6, `docs/ANALYSIS_BROADBAND.md` s.3.2; owner answer D to Q1 on
`gap-025-order-to-cash-scope`). This is the **first two slices** (REST and the events, plus the product offering link of section 1): the
specifications can be created, read, patched, listed and deleted over REST, and the broadband
specifications are loaded by the operator seed (`scripts/seed/seed-reference-data.sh service-specs`). Nothing calls it yet: order decomposition (`gap-025-order-decomposition`)
is the first consumer, and it maps a product offering to the CFS/RFS it needs. Every change of a
specification is also published as an event through the transactional outbox (section 6).

It is the first service in the repository whose northbound interface is a **REST API** rather than
RabbitMQ commands (owner answer D: the order-to-cash services expose TMF Open APIs). Inter-service
traffic stays asynchronous (`docs/architecture/GENERAL_STANDARDS.md` s.3); the events that make the
catalog consumable without calling it are described in section 6.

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
* **Product offering link** (`productOffering`, `ProductOfferings` in the model): the ids of the TMF620
  product offerings the specification is the service of, shaped like a TMF620 `ProductOfferingRef`
  (`[{"id": "PO_FIBER_1G_BUNDLE"}]`). It is an extension of TMF633 (which has no offering
  reference) and the **home of the offering to service link** order decomposition reads: an order
  for a linked offering is decomposed into this specification and, for a CFS, the RFSs it depends on
  (`docs/ANALYSIS_BROADBAND.md` s.5.2). The link may sit on a CFS or an RFS: an RFS linked straight to
  an offering is a service with nothing under it (how a Device offering reaches `RFS_CPE`: migration
  000006 links `PO_WIFI6_ROUTER` to it). An offering is linked to **one specification at most**:
  linking it to a second is a 409 (the primary key of the link table enforces it, so two concurrent
  writes cannot both win), a blank or repeated id in one list is a 400. Absent from a PATCH the
  list is left alone, present it replaces the whole list; deleting a specification drops its links.
* The id is **server-assigned** (a random UUID; TMF treats it as read-only), so a client-supplied `id`
  is ignored. The reference specifications the operator seed loads have the fixed ids `CFS_HSI`, `RFS_GPON` and `RFS_CPE` (the seed writes them with SQL: the API cannot choose an id).
* **Path ids are opaque text, not UUIDs** (the `id` column is `text`: the seeded slugs above are not
  UUIDs, and the seed script and order-decomposition address them by slug). The platform's
  canonical-UUID path rule (appointment, agreement) therefore does not apply: the handler passes the
  id to the use case verbatim and any id that names nothing, whatever its spelling, is 404.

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
* Not supported: the TMF `fields` projection, `PUT`, the `/hub` event subscription (a deliberate
  decision, see section 6) and the other TMF633 resources (`serviceCategory`, `serviceCandidate`,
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
* `000002_seed_broadband_specs`: **a no-op** (`SELECT 1`) since task `real-seed-out-of-migrations`.
  It used to insert `RFS_GPON`, `CFS_HSI` and the `CFS_HSI` -> `RFS_GPON` dependency. The file stays
  because databases that applied it store version 2 and golang-migrate fails on a missing version;
  the rows it inserted stay on those databases. See "Seed data is not a migration" below.
* `000003_audit`: the `audit.logged_actions` table and trigger on both tables
  (`docs/architecture/POSTGRES_STANDARDS.md` s.5).
* `000004_outbox_events`: the transactional outbox (section 6). It has no audit trigger, on purpose.
* `000005_product_offering_links`: `service_specification_offerings` (`offering_id` primary key,
  `spec_id` cascading on delete, `position`) and its audit trigger. It used to seed `PO_FIBER_1G_BUNDLE`
  and `PO_FIBER_SERVICE` linked to `CFS_HSI` and add `QoS` and `SiteID` to the characteristics of
  `CFS_HSI`; both statements were removed (the rows stay on databases that ran them). Its down drops
  the table it created and so every link in it (a down of a creating migration reverts the feature),
  and no longer edits `CFS_HSI`.
* `000006_seed_rfs_cpe`: **a no-op**, as 000002 (it used to insert `RFS_CPE` and link `PO_WIFI6_ROUTER`
  to it); its down is a no-op too, so no down deletes a specification or link an operator owns.
  A down emits no outbox event, as no migration does.

The domain model carries no `gorm` tags; the repository maps it to DAOs. Writes run inside
`TransactionManager.Run`, which sets the transaction-local `app.current_user` first (the `X-User-ID`
header, else `system.service-catalog`) so each audit row names the acting user; the repository takes
its write handle from `WriteTx`, which refuses a context without a transaction
(`write guard`: a runtime test per write method and a source scan, as in the other services). The
connection pool is bounded from the `DB_*` variables (`pkg/dbpool`).

### Seed data is not a migration

Migrations are schema only: a new database migrates to an **empty** catalog. The broadband
specifications (`CFS_HSI`, `RFS_GPON`, `RFS_CPE` and the `CFS_HSI` -> `RFS_GPON` dependency, with the
four `CFS_HSI` characteristics) are loaded by `scripts/seed/service-specs.sql`, run with
`scripts/seed/seed-reference-data.sh service-specs` (`SERVICE_CATALOG_PSQL` names the psql command;
see `scripts/seed/README.md`). The script is idempotent (`ON CONFLICT DO NOTHING`, one transaction),
audited (the audit trigger is on), and safe to run on a database that already has the rows. The
offering links (`PO_*` to a specification) are made with the real offering ids by
`scripts/seed/seed-catalog.sh` through `PATCH /serviceSpecification/<id>`.

* **Why the files `000002` and `000006` still exist.** golang-migrate stores one number, the last
  applied version, and does not read the files below it, but it fails on a stored version with no file
  (`no migration found for version N`): deleting or renumbering an applied file would stop every
  existing database. They are no-ops now (`SELECT 1`); `000005` lost its two seed statements. This is
  the exception of `docs/architecture/MIGRATIONS.md` s.2 (removing fixture rows, no DDL change; the
  schema is identical before and after), and the PR says that applied files were edited in place.
  Rejected: a new migration that deletes the seeded rows (it would delete operator data on every
  existing database: the rows are indistinguishable from an operator's own) and leaving the seed in
  place (every new production database would start with demo specifications).
* **Operator step on an existing database: none required.** The rows the old migrations inserted
  stay (specifications `CFS_HSI`, `RFS_GPON`, `RFS_CPE`, the relationship, and the links
  `PO_FIBER_1G_BUNDLE`, `PO_FIBER_SERVICE`, `PO_WIFI6_ROUTER`). They are ordinary catalog data now.
  The two `PO_FIBER_*` links and `PO_WIFI6_ROUTER` name offerings that do not exist in a catalog built
  by `seed-catalog.sh` (its ids are generated); an operator who does not want them deletes them through
  the API (`PATCH` with the `productOffering` list). Running the seed on such a database changes
  nothing it has.
* **The downs of 000002, 000005 and 000006 no longer delete operator data.** 000002 and 000006 are
  no-ops; 000005 drops the links table it created.

## 4. Operations
* Config (environment only): `DB_URL` (required), `HTTP_PORT` (default 8080; the API and the probes
  share it), `SERVICE_CATALOG_OUTBOX_RETENTION` (Go duration, default `168h`, must be positive: how long a
  PUBLISHED outbox row is kept, s.6), `DB_MAX_OPEN_CONNS`, `DB_MAX_IDLE_CONNS`, `DB_CONN_MAX_LIFETIME`,
  `DB_CONN_MAX_IDLE_TIME`, and `RABBITMQ_URL` (required, no default: the relay publishes to it; the
  process exits at startup when the broker cannot be dialled, and restarts).
* Probes: `/healthz` (liveness, no dependency), `/readyz` and `/health` (database ping). Readiness
  deliberately ignores the broker: during a broker outage the API keeps serving and the events wait
  in `outbox_events`, so taking the pods out of rotation would only turn a delay into an outage.
* Logging: structured JSON (`log/slog`), one line per request (method, path, status, duration,
  correlation id, user), none for the probes.
* Local: `docker compose up -d --build service-catalog postgres rabbitmq`; the API is on
  `http://localhost:${SERVICE_CATALOG_PORT:-8083}/tmf-api/serviceCatalogManagement/v4/serviceSpecification`.
  `scripts/db-init.sql` creates `tmf_service_catalog_db` on a fresh Postgres volume only.
* Chart: `releases/charts/service-catalog` (a `Service` plus the deployment, HPA, PDB and network
  policy that are off by default), disabled by default in the `tmf-platform` umbrella. Cluster
  deployment items (the database, the `SERVICE_CATALOG_DB_URL` secret key, the image, and for the
  events the `RABBITMQ_URL` secret the chart reads and the `ex.domain.service` exchange) belong to
  tmf-gitops (`raise-gitops-service-catalog-deployment-items`).

## 5. Decisions of the first slice (REST)
* **REST over its own port, not a RabbitMQ RPC behind the BFF.** The owner's answer D makes the
  order-to-cash services real TMF Open API services; a REST API can be exercised with curl and is
  what an outside system would call.
* **Not exposed through the BFF or the demo UI.** No page or checkout step needs the service catalog
  yet; it exists for order decomposition, a backend consumer. The UI would only gain an admin page
  for a few seeded rows, and `services/self-service` is under other tasks. Exposing it is a decision for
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

## 6. Events (transactional outbox)
Every create, patch and delete of a ServiceSpecification publishes one event, so a service that
caches the catalog (order decomposition, later) needs no call back. This is the outbox of
`docs/architecture/POSTGRES_STANDARDS.md` s.3, built like product-catalog-management's:

* **Writer** (`adapter/publisher.OutboxPublisher`, behind `ports.EventPublisher`): the use case
  calls it inside `TransactionManager.Run`, after the repository write, and it inserts an
  `outbox_events` row through `WriteTx`. The state change and the event therefore commit or roll
  back together (tests: `adapter/publisher`, over a real PostgreSQL: one row per create, patch and
  delete, none for a failed write, and a failure on either side rolls back the other). A delete that
  fails (not found, still referenced) writes no event.
* **Events** on the topic exchange `ex.domain.service`: `evt.service.specification.created` and
  `.updated` carry `{"serviceSpecification": {...}}`, the specification in its TMF633 representation
  (the REST body, without `href`s: the service does not know the host a consumer reaches it under),
  and `.deleted` carries `{"id", "deletedAt"}` (the service's own time of the delete, so a consumer
  can order it against the `lastUpdate` of earlier updates). Consumers must be idempotent (delivery
  is at-least-once) and can order by `lastUpdate`.
* **Headers**: the row stores the acting user and the correlation id only (`X-User-ID`,
  `X-Correlation-ID`, from the request context the HTTP middleware fills); the relay re-attaches
  them to the message. The caller's credentials are never stored (GAP-012).
* **Relay** (`adapter/worker.OutboxWorker`, one per process, started by `run`): every second it
  claims up to 10 due rows (`PENDING`, or `FAILED` whose `next_attempt_at` has passed) with `FOR
  UPDATE SKIP LOCKED` in one transaction, so replicas take disjoint rows, publishes them oldest
  first and saves each outcome in that transaction. A failed publish becomes `FAILED` with
  exponential backoff (5 s doubling to 5 min); after 8 failures the row is `DEAD` (terminal, not
  polled) and the relay logs `outbox has DEAD events` with `dead_count` every minute. A shutdown
  never counts as a failed attempt, and a final save after a successful publish is detached from the
  cancelled context so it is not published twice on restart. To replay a DEAD row, set its `status`
  back to `PENDING` and `attempts` to 0.
* **Retention**: Published rows are pruned: the relay never deletes what it published, so the shared `tmf/pkg/outbox.Pruner` (started by `run`, once an hour) deletes the `PUBLISHED` rows created more than `SERVICE_CATALOG_OUTBOX_RETENTION` ago (a Go duration parsed by `pkg/envconfig`, default `168h` (7 days), must be positive; an invalid value stops the service at start). `OutboxWorker.PruneOutbox` does the delete. Rows that are not `PUBLISHED` are never deleted, however old (`PENDING`, `FAILED`, `DEAD`). The age is the row's `created_at` (there is no published-at column; a row is relayed within a second of creation, so the difference is negligible). A failed pass is logged and retried on the next tick; shutdown waits for the pruner. The delete is served by the partial index `idx_outbox_published` on `created_at` `WHERE status = 'PUBLISHED'` (migration 7), so a pass reads only the rows it deletes and the index costs nothing for the unpublished ones.
* **Topology**: the exchange is declared in `scripts/rabbitmq/definitions.json` (pinned by
  `cmd/server/topology_test.go`). One consumer binds a queue to it: order decomposition's
  `q.order.decomposition.catalog` (the three `evt.service.specification.*` keys), which keeps the
  replica its decomposition rules are read from. The relay publishes non-mandatory, so an event
  published while no queue is bound is dropped and its row goes `PUBLISHED`: a consumer that starts
  after events were published reads the initial state over REST (order decomposition does, once, at
  startup). The service itself consumes nothing, so it has no entry in the consumer seam guard
  (`pkg/rabbitmq/topologytest`). The event payload carries `productOffering` like the REST body.

### Decisions
* **No TMF633 `/hub` subscription; delivery is left to the broker.** `/hub` is HTTP callback
  registration: the service would store listeners and POST every event to each, which needs
  persistent subscriptions, retries, back-off and dead listeners per subscriber, and an outbound
  HTTP client: a second delivery mechanism next to the outbox relay. Inter-service traffic in this
  system is asynchronous over RabbitMQ (`docs/architecture/GENERAL_STANDARDS.md` s.3) and a
  subscriber binds its own queue to `ex.domain.service`, which gives it durable, retried delivery
  without the service knowing it. Rejected: a `/hub` endpoint that only stores listeners (it would
  accept subscriptions nothing delivers to). An outside system that must be called back over HTTP is
  a later task with its own consumer (a small bridge from the broker to webhooks), not part of this
  service.
* **`outbox_events` is not audited.** Same exception POSTGRES_STANDARDS.md s.5 allows ("except
  `outbox_events` usually") and the other services take: the rows are transient (the relay rewrites
  each at least once, so an audit row per status change would roughly double the audit volume with
  noise) and the state change an event reports is already audited, with its acting user, on
  `service_specifications` and its relationships. Rejected: auditing it for completeness, because
  the audit log would then record the relay's bookkeeping instead of anything a person did.
* **The event payload is its own struct in the publisher adapter**, not the REST DTO of the handler:
  an adapter must not import another, and the event is a published contract that should not change
  because the REST body does. The two are the same fields today.
* **The offering to service link lives here, as `productOffering` on the specification, not in
  the product catalog (task `gap-025-order-decomposition-catalog-rules`).** The alternatives were a
  TMF620 reference to the CFS on the offering or a characteristic of the product specification, both in
  `product-catalog-management`, which would make the commercial catalog name internal service
  specifications and make a decomposition rule a two-service change; and a table inside order
  decomposition, which would keep the rules in the consumer. Here the owner of the service
  specifications also owns which offerings they serve, a rule is one write (and one event), and the
  link is validated against the specifications it names. Cost: an offering id is a plain string the
  service cannot check against the product catalog (no service reads it synchronously), so a link to
  an offering that does not exist just never matches.
* **One specification per offering (decision, `gap-025-order-decomposition-catalog-rules-followups`).**
  `service_specification_offerings.offering_id` is the primary key and a second link is a 409. That
  is acceptable for TMF633, where a product offering maps to one CFS (the CFS names the RFSs under it
  by `dependency`), and it keeps the decomposition rule unambiguous. The cost: an offering delivered
  by two CFSs cannot be expressed. Revisit if a bundle offering needs more than one CFS (then the key
  becomes `(offering_id, specification_id)` and `RuleFor` in order decomposition returns several
  rules); until then a bundle is modelled as one CFS that depends on several RFSs.
* **`productOffering` steers order decomposition while the write API is unauthenticated.** A POST or
  PATCH of `productOffering` now decides which services an order is decomposed into, so the link is a
  more sensitive write than the others. The write API is still unauthenticated (like every
  backend, until `gap-010-backend-scope-enforcement`, which names customer-management,
  party-management and the command/query consumers, not this REST API; the follow-up
  `service-catalog-write-api-authentication` covers it) and is reachable only inside the cluster
  (network policy trust, `127.0.0.1` in compose). That is the same trust as before: whoever could
  write a specification could already change what the catalog says, so there is **no new hole**, only
  a higher value of one that exists. Order decomposition follows the change by event and by its
  periodic REST resync (`ORDER_DECOMPOSITION_CATALOG_RESYNC_INTERVAL`), so a bad link takes effect
  within seconds and is undone the same way.
* **The seeded specifications emit no events; a consumer that caches the catalog loads it over
  REST first.** `CFS_HSI`, `RFS_GPON` and `RFS_CPE` come from the operator seed, which writes rows directly and
  publishes nothing, so a consumer that only listens to `ex.domain.service` never learns them. Such
  a consumer must do an initial load over REST (`GET /serviceSpecification`) and then apply the
  events. Rejected: a one-off replay or seed-event path, because the same initial REST load is
  needed anyway for any event published before the consumer's queue existed (the broker drops
  events nobody is bound to), so a replay would add a second mechanism for no new capability.
* **The publisher is created at startup and the process exits if the broker is down.** The outbox
  makes a broker outage between requests harmless (rows wait), but the shared publisher can only be
  constructed against a reachable broker, as in every service; a restart is the retry.

## 7. Not in this slice
* The Resource catalog (TMF634) is part of `gap-025-resource-allocation`; the `serviceCategory`,
  `serviceCandidate` and `serviceCatalog` resources are added when a consumer needs them.
* Specification versioning workflow (cloning a version, retiring the previous one on launch) and
  per-characteristic value specifications (`serviceSpecCharacteristicValue`).
