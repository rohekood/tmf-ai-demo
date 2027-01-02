# Architecture: Agreement Service

## Overview
Agreement Management is the TMF651 "what the customer agreed to" component of the order-to-cash
scope (`docs/ANALYSIS.md` s.2.2, owner answer D to Q1, task `gap-025-order-to-cash-scope`). First
slice: when an order is accepted it stores one customer agreement for it (terms, validity,
signature state), linked to the product order, and serves it over a TMF651 REST API on which the
customer signs or declines it. Hexagonal layout like the other Postgres services (`internal/core`,
`internal/usecase`, `internal/adapter`), PostgreSQL via GORM, golang-migrate migrations. It
publishes one event only, the erasure confirmation (section 5), directly after a commit, so there is
no outbox. It is modelled on `services/product-inventory`
(same consumer of `evt.order.management.completed`).

## 1. Flow

```
ex.domain.order  evt.order.management.completed {sagaId, orderId, cartId, customerId, items}
                 -> q.agreement -> one Agreement (signature state awaiting) for the order
PATCH .../agreement/{id}  {"agreementAuthorization":[{"state":"signed"}]}  -> signed | declined
```

* **Which event, and why.** "Order acceptance" is Order Management completing the order: it does
  so when the checkout saga reaches `COMPLETED` (inventory reserved, payment authorised, order
  created, `docs/design/04_order_capture_saga.md`) and publishes `evt.order.management.completed`
  through its outbox, with the customer and the items (`docs/interfaces/order-management.json`).
  Same trigger and event as Product Inventory. Rejected: `evt.order.saga.status.changed` plus a
  REST read of Order Management (the first slice's design: the event carries neither customer nor
  items, so it needed an HTTP order source, a `pending_orders` table and a reconciler to survive an
  Order Management outage, all removed now that the event is self-contained);
  `evt.order.management.created` (the order is stored before payment and saga completion are
  known, so an agreement could exist for an order that is then compensated) and
  `evt.quote.accepted` (a quote is not an order; the order handover is a separate, open task,
  `gap-025-quote-accepted-order-handover`).
* **No extraction into `pkg/`.** The pending-order machinery both services once duplicated (HTTP
  order source, `pending_orders` repository, TTL reconciler) is gone from both, so there is
  nothing left to share (`gap-025-agreement-management-followups`).
* **Idempotency**: `agreements.order_id` is unique, so an agreement is linked to exactly one
  product order (one agreement per order, not per order item) and a redelivered event inserts
  nothing (`ON CONFLICT DO NOTHING`), keeping the first delivery's agreement id and signature state.
