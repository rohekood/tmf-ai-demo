# Architecture: Credit Check Service

## Overview
Credit Check scores a customer with **deterministic rules** on the customer's **credit history**,
which it owns, and on the report of an **external credit bureau** (section 2b), and answers a command with `approved`, `declined` or `referred`. It is the Sales "Credit Check" component of the
order-to-cash scope (`docs/ANALYSIS.md` s.2.6, `docs/ANALYSIS_BROADBAND.md` s.1.1 and s.5.1; owner
answer D to Q1 on `gap-025-order-to-cash-scope`). The BFF checkout calls it before it submits an order (section 5).

It **owns the credit history** (section 2a) and the **credit exemptions** (section 2c) in its own Postgres database, `tmf_credit_check_db`, and
only ever reads them when it scores: no outbox, no writes from the check itself. The service
writes a customer's `customer_since` date, learned from the customer events (section 2a), and the
exemptions an operator grants and revokes through the admin API (section 2c). A decision is a function of the request
and the stored history, so a redelivered command is simply answered again and replicas need no
coordination. The history is Credit Check's own (owner decision on
`gap-025-credit-history-source`, 2026-12-24); the outside credit agency is a separate port, the
`Bureau`, whose only adapter today is a stand-in (section 2b); customer data (TMF629 customer-management) stays free
of risk data.

## 1. Flow

```
caller --cmd.credit.check.assess (reply-to, correlation-id)--> ex.domain.sales -> q.credit.rpc
credit-check --answer on the caller's reply-to queue--> caller

customer-management --evt.customer.created / evt.customer.updated--> customer.events -> q.credit.customer
credit-check --upsert customer_since (earliest date wins; nothing for an erased customer)--> credit_history

customer-management --evt.customer.deleted--> customer.events -> q.credit-check.customer.erasure
credit-check --erase (section 2d)--> credit_history, credit_exemptions, audit; evt.privacy.customer.erased --> privacy.events

credit-check --Bureau.Lookup(customerId, currency), deadline CREDIT_BUREAU_TIMEOUT--> credit bureau (external)

operator --POST/GET /credit-check-api/v1/exemptions (bearer token, scope credit-exemption:manage:any)--> credit-check --> credit_exemptions
```

