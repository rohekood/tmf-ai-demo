# Architecture: Geographic Address Service

## Overview
The Geographic Address service answers two questions about a service location: **is this a valid
address** (TMF673 Geographic Address Management) and **can the service be delivered there**
(technical feasibility, TMF645 Service Qualification). It replaces `mock-gis` as the GIS provider
of the qualification flow (`docs/design/02_qualification_flow.md`, `docs/ANALYSIS.md` s.2.1 and
s.2.4; owner answer D to Q1 on `gap-025-order-to-cash-scope`). This is the **first slices**:
rule-based feasibility, a persistent address register, a street-level gazetteer, and stored
validations and checks.

* It owns **five tables**: the address register (section 1), every valid address it has seen, once,
  under a random id, the gazetteer (`gazetteer_ranges`, section 1), the zone and technology
  along each street, and the stored validations and checks (`address_validations`,
  `service_qualification_checks` and `_items`, section 1b). Validation is a set of rules and the footprint is configuration; the register
  is what makes an address id durable and shared by all replicas, and the gazetteer is what a
  feasibility answer reads. Postgres: database `tmf_geo_address_db`, migrations run at start.
* It speaks **REST** to TMF clients (section 2) and **RabbitMQ request-reply** to qualification
  (section 3), on one HTTP port (`HTTP_PORT`, default 8080) shared with the probes.

## 1. Model (`internal/core/domain`)
* **Address**: `street`, `number`, `city`, `zip`, `country` (the JSON qualification already sends).
  Fields are trimmed before use.
* **Validation**: `street` and `city` are required; `number`, `zip` and `country` are optional; a
  `zip` that is present must be 3 to 10 letters, digits, spaces or hyphens (starting and ending with
  a letter or digit); no field is longer than 200 characters. Every failure is reported, not just
  the first.
* **Footprint**: the network serves every city **except** the unserved ones
  (`GEO_UNSERVED_CITIES`, comma-separated, case-insensitive, default empty: no city is refused by
  name, the gazetteer decides; a former default `Nowhere`, the city `mock-gis` refuses, was removed
  by the owner decision of 2026-12-26). A served address gets the zone and technology of its
  gazetteer street (below).
* **Feasibility** of an address: invalid -> not feasible (`INVALID_ADDRESS`); valid but in an
  unserved city -> not feasible (`OUT_OF_FOOTPRINT`); otherwise feasible, with the zone and
  technology the gazetteer gives its street (below).
* **GIS port** (`ports.GIS`, contract `docs/interfaces/external/gis.md`): the GIS is an external
  system, and the use cases ask it only through this port: `Coverage` (is the address served, in
  which zone, with which technology, else why) and `StreetRanges` (the house-number ranges of a
  street, for a partial address). The invalid-address check stays in the service; the GIS is
  asked only about valid addresses. The footprint rules and the gazetteer below are the
  **stand-in adapter** (`internal/adapter/gis`), a test double for tests and staging, selected by
  `GEO_GIS_PROVIDER` (`standin`, the only value) and refused at start with `APP_ENV=production`
  unless `GEO_GIS_ALLOW_STANDIN=true` (section 4; `cmd/server/gis.go`). `GEO_GAZETTEER_STRICT`
  and the lenient default zone are stand-in behaviour (`gis.NewStandIn`), so the default could
  change (`gap-025-geo-address-gazetteer-followups` did) without touching the port. A real adapter
  must pass the contract test `internal/core/ports/giscontract`.
* **Gazetteer** (`internal/adapter/repository/gazetteer.go`, table `gazetteer_ranges`, migration
  000003, audited like every table): street-level coverage. An entry is a city and street plus
  the **zone and technology** offered there, either on the **whole street** or on a **range of
  house numbers** (`number_from`..`number_to`, inclusive), optionally only its **odd or even
  side** (`parity`; the two sides of a street are often served from different cabinets). Street
  ranges rather than one row per address: a street is the grain a network is planned and
  surveyed at, the table stays small, and a single house can still be carved out with a
  one-house range. City and street are compared through the SQL function `gazetteer_key`
  (lower case, trimmed, inner whitespace collapsed), the one definition that builds the stored
  `city_key`/`street_key` and normalizes the submitted names, so both sides always agree;
  postal code and country take no part. The house number is its leading digits (`12a` and
  `12-14` are 12; at most nine digits); an address without a usable number is covered only by a
  whole-street entry. **Overlaps**: the narrowest range wins, then a side over `all`, then the
  lowest id, so lookups are deterministic. One entry per city, street, side and range (unique
  index; a re-load replaces it); the schema refuses half a range, from > to, a side on a whole
  street, and blank values. **Fallback** (owner decision 2026-12-26, strict by default): the gazetteer is the whole
  footprint, so an address it does not cover is `OUT_OF_FOOTPRINT` (`GEO_GAZETTEER_STRICT`
  unset or `true`): a street missing from the gazetteer is **not served**, because a lenient
  answer would sell broadband where there is no coverage, and an empty gazetteer serves nobody
  until the operator loads it. Setting `GEO_GAZETTEER_STRICT=false` is the opt-in **lenient**
  mode (test and demo stacks): an address of a served city that the gazetteer has no entry for
  is still in the footprint with the default `ZONE_A`/`GPON`, what `mock-gis` gives; false is
  not a recommendation for a real deployment. (Unserved cities stay out either way: the city
  list is checked first.) **Loading** (decided): the service only reads the gazetteer; an operator loads
  it with `scripts/seed/seed-gazetteer.sh` (one entry per run, upsert or `--delete`, psql
  variables, no SQL splicing). The script sets `app.current_user` in the transaction of the
  write to `GAZETTEER_OPERATOR` (default: the login of the user running it), so
  `audit.logged_actions` attributes a coverage change to that person and not to the database
  login (checked against a real Postgres: rows `alice`, `bob`, not `postgres`); the name is as
  trustworthy as the operator's own say-so, not an authenticated identity. A write API would need its own authentication and
  authorization (the API is unauthenticated, see below) and was rejected for this slice; bulk
  import is not built (loop over the script). A lookup failure is an error, never a made-up
  answer: REST answers 500 (`internal error`) and the RPC returns the error so the query is
  retried; neither the error nor the log carries the address (GORM's logger is off, and the
  tests `TestOpenDB_NeverLogsTheAddressOfAFailedGazetteerLookup` and `TestHandlersNeverLogTheAddress`
  pin it). **Caching**: qualification caches the GIS answer for an hour, so a changed entry
  reaches qualification within that hour.