* **An empty `customerId`** is accepted, not dead-lettered. The BFF checkout refuses a cart without
  a customer (`CART_HAS_NO_CUSTOMER`, PR #684), so Order Management no longer emits one in normal
  flows; the consumer still accepts it as defence in depth and for legacy events, as Product
  Inventory does (dead-lettering would lose the agreement for good), and logs a WARN with the
  orderId and sagaId once the event has been accepted (not for one that is dead-lettered or retried). Such an agreement has no `engagedParty`, so it is reachable by
  `productOrder.id` only.
* **Migration `000001` comment**: its comment still names the first slice's trigger
  (`evt.order.saga.status.changed`). Applied migrations are left unchanged; the current trigger is
  `evt.order.management.completed` (see above).
* **Errors**: a message that can never succeed (not JSON, a `orderId` that is not a UUID, items that
  are not a JSON array) is dead-lettered to `q.agreement.dlq`; any other failure (the database) is
  retried by the consumer. Nothing else can fail transiently: the service calls nobody, so there is
  no reconciler. The `pending_orders` table is gone: migration `000004` drops it (task
  `gap-025-agreement-drop-pending-orders`), one release after the code stopped using it
  (expand/contract). Its down migration recreates it exactly as `000003` defined it, empty. No
  deployment existed when it was dropped, so no rows were lost.
* The writes (creation and signature) are audited (`audit.logged_actions`) as the acting user
  the messaging layer carries (`X-User-ID` of the order-completed event), else `system.agreement`. The REST
  PATCH carries no identity until the API is authenticated, so a signature is audited as
  `system.agreement` for now.

Queue, dead-letter exchange/queue and binding are provisioned by `scripts/rabbitmq/definitions.json`
(pinned by `cmd/server/topology_test.go`). The contract is `docs/interfaces/agreement.json`
(pinned by `internal/usecase/contract_test.go`).

## 2. The agreement
* **Terms**: `domain.StandardTerms()`, the one standard customer agreement of the first slice (no
  per-offering terms). They are copied into the row (`terms` JSONB), so changing them later never
  rewrites an agreement already signed. TMF651 attaches terms to items: every `agreementItem`
  (one per order item: `id` is the order item's id, `productOffering` the offering id) carries
  them; an order without items yields one item that carries only the terms.
* **Validity**: `validFor` runs from creation for `AGREEMENT_VALIDITY` (Go duration, default
  `720h`; unset or empty is the default, a value that is not a positive duration such as `0s`, `-5h` or
  `forever` stops the service at startup with `invalid AGREEMENT_VALIDITY ...`, via `pkg/envconfig`). It can only be signed or declined within it (409 `agreementExpired` after).
* **Signature state** (`agreementAuthorization[0].state`): `awaiting` -> `signed` | `declined`, once.
  The TMF651 `status` is derived, not stored: `inProgress` while awaiting, `approved` when signed,
  `rejected` when declined. Answering the same way again is a 200 that changes nothing (the first
  answer, its date and representation are kept, so a retried PATCH is safe); answering the other
  way is 409 `invalidTransition`. The update is conditional on the stored state
  (`UPDATE ... WHERE signature_state = <the state read>`), so two concurrent answers cannot both
  win. `signatureRepresentation` is `digital` (default) or `written`; `date` is when it was answered.
* **Link to the order**: `productOrder: {id, href}` (an extension: TMF651 has no order reference);
  filter with `productOrder.id`. The agreement does not look the order up again after creation.

## 3. REST API
`GET /tmf-api/agreementManagement/v4/agreement` (`offset`, `limit` <= 500, newest first,
`X-Result-Count`, `engagedParty.id=<customerId>`, `productOrder.id=<orderId>`),
`GET .../agreement/{id}` (an unknown id is 404, and so is anything that is not a **canonical UUID**:
lower-case, 36 characters with hyphens, the form the service returns; 32-hex, braced, `urn:uuid:` and
upper-case spellings are 404 too) and
`PATCH .../agreement/{id}` with
`{"agreementAuthorization":[{"state":"signed"|"declined","signatureRepresentation":"digital"|"written"}]}`;
any other field or shape is 400 (a non-canonical path id is 404, as for GET). A `productOrder.id`
filter that is not a canonical UUID is 400. The checks sit in the handler, before the use case and
the database (the `id` and `order_id` columns are `uuid`; the use case no longer guards the id: the
REST handler is the only entry point that takes one). There is no POST and no DELETE: an agreement exists as the result of
an order and is a record, so TMF651's create and delete are deliberately not offered; there is no
PATCH of terms or validity either (a changed agreement would be a new version, a later slice).

**No authentication yet.** No backend service validates a JWT (Auth0 validation lives in the BFF's
`internal` auth package and the services behind it trust the cluster network), so, like Product
Inventory and Quote, the API is published on `127.0.0.1` in the compose stack only and must not be
exposed beyond the cluster. Since the PATCH writes, this matters more here than for the read-only
services. Authentication and customer-scoped access wait for `gap-010-backend-scope-enforcement`
and are the follow-up task `gap-025-agreement-read-api-auth`.

## 4. Operation
* `DB_URL` (required), `RABBITMQ_URL`, `ERASURE_REF_KEY` (required unless `APP_ENV` is `dev`,
  `development`, `test` or `local`; the same value in every service, `docs/PRODUCTION_SECRETS.md`),
  `APP_ENV`, `AGREEMENT_VALIDITY`, `HTTP_PORT` (default 8080; the API and the probes
  `/healthz`, `/readyz`, `/health` share it), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_agreement_db` (`scripts/db-init.sql`, fresh volume only), host port
  `AGREEMENT_PORT` (default 8087).
* Not covered here: the Helm chart and gitops deployment (`gap-025-agreement-chart`,
  `raise-gitops-agreement-deployment-items`), authentication (`gap-025-agreement-read-api-auth`),
  BFF/UI access, agreement versions and per-offering terms, TMF651 AgreementSpecification.

## 5. GDPR erasure (docs/architecture/PERSONAL_DATA.md s.4, task `real-gdpr-erasure-agreement`)

**Consumes** `evt.customer.deleted` (`{"id": "<customer id>"}`, `docs/interfaces/customer-erasure.json`)
from `customer.events` on its own durable queue `q.agreement.customer.erasure`, with the dead-letter
exchange `q.agreement.customer.erasure.dlx` and DLQ `q.agreement.customer.erasure.dlq`
(`scripts/rabbitmq/definitions.json`, pinned by `cmd/server/topology_test.go`). `erasure.Handler`
parses the body: a malformed one (not an object, an id that is not a string, blank or over 255
characters) is dead-lettered without retries; a database failure, or a failed publish of the
confirmation, is returned and so retried; the message is acknowledged only after the commit **and** the
confirmation.

**Agreements are contract records (D3).** The erase does not delete them: for the legal period
(PERSONAL_DATA.md 4.7: signed agreements 7 years after the end of the agreement, decided) they are
**anonymised in place** by one `UPDATE` (`repository/erase.go`), in one transaction with the audit
redaction and the ledger insert:

| Column | After the erase |
|---|---|
| `customer_id` | one fresh `erased-<uuid>` per erase, for all of the customer's agreements |
| `name` | `Anonymised customer agreement` (the generated name names the order) |
| `saga_id` | `''` (it leads to the customer's checkout) |
| `items`, `terms` | projected onto the keys the service writes (an item's `id` and `offeringId`, a term's `id` and `description`): any other key a document ever carried is dropped |
| `order_id`, validity, `signature_state`, `signature_representation`, `signed_at`, `version`, timestamps | **kept**: they are the signed record the retention period protects |

Unsigned (`awaiting`) and `declined` agreements are anonymised the same way: the table-level rule of
PERSONAL_DATA.md 3.12 is "anonymise", and a declined or lapsed offer is still the record of what was
offered to a person. A second delivery finds no row under the customer id, changes nothing and still
confirms (`nothing_found`); an unknown customer is `nothing_found`. The anonymised row is deleted when
its legal period ends by the retention job owned by `real-data-retention-policy` (not implemented
here: no deployment holds an agreement yet, and the period starts at the end of the agreement, which
the service does not record; recorded as a follow-up in that task's scope).

**Audit** (`audit.logged_actions`, PERSONAL_DATA.md 4.8): migration `000007` renders the kit's
`audit.redact_subject` with the whitelist `id, order_id, version, agreement_type, valid_from,
valid_until, signature_state, signature_representation, signed_at, created_at, updated_at` (the
name, the saga id, the items and the terms are dropped, `customer_id` is the tombstone), run after the
update in the same transaction; a test pins that a column added to `agreements` must be decided. The
erase runs as `system.agreement`. **Actor pseudonymisation is adopted** (`PseudonymiseActor`, owner
decision 2026-12-29): the premise holds here, because the creation runs with the `X-User-ID` of the
`evt.order.management.completed` it consumed and the signature with the identity of the PATCH
(`audituser.FromContext`, which canonicalises a uuid actor), and for a self-service customer that is
the customer's own id. So every `user_name` equal to the erased customer's id becomes the tombstone,
also on an audit row of another customer's agreement (which keeps its data and loses the actor and the
statement text). `TestErase_PseudonymisesTheCustomersOwnActorName` pins it. The function finds the
subject's audit rows through three expression indexes on `audit.logged_actions` (`original_data ->>
'customer_id'`, the same on `new_data`, and `user_name`; migrations `000010` to `000012`, one
`CREATE INDEX CONCURRENTLY` file each, the kit's `AuditRedactIndexMigrations`) instead of reading every
audit row (measured by the kit: 4 to 6 s over 1 000 000 audit rows scanning, 13 to 24 ms indexed), and
migration `000013` re-renders it with `IndexedLookup`. Rolling back past `000013` needs nothing: the
older function is correct with the indexes, only slow; a failed index build leaves an `INVALID` index
to drop by hand (MIGRATIONS.md s.3). `audit_index_migrations_test.go` pins the files to the kit's
rendering and the upgrade with audit rows in place. There is **no outbox**
(`outbox_events` does not exist), so nothing is scrubbed (4.9).

**Tombstone ledger** (4.5): `erased_customers` (migration `000005`), `customer_ref` = HMAC of the
canonical id with `ERASURE_REF_KEY`. Late writes are guarded in `withAuditUser`, which every write goes
through: it takes `pg_advisory_xact_lock` on the `customer_ref` of the actor and, for a new agreement,
of the customer (sorted, so two transactions never wait for each other in opposite order), the lock
the erase takes before it writes the ledger, then checks the ledger.

* **A late `evt.order.management.completed` of an erased customer** still creates the agreement (it is
  a legal record, 4.5 item 3), but anonymised: the customer is a fresh `erased-<uuid>`, the name and
  saga id are stripped. Rejected: dropping it, which would lose the record of an order that was paid
  and fulfilled; storing it under the erased id, which would undo the erase.
* **An actor who is an erased customer** (a late event or a signature carrying the customer's id as
  user) is audited as `system.agreement`: the erased id never enters the audit trail again.
* **Signing an agreement the erase anonymised** is refused: 409 `customerErased` (`domain.ErrCustomerErased`).
  Nobody can answer a contract whose party is gone.
* The write and the erase serialise on the lock, so whichever commits first, the other sees it
  (`TestErase_RacesWithCreatesWithoutLeavingTheCustomer`).

**Canonical customer ids** (4.13): `domain.CanonicalCustomerID` (trim, then `erasure.CanonicalCustomerID`)
is applied on every write and every match: the stored `customer_id`, the `engagedParty.id` list
filter, the erase, the ledger ref and the confirmation. Migration `000006` rewrites existing rows and
their audit copies (and an audit `user_name` that is a uuid in another form), and leaves a
`BEFORE INSERT OR UPDATE OF customer_id` trigger `a_canonical_customer_id` on `agreements` that calls
the `IMMUTABLE` SQL function `canonical_customer_id`, so a pod of the previous release during a
rolling deploy, a seed script or manual SQL cannot store another form. A test compares the SQL function
with the Go function on one shared input list (`canonical_sql_test.go`). Known limits of a rolling deploy: a pod of the previous release looks a customer up by the id as it
arrived (`engagedParty.id` in upper case or braced), the rows are canonical now, so that list finds
nothing until the old pods are gone (writes are safe, reads are not; drain them before migrating or
keep the window short); and during it a pod of the previous release records a non-canonical uuid actor in `user_name` (the audit
trigger is not touched); the exact-match pseudonymisation then misses that one row. The safety-net trigger is bypassed by
`session_replication_role = replica` and `ALTER TABLE ... DISABLE TRIGGER`, as any trigger is. The
migration's three audit `UPDATE`s each scan `audit.logged_actions` once (no index on `table_name`);
measure that on a realistic volume before the window.

**Migrations** follow `docs/architecture/MIGRATIONS.md`: `000005` (ledger, new table, down is marked
`LOSSY`), `000006` (data rewrite: `SET LOCAL lock_timeout`, **irreversible**: deploy in a maintenance
window agreed with the owner, take a backup right before, rolling back means restoring it; the down
file only drops the trigger and functions) and `000007` (the audit function, rendered by the kit;
a test pins that the file equals the template). All three are new files after the last applied one
(`000004`).

**Redelivery after a lost confirmation** (the commit succeeded, the publish failed): the redelivered
erase finds nothing under the customer id and confirms `nothing_found`, not `erased`. Accepted and
recorded (same as product-inventory): Customer Management counts any confirmation of the service as
done, the first run's counts are not stored anywhere, and deriving the outcome from the ledger would
need a column the ledger template does not have.

**Confirmation** (4.10): `evt.privacy.customer.erased` on `privacy.events` with `{customerRef, service:
"agreement", outcome: erased | nothing_found, erasedAt, counts {agreements, audit.logged_actions}}`,
published **after the commit** (the service has no outbox) by `erasure.NewConfirmationPublisher`,
which strips the caller's identity, and again on every redelivery. If the publish fails the handler
returns the error, the message is nacked and redelivered, and the idempotent erase confirms again.
The broker connection of the publisher is `tmf-agreement-publisher`.

**Operations.** Chart 0.2.0 reads `ERASURE_REF_KEY` from the `tmf-secrets` Secret (delivered through
SOPS in the gitops repository, never created by hand); the cluster side (secret key, queue in the
RabbitMQ sync, DLQ alert, `ERASURE_EXPECTED_SERVICES`) is the task
`raise-gitops-agreement-erasure-items`. The queue is listed in `docs/ERASURE_RUNBOOK.md`.