The exchange, the queues, their dead-letter exchanges/queues and the bindings (the two customer
events are bound additively on `customer.events`, onto Credit Check's own queue `q.credit.customer`) are provisioned by
`scripts/rabbitmq/definitions.json` (pinned by `cmd/server/topology_test.go`). A command without a
reply-to or correlation id is dead-lettered (it can never be answered).

## 2. Request (`cmd.credit.check.assess`)
```json
{"customerId": "c-1", "monthlyAmount": 49.90, "currency": "EUR",
 "cartId": "cart-1", "orderId": "9f1c..."}
```
The caller says **who is asking and for how much**; it supplies no credit facts. Credit Check looks
the customer's history up itself by `customerId` (section 2a), so no caller can supply, or forge,
the facts the rules score. `customerId` is required; `monthlyAmount` must not be negative.
`currency` selects the amount thresholds the rules use (section 4, "Currency policy"); blank means
EUR. `cartId` and `orderId` are optional and never scored: they correlate the decision log line
with the checkout (`docs/ANALYSIS_BROADBAND.md` s.6.1); the BFF sends the saga id as `orderId`,
the only identifier the order has before the saga runs.

Callers: the BFF checkout pre-check (section 5) and POCV's quote handover
(`services/pocv`, `StartSagaFromQuote`). Both send exactly the five fields above. A caller from
before this change that still sends `tenureMonths`, `defaultsLast24Months` or `arrearsAmount` has
them **ignored**, never trusted (an old client cannot improve a record).

## 2a. Credit history (`credit_history`, migration `000001_init_schema`)
One row per customer, `customer_id` the key:

| Column | Meaning | Rule input |
|--------|---------|------------|
| `customer_since` (nullable) | where the customer's tenure counts from | tenure = whole months from it to now; NULL or in the future = 0 |
| `defaults_last_24_months` (>= 0) | missed-payment defaults in the last 24 months | `PRIOR_DEFAULTS` |
| `arrears_amount` (>= 0, NUMERIC(14,2)) | overdue balance, in the currency of the customer's market | `ARREARS` |

* **No row is a clean record**: no defaults, no arrears, tenure 0 (a new customer scores 550 and is
  approved). A customer needs a row only to carry a bad or a long record.
* **Own history and bureau are two sources** (section 2b): tenure comes from this store only; where
  both know defaults or arrears, the worse figure counts.
* **A store that cannot be read is an error, never a clean record**: the caller gets the `internal`
  envelope (below), the BFF answers 502 and POCV retries the handover (fail closed).
* **Tenure comes from the store** (`customer_since`, the age of the credit file, as an agency
  reports it), not from a lookup in customer-management: Credit Check calls no other service when
  it scores, and the history stays one record in one place. The BFF used to derive it from the
  customer's `validForStart`; that lookup is gone and the caller sends no facts.
* **`customer_since` is learned from the customer events.** Credit Check consumes
  `evt.customer.created` and `evt.customer.updated` from `customer.events` (own queue
  `q.credit.customer` with a dead-letter queue, supervised, counted in `/readyz` and `/healthz`
  through `ConsumersHealthy`) and upserts `customer_since = validForStart`, or `createdAt` when
  that is absent or the zero time. **The earliest date wins** and the upsert changes nothing when
  the date would not move (idempotent: a redelivery or reordering writes and audits nothing), so a
  date seeded by the operator is never overwritten by an event, and defaults and arrears are never
  touched. An event that can never be applied (not JSON, a bad date, no id) is dead-lettered; one
  with no date is skipped; a storage failure is redelivered. A new customer therefore has a row,
  with a tenure of 0, from the moment it is created. An erased customer is skipped (section 2d).
* **Customers that existed before this was deployed** have no row until Customer Management
  publishes an event for them. Either wait for their next `evt.customer.updated` (every update
  backfills that customer), or backfill by hand: one-off, with
  `scripts/seed/seed-credit-history.sh <customerId> --since <the customer's validForStart>` (a
  new row gets no defaults and no arrears; on an existing row an option you leave out keeps its
  stored value, so it never resets the other facts), or in bulk by republishing the customers' events. Until then such a customer is scored with
  tenure 0 (a customer older than 12 months is missing the +30 / +60 bonus).
* **Arrears carry no currency**: the amount is scored against the thresholds of the request's
  currency (section 4). A customer belongs to one market; the store makes no conversion.
* **Who writes it**: the customer events (only `customer_since`, above) and the platform operator, with
  `scripts/seed/seed-credit-history.sh <customerId> --defaults N --arrears X --since DATE` (an
  upsert through psql; every option is optional: a new row gets 0 defaults, 0 arrears and an
  unknown tenure, an existing row keeps the value of each option left out, and a given option
  replaces the stored one, so `--arrears 150` alone leaves defaults and the date alone). **There is no public write path**: no HTTP endpoint and no RabbitMQ command
  writes it, because the platform has no authenticated owner/admin role for it yet (GAP-010,
  `gap-010-backend-scope-enforcement`); an owner-only write API is the follow-up
  `gap-025-credit-history-admin-api`. Writes are audited like every table (`audit.logged_actions`,
  migration `000002_add_audit`).

## 2d. Erasure (`evt.customer.deleted`, migrations `000004` to `000016`)
Credit Check consumes `evt.customer.deleted` (`customer.events`) from its **own durable queue
`q.credit-check.customer.erasure`** (dead-letter exchange `q.credit-check.customer.erasure.dlx`, DLQ `.dlq`, all in
`scripts/rabbitmq/definitions.json`, pinned by `cmd/server/topology_test.go`) and erases the customer
as `docs/architecture/PERSONAL_DATA.md` section 4 says. A malformed body (not `{"id": <string of 1 to 255 characters>}`)
is dead-lettered without retries; a database or broker failure is retried; the message is acknowledged only after the commit.

**One local transaction** (`repository.erasureRepo.EraseCustomer`, run as `system.credit-check`, under the per-customer
advisory lock that late writes take too):

1. every `credit_exemptions` row of the customer is deleted, revoked and expired ones too (no legal duty, and the free-text
   `reason` may name the person);
2. `credit_history` is **deleted unless there are open arrears (`arrears_amount` above zero) or a recent default
   (`defaults_last_24_months` above zero)** (owner decision 2026-12-28). A row that is kept stays **under the customer id**,
   is **restricted to debt recovery and fraud checks**: `erasure_requested_at` is set (migration `000005`), `customer_since`
   is cleared (the tenure date is not needed), and it is never updated from `evt.customer.created|updated` again. A credit
   check (section 3) still reads it, since refusing credit to a customer in arrears is exactly the debt-recovery and
   fraud purpose. A second delivery keeps the first `erasure_requested_at`, so the retention clock is not restarted;
3. the audit rows of both tables are redacted in place (`audit.redact_subject`, migration `000006`, whitelist in
   `erase_test.go`: `customer_since`, `reason`, `granted_by` and `revoked_by` are never kept);
4. the customer is written to the tombstone ledger `erased_customers` (migration `000004`, `customer_ref` = HMAC of the id with
   `ERASURE_REF_KEY`) together with the outcome of this first erase (`outcome`, migration `000012`). The service has no outbox,
   so there is nothing to scrub.

**Actor pseudonymisation is adopted** (`PseudonymiseActor`, owner decision 2026-12-29, migration `000011`, a new file because
`000006` is applied; its down restores `000006`'s body; `TestMigration000011_IsTheKitsTemplateWithTheOptIn`). An audit row whose
`user_name` equals the erased customer id (exact, case-sensitive; the id is canonical, as `audituser.FromContext` writes it) gets the
tombstone id as `user_name`, also a row about another customer (it keeps its data and loses only the actor and the statement
text); an operator subject and `system.credit-check` are kept. No code path writes a customer id as actor today: the customer events
write as the system user (no `app.current_user`), the erase and the retention job as `system.credit-check`, the exemption admin API
as the operator's token subject. So this is by construction and for whatever writes a customer id as actor later; the test forges
such rows with the setting the audit trigger reads (`TestErase_PseudonymisesTheCustomersOwnActorName`). A row changed with
`session_replication_role = replica` or with the audit trigger disabled carries whatever the session set and is not covered.

The confirmation `evt.privacy.customer.erased` (`docs/interfaces/customer-erasure.json`) is published after the commit and on
every redelivery: outcome **`retained`** when a history row is kept, **`erased`** when something was deleted, **`nothing_found`**
otherwise; counts `credit_history`, `credit_history_kept`, `credit_exemptions`, `audit.logged_actions`. **A redelivery reports the
first outcome**: the outcome is written to the ledger row by the first erase and read back, under the per-customer lock, by every
later one (`TestErase_RedeliveryReportsTheFirstOutcomeFromTheLedger`, `TestEraseCustomer_RedeliveryAfterALostConfirmationReportsTheFirstOutcome`).
So a confirmation lost after the commit (commit succeeded, publish failed, message redelivered) is published with `erased` or
`retained`, not `nothing_found` because the redelivery itself deleted nothing; `retained` also survives the retention job deleting the
kept row. The counts are those of the run that publishes. A ledger row written before `000012` has no outcome: its redelivery
derives the outcome from the run and does not write it back (a guess would become the record). The ledger insert is the service's
own statement (the kit's `LedgerInsertSQL` has no outcome column); it keeps the kit's `ON CONFLICT DO NOTHING`.

**Late writes never recreate data** (PERSONAL_DATA.md 4.5): `RecordCustomerSince` (the `evt.customer.created|updated` handler's
store) takes the lock and checks the ledger first and writes nothing for an erased customer (the row itself also refuses an
update once restricted, so a pruned ledger entry cannot reopen it); granting an exemption to an erased customer is refused
(`domain.ErrCustomerErased`, HTTP 409 on the admin API). The operator script `scripts/seed/seed-credit-history.sh` writes
with psql and cannot see the ledger (it holds an HMAC, not the id): do not seed an erased customer.

**Canonical customer id** (migration `000007_canonical_customer_id`; PERSONAL_DATA.md 4.13). The ledger ref and the
confirmation use the canonical form of a uuid id (`erasure.CanonicalCustomerID`: lower case, hyphenated), and the id columns
here are `varchar`, so the service stores and matches **only that form** (`domain.CanonicalCustomerID`: trimmed, and a uuid
canonicalised; an id that is not a uuid is only trimmed): exemption grant, list and lookup, `RecordCustomerSince`, the history
lookup of a credit check, the stand-in exemption list, the erase and the audit redaction. Otherwise an erase by the lower-case
id would leave the rows written under an upper-case one while the ledger says erased. The migration rewrites the rows and the
audit copies written before (`credit_exemptions`, `credit_history` and `audit.logged_actions`, with the audit trigger off during
the rewrite so it does not copy the old id again). Two `credit_history` rows that differ only in the form of the id are **merged**
into one under the canonical id, keeping the most restrictive facts: the highest `defaults_last_24_months` and `arrears_amount`,
the earliest `customer_since`, the earliest `erasure_requested_at` (a restricted row stays restricted, without a tenure date, and
its retention clock is not restarted), the earliest `created_at`. The statements are idempotent.

*Permanent safety net.* The migration also creates the `IMMUTABLE` function `canonical_customer_id(text)` and a `BEFORE INSERT OR
UPDATE OF customer_id` trigger (`a_canonical_customer_id`) on `credit_history` and `credit_exemptions` that sets `NEW.customer_id` to
it. So no writer can store another form: not a pod of the previous release during a rolling deploy, not the psql seed script, not
a person. A `BEFORE` trigger runs before the `ON CONFLICT` arbiter, so an old pod's upsert of an upper-case id merges into the
canonical row, and the `AFTER` audit trigger copies the canonical id. The SQL function agrees exactly with
`domain.CanonicalCustomerID` (`strings.TrimSpace` + `erasure.CanonicalCustomerID`: hyphenated, 32 hex, `{hyphenated}` and a
case-insensitive `urn:uuid:<hyphenated>` only; migration `000008` dropped the odd 36+2 byte form that google/uuid `Parse` takes, any byte
before and after a uuid; the Unicode white space of `TrimSpace`), proved on a shared list of inputs plus
a deterministic set of mutations (`TestCanonicalCustomerID_SQLAgreesWithGo`); a raw upper-case insert and upsert followed by an
erase leave nothing (`TestCanonicalTrigger_RawWritesAreCanonicalAndErasedWholly`).

*Trigger function search_path pin (migrations `000009`, `000010`).* `canonicalise_customer_id()` pins `pg_catalog`, the schema
`canonical_customer_id` lives in (read from the catalog at migration time) and `pg_temp`, so a same-named function elsewhere is never
called. `000009` looked the schema up by name alone; `000010` (a new file, as `000009` was already merged) resolves the `(text)`
signature with `to_regprocedure`, so an overload with another signature in a second schema on the search_path is not taken for it,
and raises `canonical_customer_id(text) is not visible on the search_path` when the function is missing
(`TestMigration000010_IgnoresAnOverloadInAnotherSchema`, `TestMigration000010_MissingFunctionIsAClearError`).

*Deploying 000007 (MIGRATIONS.md s.3).* The file sets `SET LOCAL lock_timeout = '5s'`. The merge of rows is **irreversible**:
take a backup right before the deploy ([BACKUP_RESTORE.md](../../../docs/BACKUP_RESTORE.md)), deploy in a maintenance window
agreed with the owner, and note that **rollback means restore** from that backup. The down file is a deliberate no-op for the
data (the old forms of the ids and the merged rows are not kept; the canonical ids are valid for the previous release); it only
drops the trigger and the functions so a developer's database can walk down and up again.

*Cost of 000007 (measured, not changeable: the file is applied).* The rewrite of the audit copies is two sequential scans of
`audit.logged_actions` with a function call per row, in the one transaction that also holds the locks of the data tables (the audit
trigger is disabled for it, which takes a `SHARE ROW EXCLUSIVE` lock on both tables), so writes to them wait for the whole run
(`lock_timeout` bounds only the wait to get the locks, not the run). Measured on PostgreSQL 15 in a container with 300 000 upper-case
`credit_history` ids and 600 000 audit rows (all rewritten): **51 s**. Linear in the audit table, so **size `audit.logged_actions`
before the window** (`SELECT count(*) FROM audit.logged_actions WHERE table_name IN ('credit_history', 'credit_exemptions')`) and plan
about 1 minute per 600 000 such rows. An index cannot help a migration that has already shipped, and batching it would mean a new
design of a file that runs once, so it stays one transaction in the window; what remains open is the cost of every later erase:
`audit.redact_subject` (a kit function) scans the whole audit table too, 2.9 s for a call that matches nothing over 600 000 rows, inside
the erase transaction. That is a kit-wide design question (an index rendered by `AuditRedactMigration`, in `pkg/`), moved to task
`real-gdpr-erasure-audit-redact-scan-cost`.

*Indexed audit lookup (migrations `000013` to `000016`, task `real-gdpr-erasure-audit-redact-index-credit-check`).* The kit's
opt-in indexed lookup is adopted: `000013` and `000014` create `audit.audit_redact_original_customer_id` and
`audit.audit_redact_new_customer_id` (expression indexes on `original_data ->> 'customer_id'` and `new_data ->> 'customer_id'`),
`000015` creates `audit.audit_redact_user_name` (the actor is pseudonymised), each a single `CREATE INDEX CONCURRENTLY` file (no
transaction, no `lock_timeout`, MIGRATIONS.md section 3), and `000016` re-renders `audit.redact_subject` with `IndexedLookup` (the kit
measured 13 to 24 ms instead of 4 to 6 s over 1 000 000 audit rows). The files are the kit's rendering
(`TestMigrations000013To000016AreTheKitsIndexedLookup`); the erase redacts the same rows with and without them
(`TestMigrations000013To000016_IndexesAreValidAndEraseRedactsTheSameRows`). Rolling back past the function migration needs nothing:
the older function works with the indexes in place, and the index downs only drop indexes (no data lost). A build that fails leaves an
`INVALID` index that `IF NOT EXISTS` skips: drop it by hand (`DROP INDEX CONCURRENTLY audit.<name>`) and rerun. The indexes grow the
audit table's write cost slightly (three more index entries per audited row).

*Rolling deploy window (000007).* Writes are safe: a pod of the previous release that writes an id in another form (upper case, braced,
`urn:uuid:`) is canonicalised by the trigger. **Reads are not**: that pod looks a customer up by the id as it arrived, the rows are now
canonical, so the lookup finds nothing, and its credit check treats the customer as a clean record (no defaults, no arrears) and its
exemption lookup finds no exemption, until the last old pod is gone. Either **drain the old pods before migrating** (preferred: scale
the release to zero, migrate, start the new one) or accept the window and keep it inside the maintenance window the migration
already needs; do not migrate while the old release takes credit checks for customers with arrears. The safety-net trigger is a plain
row trigger: `session_replication_role = replica` and `ALTER TABLE ... DISABLE TRIGGER` bypass it (as they bypass the audit trigger), so
a restore or a bulk load run that way must canonicalise the ids itself; migration `000008` fails if a junk-wrapped id is found.

*Trigger function and schema (000009, 000010).* The trigger function's first version called `public.canonical_customer_id`; a
deployment whose application schema is not `public` would have failed every write. `000009` and `000010` replaced it by an
unqualified call resolved by the function's own pinned `search_path`, tested with an application schema `app`
(`TestMigration000009_NonPublicApplicationSchema`).

**Several replicas run the retention job** (`usecase.PurgeRestricted` runs in every replica, a ticker from process start; no
advisory lock, decided: the job is idempotent and a lock would add a way to skip a run if its holder dies mid-run). That is harmless without a lock:
the purge is one `DELETE ... RETURNING` in a transaction, a concurrent `DELETE` waits for the row locks of the first and then
finds the rows gone, so each row is deleted and its audit rows redacted by exactly one replica and no run fails
(`TestPurgeRestricted_ConcurrentReplicasDeleteEachRowOnce`); `audit.redact_subject` is idempotent.

**Retention of a kept row.** A job in the service (`usecase.PurgeRestricted`, runs at start and then every
`CREDIT_RETENTION_INTERVAL`, default 1h, at least 1m) deletes a restricted row when **nothing justifies it any more** (no open arrears
and no recent default: the operator settled it) **or `CREDIT_RESTRICTED_RETENTION_MONTHS` after the erasure request** (default
24, 1 to 120). Both are the owner's "recommendation, no decided value", so they are configuration (chart
`restrictedRetention.months`, `restrictedRetention.interval`). A default alone is held for the period; arrears are held until settled
but not past it. The delete's own audit rows are redacted in the same transaction.

## 2b. The credit bureau (`ports.Bureau`, `docs/interfaces/external/credit-bureau.md`)
The outside credit agency is external, behind the port `Bureau.Lookup(ctx, {customerId, currency})`
returning the defaults and the arrears (in the request's currency, validated) the agency reports.
The provider contract, the error mapping and the contract test (`internal/core/ports/bureaucontract`)
are in that document. In short:

* **Asked only for a request that is scored**: an invalid request, a currency without limits and
  an exempt customer are settled before any lookup (`Policy.Scored`), so an exempt customer is
  untouched by a bureau outage and an exempt customer in a currency without limits is still refused.
* **Adapter by config**: `CREDIT_BUREAU_PROVIDER` (unset: `standin`, the only known value; anything
  else is refused). The stand-in (`internal/adapter/bureau/standin`) answers from the own history
  table, which is what the service did before. With `APP_ENV=production` (or `prod`) the start is
  refused unless `CREDIT_BUREAU_ALLOW_STANDIN=true` (a warning is logged); the stand-in's test
  settings (`CREDIT_BUREAU_STANDIN_UNAVAILABLE_IDS`, `_SLOW_IDS`, `_DELAY`) are refused in
  production even with the override. These checks run before the database and the broker open.
* **Outage or timeout is a referral, never an approval** (`CREDIT_BUREAU_TIMEOUT`, default 3 s, at most 8 s so the BFF's 10 s wait still gets the answer; an
  adapter error, a timeout or a report that fails validation all count). The facts the platform
  holds itself are scored; a decline stands, anything else becomes `referred` with the reason
  `BUREAU_UNAVAILABLE` added. The BFF and POCV already hold a referred order (TMF622 `held`); the
  owner's review rule (remind after about 4 working hours, reject automatically after about 3 days
  with "review expired") belongs to that hold and is the open task
  `gap-025-credit-referral-review-sla`. Only the caller giving up is an error. Why a referral and not
  a refusal: an outage is not the customer's fault, and a refusal would bounce every order for its length.

## 2c. Credit exemptions (`credit_exemptions`, migration `000003_credit_exemptions`)
An **exemption** approves one customer without scoring. It is **data an operator manages through
the admin API**, not configuration: each row has the customer id, a **currency** (an ISO 4217 code,
or `ALL`), a **reason** (required, at most 500 characters), who granted it (`granted_by`, always the
caller's token subject, never a field of the body), a **validity window** (`valid_from` inclusive,
`valid_until` exclusive or none) and, once withdrawn, `revoked_at` / `revoked_by`. A revoked or
expired exemption stays in the table as the record of who exempted whom and why; it is never
honoured again. The table has the audit trigger of the platform (`audit.logged_actions`), and
every write runs in a transaction that sets `app.current_user` to the operator's token subject
(`docs/architecture/API_AUTH.md`: the audit user is the token's `sub`), so the audit row names the
operator, never the database login. `customer_id` is personal data
(`docs/architecture/PERSONAL_DATA.md`, section 3.4).

**How the check uses it** (`usecase.AssessCredit`, `domain.Exemption.Covers`): after the request is
validated and its currency is known to have limits, and unless the customer is on the stand-in
list below, the use case reads the customer's non-revoked exemptions on every scored request (no
cache: a grant or a revocation shows in the next decision). An exemption applies when it is the
customer's, `valid_from <= now < valid_until`, and its currency is the request's currency
(blank is EUR) or `ALL`. Then the customer is approved without scoring (score 0, reason
`EXEMPT_CUSTOMER`) and neither the history nor the bureau is asked. Otherwise the customer is
scored as usual. Rules the exemption never overrides:
* **a currency without configured limits is still refused** (`unsupported_currency`), exempt or
  not (owner decision): the currency is checked before the exemptions are read;
* an invalid request is refused first;
* an **exemption store that cannot be read is an error** (the caller fails closed), never "not
  exempt" and never "exempt".

**Admin API** (served on the probe port, `HTTP_PORT`; contract `docs/interfaces/credit-check.json`).
Every route needs a bearer token (`pkg/apiauth`: 401 without a valid one, also for an unknown path)
carrying the scope **`credit-exemption:manage:any`** (403 `insufficient_scope` otherwise; there is
no customer-level scope, a customer never reads or changes an exemption):

| Route | Does |
|-------|------|
| `GET /credit-check-api/v1/exemptions[?customerId=&status=&limit=&offset=]` | lists one page, newest first, revoked and expired ones included unless `status` (`active`, `scheduled`, `expired`, `revoked`) filters them, each with its `status`; `limit` is 1..500 (default 50 when omitted; an explicit 0 is a 400), `offset` skips that many; `X-Total-Count` is every exemption matching `customerId` and `status` (counted by the same filter as the page, so an offset beyond it gives an empty page and the full count) and `X-Result-Count` the size of this page, as service-inventory does (the body stays a plain array); a page shorter than `limit` is the last; 400 for an unknown status or a bad number |
| `POST /credit-check-api/v1/exemptions` | grants `{customerId, currency?, reason, validFrom?, validUntil?}` (currency defaults to `ALL`, `validFrom` to now, no end); 201 with `Location`; 400 for an invalid body (unknown fields refused, `validUntil` must be after `validFrom` and in the future) |
| `POST /credit-check-api/v1/exemptions/{id}/revoke` | withdraws it; 200; revoking again changes nothing (the first revocation is kept); 404 for an unknown id |

Authentication is configured with `AUTH_ISSUER_URL` and `AUTH_AUDIENCE`, **required**: the service
does not start without them, so the admin API is never served unauthenticated (a plain-http
issuer, the dev-auth one, is refused in Kubernetes and with `APP_ENV=production`). Operators
reach it from inside the cluster only (`service.enabled` and a network-policy ingress peer in the
chart; nothing in the platform calls it).

**Stand-in list** (`CREDIT_EXEMPT_CUSTOMER_IDS`, chart `exemptCustomerIds`): kept only as a
**test and staging stand-in**, the pattern of the bureau stand-in (section 2b). It approves the
listed customers in every currency that has limits, without a window, reason or audit trail, so
with `APP_ENV=production` (or `prod`) a non-empty list **stops the start** (no override flag: the
admin API is the production way). Nothing seeds exemptions (`scripts/seed/seed-credit-history.sh`
writes history only).

## 3. Answer
```json
{"customerId": "c-1", "decision": "approved", "score": 610,
 "reasons": ["TENURE_24M"], "ruleSet": "rules-v1"}
```
An invalid request gets the standard envelope instead of a decision, so the caller never waits for
its RPC timeout: `{"error": "...", "code": "invalid_request"}` (`internal` for anything else; the
raw error is logged, never sent). A currency without configured thresholds gets
`{"error": "unsupported currency: USD", "code": "unsupported_currency"}`: a policy refusal, not a
malformed request. `reasons` lists the rules that applied, as stable codes (`BUREAU_UNAVAILABLE` is not a rule: it marks a
referral made because the bureau gave no answer). `ruleSet`
names the rules version so a logged decision can be traced to the rules in force; bump it when a
weight or threshold changes.

## 4. Rules (`internal/core/domain/credit.go`, rules-v1)
Score = 550 (base) + adjustments:

| Rule | Adjustment | Reason code |
|------|------------|-------------|
| Tenure of 12 to 23 months | +30 | `TENURE_12M` |
| Tenure of 24 months or more | +60 | `TENURE_24M` |
| Defaults in the last 24 months | -120 each, at most 3 counted | `PRIOR_DEFAULTS` |
| Arrears above 0 and under 100 | -60 | `ARREARS` |
| Arrears of 100 or more | -150 | `ARREARS` |
| Monthly amount above 250 | -60 | `HIGH_MONTHLY_COMMITMENT` |

* Every weight is a multiple of 30 and the base is 550, so scores move in steps of 30: a score of
  549 or 399 is unreachable. The thresholds are only ever met exactly (550 approved, 400 referred)
  or missed by a whole step (490 referred, 370 declined); the tests pin both boundaries.
* **Approved** at a score of 550 or more, **referred** from 400 to 549, **declined** below 400.
* **Hard decline**: arrears of 500 or more are declined whatever the score
  (`ARREARS_LIMIT_EXCEEDED`).
* **Exempt customers** (an active exemption of section 2c, or the stand-in list
  `CREDIT_EXEMPT_CUSTOMER_IDS`; the broadband analysis's `SKIP_CREDIT_CHECK`, for example VIP
  customers) are approved without scoring: score 0, reason `EXEMPT_CUSTOMER`.
* A new customer with a clean record scores 550 and is approved; one default of a long-standing
  customer is referred; two defaults are declined.

### Currency policy (`gap-025-credit-currency-policy`)
The score weights are currency-free; three **amounts** are money and are therefore per currency
(`domain.Limits`): the arrears amount from which the large penalty applies (EUR 100), the arrears
hard limit (EUR 500) and the monthly amount above which the high-commitment penalty applies
(EUR 250). The owner chose **per-currency thresholds, an explicit policy per market, no
exchange-rate conversion** (the platform has no rate source): a currency with no thresholds is
refused (`unsupported_currency`), never scored on another currency's scale.

Configuration, `CREDIT_CURRENCY_LIMITS` (chart value `currencyLimits`), a JSON object keyed by ISO
4217 code; unset is EUR only, exactly as before, so existing deployments are unchanged:
```json
{"GBP": {"arrearsLargeFrom": 85, "arrearsHardLimit": 430, "highCommitmentFrom": 215}}
```
EUR always has the defaults above and may be listed to override them. Every limit must be positive
and `arrearsLargeFrom` under `arrearsHardLimit`; an invalid value stops the service at startup.
Codes are matched case-insensitively. Boundaries are the same as EUR's in each currency (arrears
at the limit weigh the large penalty / decline; an amount equal to the commitment limit is not
high). An exempt customer is not scored, but a currency without thresholds is still refused: the
market has no credit policy, whoever asks (an exemption for `ALL` currencies does not change that). Changing a limit changes decisions, so bump `RuleSet`
when the EUR defaults change; configured limits are the operator's policy and are not part of it.

## 5. How the result reaches checkout (delivered by `gap-025-credit-check-checkout-precheck`)
**A pre-check, not a saga step.** The BFF's checkout endpoint (`POST /api/orders/checkout`,
`services/self-service/bff/internal/transport/http/credit_precheck.go`) reads the cart, asks Credit
Check (customer id, amount, currency) and publishes `cmd.order.checkout.submit` when the answer is `approved` or `referred`
(a referral is carried in the command and the saga holds the order, below):