* **Address register** (`internal/adapter/repository`, Postgres, `addresses` table): a valid
  address is stored once, keyed by `fingerprint`, the SHA-256 of its normalized fields (`Address.Key`,
  each field length-prefixed; case-sensitive, there is no fuzzy matching until there is a
  gazetteer). The fingerprint is unique, so one address has one row and one id however often and
  from whichever replica it is validated. The unique index is on the hash because five 200-character
  fields do not fit a btree entry.
* **Address id**: a random version-4 UUID (`domain.NewAddressID`, canonical lowercase form), drawn
  from the system's random source when the address is first registered and **unrelated to the
  address**: one-way, it cannot be derived from the address, nor an address read from it, nor
  another id guessed. Street and number (personal data) never appear in URLs, access logs or
  proxies; only the register resolves an id. **Malformed ids**: `domain.IsAddressID` accepts the
  canonical form only (no upper case, braces, URN prefix or missing hyphens); anything else is 404
  without a database query. An id the register does not hold is 404.
  **Concurrency**: `Register` is `INSERT ... ON CONFLICT (fingerprint) DO UPDATE SET last_seen_at
  = now() WHERE last_seen_at is older than a day ... RETURNING id`, then, when no row came back
  (the address was seen today), a read of the id by fingerprint, in one transaction (READ
  COMMITTED). A concurrent insert of the same address waits on the unique index until the first
  commits (then the waiter reads its id) or rolls back (then it inserts). Nothing is read before
  the insert, so there is no check-then-act window; repeating a validation writes a row at most
  once a day (the `last_seen_at` bucket, see Retention) and adds no audit row. Tests: `register_test.go` holds one insert uncommitted, proves the second is waiting
  on its lock (`pg_stat_activity`), then commits or rolls back (bounded waits, no sleeps).
  **Audit**: the table has the standard audit trigger (migration 000002); the insert runs in a
  transaction that first sets `app.current_user` (the propagated user, else `system.geo-address`).
  **Retention**: see "Retention of the register" below.
* **Legacy ids (migration)**: before the register the id was a sealed token (AES-256-GCM under
  `GEO_ADDRESS_ID_KEY`, `base64url(version || nonce || ciphertext || tag)`, see
  `domain.IDCodec`) that carried the address. Those tokens may sit in clients' bookmarks, so
  they are **accepted on read**: `GET geographicAddress/{token}` opens the token (only the holder
  of the secret can, so nobody can mint one), **registers the address it carries** (idempotent)
  and answers with the address under its **register id** and href, which is the id to keep
  from then on. Reading the same token again gives the same register id. Nothing is written
  except that upsert and no table maps tokens to ids. This needs `GEO_ADDRESS_ID_KEY` still
  configured; **without it a sealed token is 404** (as is an unknown, malformed, over-long
  (`MaxIDLen`) or unversioned one) and the service logs nothing about it. Each sealed token that
  opens logs one fixed line, `legacy sealed address id opened` (level info, no fields: neither the
  token nor the address), the counter of the observation window below. New ids are never sealed.
  The codec is removed once no sealed id is in use: count the `legacy sealed address id opened`
  lines (`gap-025-geo-address-legacy-id-retire` ships the counter, `gap-025-geo-address-legacy-id-remove`
  removes the codec after the observation window);
  nothing inside the platform stores an id (qualification, the BFF, carts and orders pass the
  address by value), so the exposure is external clients only. Rotating the secret invalidates the
  legacy tokens issued under the old one, not the register ids.

### Retention of the register (`gap-025-geo-address-register-retention`)