| Answer | Checkout response |
|--------|-------------------|
| `approved` | proceeds: 202 and the saga command is published |
| `declined` | 422, `{"error": "Credit check declined (REASONS).", "decision", "reasons", "correlationId"}` |
| `referred` | proceeds: 202 and the saga command is published with `creditReferral {reasons}`; the saga starts with the order **held** until an operator approves or rejects it (`gap-025-credit-referral-review`, `docs/design/04_order_capture_saga.md` s.7; review with `scripts/review-held-order.sh`) |
| no answer in 10 s | 504, nothing published (**fail closed**) |
| error envelope, unreadable or unknown answer | 502, nothing published |
| cart in a currency without thresholds | 422, code `CREDIT_CURRENCY_UNSUPPORTED`, "Credit check is not available for orders in USD yet, so this order cannot be placed." (Credit Check answered `unsupported_currency`; nothing published) |
| cart in another configured currency | scored on that currency's thresholds, like EUR |

Before the pre-check (and whether or not it is on) the checkout refuses a request without
`customerId` (400) and a cart whose customer is missing or not the requester (422, code
`CART_HAS_NO_CUSTOMER` / `CART_OF_OTHER_CUSTOMER`), so no order is ownerless
(`services/self-service/docs/ANALYSIS_ORDERING.md` s.3.9).

Fail closed because a missing answer must not let an unscored order reach the saga, and the
customer can simply retry. The cost is that checkout needs Credit Check to be deployed and up.

**Rollout switch: `CREDIT_PRECHECK_ENABLED` (BFF), on by default.** Owner decision 2026-12-28
(`real-credit-exemption-and-precheck-config`, "On by default"; the recommendation to keep it off until
ready was declined): the pre-check is on in code (unset means `true`), in the `bff` chart
(`env.creditPrecheckEnabled: true`) and in `docker-compose.yml`. The `tmf-platform` umbrella pairs it with
credit-check: it sets `bff.env.creditPrecheckEnabled: false` next to `credit-check.enabled: false`, so a default
umbrella install never has a pre-check without a Credit Check (see the umbrella note below). On, an `approved` checkout goes on, a
`referred` one is held for a person and a `declined` one is refused (`422`), so customers with a poor
history are refused or held at checkout. `false` is an explicit per-environment override: the checkout is
then as before the pre-check (no cart, customer or credit RPC, `customerId` optional). An unparsable
value stops the BFF at startup.

**Failure behaviour: fail closed.** When Credit Check is unreachable, times out (10 s) or answers an
error or an unreadable reply, the BFF refuses the checkout (`504` / `502`) and publishes nothing; the
customer can retry. There is no fail-open path.