* **Policy (decided)**. TMF673 gives a geographic address no lifecycle and no retention (it is a
  reference resource read by id and validated by a POST), so TM Forum does not settle a period;
  the project rules do settle the shape (`docs/architecture/PERSONAL_DATA.md` 4.6: a D1 direct
  identifier is **erased**, its audit copies (D6) are **redacted, never deleted**, 4.8). An
  address is personal data only when it can be linked to a person; the register has no customer
  column and a row is shared by everyone who ever validated that address, so it cannot be erased
  by customer (section 3.8 of that document). It is therefore **expired by idleness**: an address
  not validated or read for **`GEO_ADDRESS_RETENTION_DAYS` (default 365, 7 to 3650)** is deleted.
  The period is a recommendation, not a decided business value, which is why it is configuration
  (same approach as credit-check's `CREDIT_RESTRICTED_RETENTION_MONTHS`); the default is longer
  than an order, its installation and the first bills that hold the id as a place, and short
  enough that a household that moved is gone within a year. A question is recorded on the task
  for the owner to confirm or change the value; nothing else blocks on it.
* **last_seen_at** (migration 000007, `TIMESTAMPTZ NOT NULL DEFAULT now()`, indexed). A
  validation of an address already in the register (`Register`) and a read (`Find`) move it to
  `now()` only when it is older than `domain.TouchAfter` (one day): a coarse bucket, so a busy
  address is written at most once a day, not once per request. Existing rows start their clock at
  the migration. The migration splits the audit trigger: `audit_trigger_addresses` fires on
  INSERT and DELETE, `audit_trigger_addresses_update` on UPDATE **only when something other than
  `last_seen_at` changed**, so a touch adds no audit row (and so no second copy of the street).
* **Expired means 404 at once**: `Find` selects only rows seen within the period, so an expired
  id answers 404 (`ErrUnknownAddress`) the moment its period ends, whether or not the job has run.
  Validating the address again revives it under the **same id** (the conflict update moves
  `last_seen_at`); a client that keeps an id that expired gets 404 and validates again.
  Consumers that keep a place id (appointment, service-activation) keep their own city and postcode
  and must treat 404 as "address gone", not as an error in the id.
* **The pruner** is a job in the service (`usecase.PruneRegister`, `repository.Register.Prune`),
  run at start and then every `GEO_ADDRESS_PRUNE_INTERVAL` (default 1h, at least 1m) in every
  replica. A batch (200 rows) is one transaction: `DELETE ... WHERE id IN (SELECT ... last_seen_at
  expired ... FOR UPDATE SKIP LOCKED) RETURNING id`, then `audit.redact_subject(id, tombstone)` per
  deleted id, as `system.geo-address`. `SKIP LOCKED` makes replicas never wait for one another and
  each address deleted (and redacted) by exactly one; a row a registration has just touched is
  locked by that update, so it is skipped and is fresh afterwards. A failed redaction rolls the
  batch back: an address whose audit copies could not be redacted is not deleted. The log line
  holds a count only.
* **Audit copies** (migration 000008, the kit's `erasure.AuditRedactMigration` with the
  whitelist `id` (as the tombstone `erased-<uuid>`), `created_at`, `updated_at`, `last_seen_at`):
  the INSERT, the DELETE and any UPDATE copy of the deleted address are redacted in place (street,
  number, city, zip, country and the fingerprint, a guessable hash of them, are dropped; `query` is
  nulled; user, time and action are kept). The address id is replaced too, so the audit table no
  longer links a deleted address to a validation's `address_id`. The test
  `TestAuditWhitelistCoversTheNonPersonalColumns` fails when a column is added to `addresses`
  without a decision here.
* **Not here**: removal of one address by id on request belongs to `real-gdpr-erasure-geo-address`;
  it reuses this redaction (`audit.redact_subject`). The retention of the stored validations and
  checks is below, in section 1b. `docs/architecture/PERSONAL_DATA.md` 3.8 is updated by a follow-up
  (`gap-025-geo-address-register-retention-followups`).

## 1b. Stored validations and checks (`internal/adapter/repository/records.go`)
Every `GeographicAddressValidation` and `CheckServiceQualification` the REST API answers is stored
(migration 000004), so each has an `href` and a `GET`. The geography query over RabbitMQ is **not**
stored: it keeps answering from the footprint and gazetteer alone, and its reply shape is unchanged.
* **Schema**: `address_validations` (state, result, date, the submitted address as normalized, the
  `failures` as jsonb, `address_id`: the register id of a valid address, deliberately **not a
  foreign key** so register retention never has to touch validations); `service_qualification_checks`
  (state, effective date) and `service_qualification_items` (one row per place, in request order
  by `position`: item id, specification id, role, address, result, zone, technology, reason code
  and label; `ON DELETE CASCADE` from the check). Address columns are `text`, not `varchar(200)`:
  an address that failed validation for being too long is stored too. Indexes serve the listing
  (`effective_date DESC, id`), the filter (`specification_id, result, check_id`) and the pruner
  (`address_validations (validation_date)`, migration 000010; the listing index serves the checks). All three
  tables have the audit trigger; writes run in a transaction that sets `app.current_user` as for
  the register.
* **Ids**: random version-4 UUIDs (`domain.NewResourceID`), issued by the store, as for addresses:
  unrelated to the content, unguessable. A malformed id (`domain.IsResourceID`: the canonical
  form only) is 404 without a database query; an id of another resource kind (a validation id on
  the check path) is 404.
* **Per-specification feasibility**: `usecase.AssessService(spec, address)` first applies the
  address feasibility (validity, footprint, gazetteer zone and technology), then the
  **specification table** (`GEO_SPEC_TECHNOLOGIES`, `domain.SpecTechnologies`): a specification
  listed there needs the technology offered at the address to be one of its technologies
  (case-insensitive); otherwise the item is `unqualified` with reason code
  `TECHNOLOGY_UNAVAILABLE` ("the technology offered at the address cannot deliver the service
  specification") and no characteristics. A specification the table does not list, and an item
  without a specification, has **no technology requirement** (the answer from before the table).
  The table is configuration, not data: which technology delivers which catalog service is a
  product decision that changes rarely and must be reviewed with the catalog; it is empty by
  default, so nothing changes until an operator sets it. Rejected: a database table (needs a
  loader and admin API for a handful of rows) and asking the catalog service at check time (a
  runtime dependency for a feasibility answer). The invalid and out-of-footprint reasons win over
  `TECHNOLOGY_UNAVAILABLE`.
* **Retention (`gap-025-geo-address-stored-checks-followups`)**: stored validations and checks
  hold addresses (personal data) and grow with every unauthenticated POST, so they expire under
  **the same setting as the register, `GEO_ADDRESS_RETENTION_DAYS`** (default 365, 7 to 3650; TMF645
  and TMF673 set no period, and whether 365 is right is the owner's open question on
  `gap-025-geo-address-retention-default`; no second business value is invented). They age from the
  moment they were made (`validation_date`, `effective_date`): an answer is a record, it is not
  "seen" again by a GET, unlike a register address. The job that prunes the register
  (`usecase.PruneRegister`, same interval and replicas) has a second step, `Records.Prune`
  (`repository/records_prune.go`): per table, batches of 200 of `DELETE ... WHERE id IN (SELECT ...
  ORDER BY date LIMIT n FOR UPDATE SKIP LOCKED) RETURNING id`, validations first and then checks
  (the items of a check go with it by `ON DELETE CASCADE`), and in the same transaction
  `audit.redact_subjects(ids, tombstones)` as `system.geo-address`. A failed redaction rolls the
  batch back, so a record whose audit copies could not be redacted is not deleted; a failed step is
  logged and does not stop the next. Validations have no foreign key to the register, so the two
  expire independently: a validation outlives the address it names or the other way round, and
  `address_id` of a deleted address is simply not served again (a `GET` of the validation still
  returns what was answered). Like `Find` of the register, a `GET` by id of an expired
  validation or check is **404 at once** (`FindValidation` and `FindCheck` select only rows made
  within the period, the TMF error shape of the register's 404), whether or not the job has deleted
  the row yet: TMF645 and TMF673 treat a deleted resource as not found on `GET` by id, and the
  record is, for the client, deleted once its retention ends. Age is measured exactly as `Prune`
  measures it: from `validation_date` / `effective_date`, against the database clock (`now()`),
  with the same period (`WithRecordsRetention`); a record a minute inside the period is served, one
  a minute outside is not (`TestExpiredValidationAndCheckAreUnknownBeforeThePrunerRuns`, and end to
  end `TestRun_ExpiredAddressAnswers404AndIsPruned`). The age filter is on the by-id reads only (one
  row): **the list route is unchanged** and still counts and pages the rows the job has not yet
  deleted (at most one interval, plus the time the job needs after a long outage).
* **Erasure path of the stored records**: the pruner **is** the erasure path, and the audit copies
  are treated as for the register (`docs/architecture/PERSONAL_DATA.md` 4.6 and 4.8: the data is
  erased, its `audit.logged_actions` copies are **redacted in place, never deleted**). Migration
  000010 extends the whitelist of `audit.redact_subject` and `audit.redact_subjects` to three
  tables: a validation and a check are found by their `id`, an item by its `check_id` (the check's
  id), so the INSERT, any UPDATE and the DELETE copies of a validation, a check and every item
  (the cascaded item deletes are audited too) are redacted by the one id. **Kept**: the id (as the
  tombstone `erased-<uuid>`), `state`, `result`, the dates, `provide_alternative`, an item's
  `position` and `reason_code`, and the timestamps. **Dropped**: street, number, city, zip,
  country, `failures`, `missing`, `alternatives`, `address_id` (it would keep a link to a register
  address), an item's `item_id`, `role` and `specification_id` (free text the client chose),
  `zone_id` and `technology` (they place the address) and `reason_label`. `query` is nulled, user,
  time and action stay. `TestAuditWhitelistCoversTheColumnsOfTheStoredRecords` fails when a column
  is added without a decision here, and `TestMigration000010IsTheKitsTemplate` pins the file to the
  kit's rendering. Erasing **one** record or one person on request (the register and these tables
  have no customer column, so there is no "by customer") stays with `real-gdpr-erasure-geo-address`;
  it deletes by id and calls `audit.redact_subjects` with the same whitelist. Cost note: each batch
  scans `audit.logged_actions` once (no index, see 000009), so the first run after a long period
  without pruning takes one scan per 200 records and a busy table; the hourly job is then small.
* **Control characters**: a NUL (U+0000) in a submitted address made Postgres refuse the text
  (SQLSTATE 22021) and the POST answered 500. Any control character (Unicode Cc: NUL, newline,
  tab, DEL, C1) in an address field (`streetName`, `streetNr`, `city`, `postcode`, `country`) of
  `geographicAddressValidation` and `checkServiceQualification`, in an item's `id`, `role` or
  `serviceSpecification.id`, and in the list's `serviceSpecification.id` filter is a **400** in the
  TMF error shape (`code` "400", `reason` "Bad Request", `message` naming the field, never the
  value: `submittedGeographicAddress.city must not contain control characters`), before anything
  is looked up or stored. Rejected: stripping them in `Normalize` (the answer would echo an
  address the client did not send, and two different inputs would register as one). The geography
  query over RabbitMQ has no 400: `domain.Validate` reports the field as invalid (`contains a
  control character`), so such a message gets an "invalid address" reply and is not retried for
  ever as a lookup error. Ids in the path need no check: a malformed one is a 404 without a query.
* **List cost (decision, measured)**. `X-Total-Count` is an exact `count(*)` of the matching
  checks and the filter index `(specification_id, result, check_id)` cannot serve a
  `qualificationResult`-only filter. Measured on Postgres 15 with generated data (checks with 1 to
  3 items, 5 specifications, 90% qualified), best of 5, ms:

  | checks (items) | count, no filter | count, spec | count, result only | count, result only, capped at 10 001 | page (LIMIT 20) |
  |---|---|---|---|---|---|
  | 100 000 (200 000) | 6 | 29 | 41 to 69 | 23 to 35 | under 1 |
  | 400 000 (800 000) | 27 | 107 | 96 to 182 | 22 to 108 | under 1 |

  An index `(result, check_id)` was tried: at 100 000 checks it halved the count of the rare value
  (41 to 22 ms) and did nothing for the common one (69 ms: most of the table matches, so the plan
  is a hash semi join either way). Capping the count at 10 001 does not help the filters that
  match little (the scan must still find the matches). **Decision: no cap, no estimate and no new
  index now.** Why: the count stays exact, as TMF630 `X-Total-Count` means; the list is an
  operator listing (`limit` at most 100, `offset` at most 10 000) and one request costs a fraction
  of a second at 400 000 checks; since retention the table is bounded by
  `GEO_ADDRESS_RETENTION_DAYS` times the rate of checks, not unbounded; an index on `result` (two
  values) costs a write on every unauthenticated POST and audit volume for little. Rejected:
  `reltuples` estimate (wrong for any filter and stale until autovacuum), a capped count
  (changes what the header means: needs a documented "at least" rule and a test, and only helps
  the unfiltered case the exact count already answers in 27 ms at 400 000). **Revisit when** the
  count of the list passes about 100 ms unfiltered (about 1.5 million checks) or the operators
  filter by result alone on a large table: the first step then is the capped count with a
  documented header, then a `(result, effective_date)` denormalisation. One more finding of the
  measurement: a page of a filter that matches **few** checks walks the listing index by date
  until it has 20 matches (a nested loop; 250 ms at 100 000 and 1.1 s at 400 000 for a filter that
  matches nothing), and no index on the items can give the date order. It is not an API change to
  bound it (the 10 000 offset cap does not), so it is recorded here for the same revisit.
* Nothing is logged about the stored records: GORM's
  logger is discarded, repository errors name the operation and not the parameters, and the tests
  `TestOpenDB_NeverLogsTheAddressOfAFailedCheckOrValidation` and `TestHandlersNeverLogTheAddress`
  (extended to the new paths) pin it.

## 1b-2. Erasure of one address (`real-gdpr-erasure-geo-address`)

The register and the stored records are keyed by no customer, so `evt.customer.deleted` cannot
drive them and the service does not consume it (`docs/architecture/PERSONAL_DATA.md` 3.8). Two
paths erase them: retention (above: the register, the validations and the checks all expire under
`GEO_ADDRESS_RETENTION_DAYS`, default 365, owner decision) and, for a person who asks before that,
an **operator path** by address id (the id that the person's other records hold as `place_id`):

* `DELETE /operator/v1/geographicAddress/{id}` on a **listener of its own**
  (`GEO_ADDRESS_OPERATOR_PORT`, off when empty), bound to `127.0.0.1` only and never mounted on the
  public mux (`TestRun_OperatorErasesAnAddressAndWhatStoresIt` asserts both). The public API is
  unauthenticated (`gap-025-geo-address-api-auth`), so the operator path is protected by the
  network: it is reachable only through `kubectl port-forward pod/<pod> <local>:<GEO_ADDRESS_OPERATOR_PORT>`
  followed by curl from the operator's machine (the image is distroless, so there is
  no shell or curl to exec into), which needs cluster access, and from nowhere else. The port must be
  enabled through the chart's `env.extra`. No chart, Service or network policy change is
  needed and none exposes it. Rejected: a route on the public port (anyone could erase), a RabbitMQ
  command (the kit's consumer is customer-keyed, and a queue would be a shared broker change for
  an action with no caller).
* `usecase.EraseAddress` over `repository.Eraser.Erase`, one transaction: delete the register row
  (expired or not), the validations that name it (`address_id`, or the same typed address) and
  the checks that hold an item with the same typed address (the whole check, as retention does),
  then `audit.redact_subjects` for the address id, the validation ids and the check ids (items
  by `check_id`), the whitelist of migration 000010. No migration was needed. The typed address is
  read from the row the delete returns, so an address already gone from the register leaves
  only the validations that carry its id (the others wait for their retention).
* Answers: `204` when something was deleted, `404` when nothing was (unknown, malformed,
  expired and pruned, or already erased): the second call of an erasure is a `404` and changes
  nothing. Afterwards `GET geographicAddress/{id}`, the validations and the checks answer 404.
  The log line holds counts, never an address or id.
* `audit.user_name` is not pseudonymised here: there is no customer, and the name is the
  service's (`system.geo-address`), not a person's.

## 1c. Partial results and provideAlternative (`domain/partial.go`, `usecase.Validate`)
`POST geographicAddressValidation` answers `success`, `fail` or, new, `partial` (migration 000005:
`address_validations.result` allows it, plus `missing` and `alternatives` jsonb columns; 000006 adds `provide_alternative`).
* **What makes a result partial.** The address is well-formed (no failures) **and** has no usable
  house number (`domain.HouseNumber`: empty, or not starting with a digit) **and** the gazetteer
  knows its street in its city **and** no entry covers the whole street (every entry is a house
  number range, so the number decides which applies). `domain.IncompleteNumber` is the rule. The
  only thing reported missing is the house number: `validationMissing: [{field: "number", reason}]`
  (an extension like `validationFailures`, same `{field, reason}` shape, in domain field names).
  Rejected: *missing postcode* (the gazetteer holds no postcodes, so nothing says one is needed or
  which); *ambiguous street across cities* (the city is required, so street and city name one
  street); a number outside every range (the gazetteer is coverage, not a postal database: that
  stays `success`, as before, and qualification decides feasibility).
* **No gazetteer entries for the street or city**: nothing says what is missing, so the answer is
  `success` exactly as before the gazetteer, and `provideAlternative` lists nothing. The same
  holds for a service without a gazetteer. The gazetteer is only asked when the address has no
  usable number, so a numbered validation costs no extra query.
* **provideAlternative** (request flag, default false) only has an effect on a partial result:
  `alternateGeographicAddress` lists the candidates (TMF673 v4 field name), each the submitted
  address (normalized, zip and country kept) with the **lowest house number of each range** of the
  street (the first number on the range's side for an odd or even range). House number **0 is
  never offered**: a range starting at 0 offers its first number from 1 on (`0-4` odd or all: 1,
  even: 2; a range of only 0 offers nothing), because real streets are numbered from 1 (rejected:
  offering 0 as the literal lowest number, an address a client could not pick). Order and bound
  (`domain.Alternatives`): ascending by number, each number once, **at most
  `domain.MaxAlternatives` = 5**, independent of the order the gazetteer returns the entries. A
  failed address is never partial and gets none. **The cut is silent**: a street with more than 5
  distinct range starts lists the 5 lowest and the answer carries no sign of the rest. TMF673 has
  no field for a truncated list (no total count, no paging on a validation) and the resource is
  not a collection, so the limit is documented here and not signalled (rejected: a non-TMF
  `alternativesTruncated` flag, a stored extension every client would have to know for a list that
  is a convenience; a client that needs another number submits it, and a validation of a number
  in a served range is a `success`).
* **provideAlternative is echoed** on the stored and returned validation (migration 000006,
  `address_validations.provide_alternative`, default false): `provideAlternative: true` in the
  request is `provideAlternative: true` in the answer and in every `GET`; false (the default) is
  omitted. It echoes the request whatever the result (also on a success, where nothing is listed).
  Validations stored before 000006 read as false.
* **Contract file**: `docs/interfaces/` holds the RabbitMQ message contracts (`*.json`) and the
  external-provider notes (`external/`); no service has a REST contract file there, so none is
  added for the REST API: this document (the endpoint table, section 1c) is its contract.
* **Register ids**: a partial address is not registered and **no id is issued for an alternative**
  (candidates have no `id` or `href`). The client picks one and submits it as a new validation;
  that is a `success` and is registered then. Asking for alternatives therefore never writes the
  register.
* **Stored validation**: the `GET` of a partial validation returns exactly what was answered,
  `validationMissing` and the alternatives included (alternatives are addresses: personal data in
  the same table as the submitted one). A failing gazetteer is a 500 (`internal error`, the
  driver's message in the log, no address anywhere). The RabbitMQ geography reply is unchanged.

## 2. REST API (`internal/adapter/handler`)
| Method and path | Result |
|-----------------|--------|
| `POST /tmf-api/geographicAddressManagement/v4/geographicAddressValidation` | 201 `GeographicAddressValidation`. Body `{"submittedGeographicAddress": {"streetName","streetNr","city","postcode","country"}}`. `validationResult` is `success` (with `validGeographicAddress`, carrying the register `id` and its `href`; `submittedGeographicAddress` echoes the address **normalized** (trimmed), not as submitted) or `fail` (with `validationFailures`, a non-TMF extension: `[{field, reason}]`). The validation is stored (section 1b) and carries its `id` (random UUID) and `href` (`.../geographicAddressValidation/{id}`). An invalid address is still a 201: the validation ran and failed. A missing or non-JSON body, or a control character in the address, is a 400; a register or store failure is a 500 (`internal error`, nothing about the address in the body or the log). `validationResult` can also be `partial` and the body may carry `provideAlternative: true` (section 1c). |
| `GET /tmf-api/geographicAddressManagement/v4/geographicAddressValidation/{id}` | 200 the stored `GeographicAddressValidation` exactly as answered (`submittedGeographicAddress` normalized, `validGeographicAddress` with the register id and href when it succeeded); 404 for an unknown or malformed id. |
| `GET /tmf-api/geographicAddressManagement/v4/geographicAddress/{id}` | 200 `GeographicAddress` for a register id (what a successful validation returned, in any replica and after any restart), 404 otherwise; a legacy sealed id also gives 200, under its register id (section 1). |
| `POST /tmf-api/serviceQualificationManagement/v4/checkServiceQualification` | 201 `CheckServiceQualification`, state `done`, answered synchronously. Body `{"serviceQualificationItem": [{"id", "service": {"serviceSpecification": {"id"}, "place": [{"role", "streetName", ...}]}}]}` (1 to 20 items, the first `place` of an item is its address). Each item gets `qualificationResult` `qualified` (with `serviceCharacteristic` `zoneId` and `technology`) or `unqualified` (with `eligibilityUnavailabilityReason` `[{code, label}]`, codes `INVALID_ADDRESS` or `OUT_OF_FOOTPRINT`). The reason code `TECHNOLOGY_UNAVAILABLE` is new (section 1b): feasibility now depends on the specification too. Items longer than 200 characters in `id`, `role` or `serviceSpecification.id` are a 400, and so is a control character in any text field (section 1b, "Control characters"). The check is stored (section 1b) and carries its `id` (random UUID) and `href`. |
| `GET /tmf-api/serviceQualificationManagement/v4/checkServiceQualification/{id}` | 200 the stored check exactly as answered; 404 for an unknown or malformed id. |
| `GET /tmf-api/serviceQualificationManagement/v4/checkServiceQualification` | 200 an array of stored checks, newest first (ties by id). Query: `limit` (1 to 100, default 20), `offset` (0 to 10000, default 0), `serviceSpecification.id` (1 to 200 characters) and `qualificationResult` (`qualified` or `unqualified`): the checks with an item that has that specification and/or result (both on the **same** item). Any other parameter, a repeated one or an invalid value is a 400. Headers `X-Total-Count` (all matches) and `X-Result-Count` (this page), as TMF630 does. |

Errors are the TMF error body `{code, reason, message, status}`. The API is unauthenticated and
cluster-internal like the other order-to-cash services; authentication follows
`gap-010-backend-scope-enforcement` and is tracked in `gap-025-geo-address-api-auth`.

## 3. Geography query (RabbitMQ)
Qualification's `rpc.NewGISClient` sends `query.gis.geography.check` to `ex.domain.market` with a
reply-to; the service consumes it on `q.geo.address.rpc` (queue, dead-letter exchange and queue are in
`scripts/rabbitmq/definitions.json`; the binding is made by the consumer at start, so a broker
running without this service queues nothing for it). The request is `{"address": {street, number,
city, zip}, "requestId"}`; the reply keeps the `mock-gis` shape, `{"inFootprint", "zoneId",
"technology"}`, plus `reason` when the address is not in the footprint. An invalid address (or a payload that is not
JSON) is answered as not in the footprint, with `reason: INVALID_ADDRESS`, which qualification
reports as unqualified. Qualification keeps only the boolean `inFootprint`: the `reason`
(`INVALID_ADDRESS` vs `OUT_OF_FOOTPRINT`) is **dropped** there and both show as "Address outside
service area" (carrying it through is `gap-025-qualification-gis-reason`). A query without a reply destination is dead-lettered; a failed reply is
retried (the check only reads).

**A persistent database outage.** The address lookup (and with it every GIS query) needs the
database. When it keeps failing, the RPC consumer retries the failed query
`rabbitmq.DefaultMaxRetries` (3) times with a doubling backoff (500 ms, 1 s, 2 s), then
dead-letters it to `q.geo.address.rpc.dlq`. No reply is ever sent, so qualification gets none
and stops at its own 10 s check timeout (as while the service is down); the REST API answers 500 (`internal error`). The
readiness probe fails too, so the pod leaves the Service. **Operator action**: none is needed
for the dead letters. They are stale by the time they land (the caller gave up after 10 s,
and the queue keeps only the newest 1000), so they can be purged at will and must not be
replayed; the service resumes by itself once the database is back.

**Qualification is unchanged**: same query, same answer fields. Which provider answers is decided by
which one runs (docker compose: `geo-address` by default, `mock-gis` under `--profile mock-gis`).
**Never both**: each gets its own copy of every query and the first reply wins, so a
`GEO_UNSERVED_CITIES` unlike the mock's would make answers nondeterministic. The service guards
this itself (`internal/adapter/peerguard`): after its consumer is up it asks the broker (passive
declare) whether mock-gis's queue `q.mock.gis.rpc` has a consumer, at start and every 5 s, and
returns `peerguard.ErrPeerActive` (non-zero exit, so the container restarts and keeps refusing)
if it does. The mock may be started either before or after: the later of the two sees the other.
A broker error during the check is not a conflict (it is retried), but a check that cannot run
at start fails the start. Other providers (a future gazetteer service) must use the same
convention or be added to the guard.

**The RPC queue does not keep a backlog.** While no replica consumes `q.geo.address.rpc` (the guard
restart loop next to mock-gis, a deploy, an outage) the queue stays bound to `query.gis.geography.check`
and receives every copy of every query. Qualification gives up after 10 s, so an answer sent later
reaches nobody, and without a bound the replicas would work through the whole pile in a burst when
they return. The queue therefore carries `x-message-ttl: 15000` (the caller's 10 s plus slack): a
query nobody took in 15 s expires. Expired messages are dead-lettered, so `q.geo.address.rpc.dlq`
carries `x-max-length: 1000` and keeps the newest 1000 instead of growing. Both are declared by the
consumer (`rabbitmq.WithQueueMessageTTL`, `rabbitmq.WithDeadLetterQueueMaxLength`; constants
`rpcQueueTTL` and `rpcDLQMaxLength` in `cmd/server/main.go`) and must be the same in
`scripts/rabbitmq/definitions.json` and in the GitOps `Queue` objects; `cmd/server/topology_test.go`
compares the first two. If qualification's timeout grows past 10 s, raise the TTL with it.

*Migrating an existing queue.* Queue arguments are not hot-applicable: RabbitMQ answers
`406 PRECONDITION_FAILED` when a queue is redeclared with other arguments, so a replica of this
version cannot declare (non-passive mode: compose, dev) a `q.geo.address.rpc` or `.dlq` created without them (compose: stale
`rabbitmq_data` volume, `docker compose down -v`; or delete the two queues in the management UI).
Order for a live broker: (1) stop or scale down every geo-address replica, (2) delete
`q.geo.address.rpc` and `q.geo.address.rpc.dlq` (queries and dead letters in them are worthless
by now; with `RABBITMQ_PASSIVE_DECLARE=true` the queue is only checked, so step 3 is what creates
it), (3) apply the new definitions (GitOps `Queue` objects with the arguments), (4) start the
replicas. Queries published between 2 and 3 are lost (nothing is bound); qualification
times out and answers "not eligible" for that window, as it does while the service is down today.

*Kubernetes rollout.* Rule of thumb: queues with the arguments first, then the image. The
deployment (GitOps values, `env.extra`) must set `RABBITMQ_PASSIVE_DECLARE=true`, as the other
service charts do: without it the new image declares the queue non-passively and a queue created
without `x-message-ttl` gives `406 PRECONDITION_FAILED` (a crash loop). The chart
(`releases/charts/geo-address/values.yaml`) does not say this yet; see the follow-up task.

## 4. Layout and configuration
Hexagonal: `internal/core/domain` (rules), `internal/core/ports`, `internal/usecase`,
`internal/adapter/handler` (HTTP and RPC), `internal/adapter/gis` (the stand-in for `ports.GIS`),
`internal/adapter/peerguard` (single GIS provider),
`internal/adapter/repository` (the register, the gazetteer and the stored records), `cmd/server` (wiring). Probes come from `pkg/health`
(`/healthz`, `/readyz`, `/health`; readiness is the database, the broker connection and the consumer).
`internal/infrastructure/postgres/migrations` holds the schema (000001 `addresses`, 000002 audit, 000003 `gazetteer_ranges`, 000004 stored checks and validations, 000005 and 000006 partial results, 000007 `last_seen_at`, 000008 audit redaction, 000009 its batch form, 000010 retention of the stored records), run
by `golang-migrate` at start; the image copies it next to the binary.

| Variable | Meaning |
|----------|---------|
| `RABBITMQ_URL` | Broker (default `amqp://guest:guest@localhost:5672/`) |
| `HTTP_PORT` | REST and probe port (default 8080) |
| `GEO_GIS_PROVIDER` | The GIS adapter: `standin` (default, and the only one until a real provider's adapter exists); any other value stops the start |
| `APP_ENV`, `GEO_GIS_ALLOW_STANDIN` | With `APP_ENV=production` the stand-in is refused and the start fails, unless `GEO_GIS_ALLOW_STANDIN=true` (then a warning is logged); compose sets neither |
| `GEO_UNSERVED_CITIES` | Cities outside the footprint (default empty: none) |
| `GEO_GAZETTEER_STRICT` | Default `true`: an address the gazetteer has no street for is out of the footprint; `false` is the opt-in lenient mode where it gets `ZONE_A`/`GPON` (section 1) |
| `GEO_SPEC_TECHNOLOGIES` | Which technologies can deliver which service specification, `CFS_HSI=GPON,FTTH;CFS_DSL=VDSL` (specification, `=`, comma-separated technologies; entries separated by `;`); a malformed value stops the start. Default empty: no specification has a requirement (section 1b) |
| `DB_URL` | Postgres of the register (**required**), e.g. `postgres://user:pass@host:5432/tmf_geo_address_db?sslmode=disable`; the `DB_MAX_OPEN_CONNS` family sizes the pool (`POSTGRES_STANDARDS.md` s.4) |
| `GEO_ADDRESS_RETENTION_DAYS` | Days an address is kept after it was last validated or read, and a stored validation or check after it was made: a whole number from 7 to 3650, default 365; anything else stops the start (section 1, "Retention of the register", and section 1b) |
| `GEO_ADDRESS_PRUNE_INTERVAL` | How often the job that deletes expired addresses, validations and checks runs: a Go duration of at least 1m, default 1h |
| `GEO_ADDRESS_ID_KEY` | Optional. The secret (at least 16 bytes) the sealed ids of the first version were issued under; set, those ids keep resolving (section 1), unset they are 404. It seals nothing new. `docker-compose.yml` keeps a fixed, public, **dev-only** literal so ids from an older dev stack still work; no other deployment should carry it |

## 5. Not in this slice
Moved, not implemented here (each is its own task; the gazetteer, split off `gap-025-geo-address-persistence`, is now in):
* A real GIS adapter (HTTP client with timeout, retry, authentication): written when a provider
  and its API are agreed; the contract is `docs/interfaces/external/gis.md`. Qualification's own
  `mock-gis` (`services/qualification/cmd/mock-gis`) is a separate test double of the same
  geography query, kept for the `mock-gis` compose profile and the e2e tests.
* Removal of one address, validation or check by id on request: `real-gdpr-erasure-geo-address` (the retention of the register and of the stored records is in, sections 1 and 1b).
* Removing the legacy sealed-id codec: `gap-025-geo-address-legacy-id-retire`.
* The Helm chart and cluster deployment, with `DB_URL` from a secret and the `dbPool.*` values
  (`gap-025-geo-address-chart`); API authentication (`gap-025-geo-address-api-auth`); the reason in
  qualification's constraint (`gap-025-qualification-gis-reason`).