**Production prerequisites, because the default is on.** In an environment that keeps the default,
checkout does not work (every checkout is a `504`) until all of these hold:
1. the `credit-check` chart is enabled (it is `enabled: false` in the `tmf-platform` umbrella, where the
   pre-check is paired off: set `credit-check.enabled=true` **and** `bff.env.creditPrecheckEnabled=true`
   together) with its
   database, the `CREDIT_CHECK_DB_URL` secret key, the `ex.domain.sales` exchange and the `q.credit.rpc`
   bindings (tmf-gitops: `raise-gitops-credit-check-deployment-items`,
   `raise-gitops-credit-check-history-database`);
2. a **real bureau adapter** is configured (`CREDIT_BUREAU_PROVIDER`, section 2b), or the stand-in is
   explicitly accepted with `CREDIT_BUREAU_ALLOW_STANDIN=true` (chart `env.bureauAllowStandin`): with
   `APP_ENV=production` credit-check refuses to start on the stand-in without that flag, and no real
   adapter exists yet, so today production needs the override, which scores only the platform's own
   history (empty for a new customer);
3. exemptions (section 2c) are loaded for customers that must never be blocked, and the referral review
   is staffed.
Until then an environment on the standalone `bff` chart must set `env.creditPrecheckEnabled=false`
explicitly; the umbrella already does. Turning the pre-check off with credit-check on is a valid explicit
opt-out. `scripts/check-helm-charts.sh` renders the umbrella with defaults and with credit-check on and
fails when the BFF has the pre-check on while no credit-check workload is rendered. Because every main
release auto-deploys the BFF image (Flux semver policy), upgrading a cluster that does not meet 1 and 2
turns its checkout off: do not release this to a cluster before they hold, or pin the override first.
Local compose is unaffected: it runs credit-check with the stand-in bureau and seeded history, so a
clean customer completes checkout (`scripts/seed/seed-credit-history.sh` drives the other outcomes).

The request: the monthly amount and currency are the cart's total (`query.cart.get`, an unpriced
cart is 0 EUR; any other currency is sent as the cart has it); the customer id is the caller's.
The BFF reads no customer and builds no credit facts: the old `creditDefaultsLast24Months` and
`creditArrearsAmount` customer characteristics are no longer read (they are not removed from
customer-management, where they were free-form characteristics nobody validated; they now have no
effect). Credit history lives in Credit Check's store (section 2a).

**Demo flow.** A customer with no history row (a fresh demo customer) scores 550 and is approved, but
a cart total above 250 EUR adds the high-commitment penalty (550 - 60 = 490) and is `referred` (the order is
held and the checkout page says it is under review). The seeded catalog (`scripts/seed/seed-catalog.sh`) has one offering, Fiber Internet
1000 at 49.90 EUR per month, so a typical demo cart (one to five units, up to 249.50 EUR) is approved;
only six or more units trip the referral. To drive the other outcomes, seed the customer's history:

```
scripts/seed/seed-credit-history.sh <customerId> --defaults 2          # declined (PRIOR_DEFAULTS)
scripts/seed/seed-credit-history.sh <customerId> --arrears 100         # referred (ARREARS)
scripts/seed/seed-credit-history.sh <customerId> --since 2020-01-01    # approved, tenure 24M+
```
The history is read on every request, so the next checkout sees it. POCV's quote handover is scored
on the same record (it used to send zero facts and so scored every quote as a clean new customer).

Why not a saga step: the owner decision on Q1 keeps the saga at three steps (reserve resource,
authorize payment, create order); a credit step would add a state, a timeout and a compensation
for an outcome that is a business rule known before any resource is reserved. The pre-check stays out of the saga
for `approved` and `declined`. A `referred` answer is the exception (owner decision 2026-12-24, the TMF622 way): a human review
is asynchronous, so the saga gets a `ORDER_HOLD` step and a `HELD` status, Order Management stores the order `held`, and the review
resumes or rejects it (`docs/design/04_order_capture_saga.md` s.7). Credit Check itself stores no review case: the order is the case.

## 6. Operations
* Config: `DB_URL` (required, the credit-history and exemption stores; chart secret key `CREDIT_CHECK_DB_URL`),
  `RABBITMQ_URL`, `ERASURE_REF_KEY` (required unless `APP_ENV` is dev, development, test or local; section 2d; chart `env.erasure`),
  `CREDIT_RESTRICTED_RETENTION_MONTHS`, `CREDIT_RETENTION_INTERVAL` (section 2d; chart `restrictedRetention`), `HTTP_PORT` (probe server and admin API, default 8080), `AUTH_ISSUER_URL` and
  `AUTH_AUDIENCE` (required, the admin API's tokens; chart `env.authIssuerUrl`, `env.authAudience`), `APP_ENV`, `CREDIT_BUREAU_PROVIDER`,
  `CREDIT_BUREAU_ALLOW_STANDIN`, `CREDIT_BUREAU_TIMEOUT` and the stand-in's test settings (section 2b; chart
  `env.appEnv`, `env.bureauProvider`, `env.bureauAllowStandin`, `env.bureauTimeout`), `CREDIT_EXEMPT_CUSTOMER_IDS`
  (comma-separated stand-in, refused in production, section 2c), `CREDIT_CURRENCY_LIMITS`, and the shared pool variables `DB_MAX_OPEN_CONNS`
  and friends (`docs/architecture/POSTGRES_STANDARDS.md` s.4; chart `dbPool.*`). Migrations run at
  startup (`internal/infrastructure/postgres/migrations`, copied into the image).
* Admin API: section 2c, `/credit-check-api/`, scope `credit-exemption:manage:any`. Grant and revoke are
  logged (`credit exemption granted` / `revoked`: id, customer, grantor) next to the audit rows.
* Probes: `/healthz` (liveness), `/readyz` and `/health` (the database, the broker connection and that both consumers still consume).
* Logging: structured JSON (`log/slog`). Each decision is logged (`credit check assessed`: customer, cart and order ids,
  decision, score, reasons, rule set); the history rows themselves are audited in the database.
* Chart: `releases/charts/credit-check`, disabled by default in the `tmf-platform` umbrella; the BFF
  switch that makes checkout depend on it is `bff.env.creditPrecheckEnabled` (default true in the bff chart, false in the umbrella until credit-check is enabled with it, section 5). Cluster
  deployment items (the `ex.domain.sales` exchange and `q.credit.rpc` bindings, and now the
  database and the `CREDIT_CHECK_DB_URL` secret key) belong to tmf-gitops
  (`raise-gitops-credit-check-deployment-items`, `raise-gitops-credit-check-history-database`).
* Known limits of this slice: rules are fixed in code (a rule-set change is a release),
  no real bureau adapter exists yet (the stand-in only), persisted decision history and Prometheus metrics are not built (the referral review lives in Order Management and the saga, not here), and the
  credit history has no write API yet (exemptions have one, section 2c). The admin API has no
  expiry sweep: an expired exemption simply stops matching.
