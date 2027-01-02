# Personal data: inventory and erasure contract

Task `real-gdpr-erasure-contract`. This document is the single place that says **where personal data
lives** in the platform and **what every service must do when `evt.customer.deleted` is
published**. It changes no code: the work it defines is split into per-service tasks (section 5).

Evidence base: `origin/main` at `f2ecae83` (outbox facts: `fb9db945`), read from the migrations and the code, not from memory.
Code facts were read at `f2ecae83` and the outbox facts re-read after #801 (outbox pruning in the remaining services) merged as `fb9db945`. #800 (payment method tokenization; adds `saga_instances.payment_method_token` in POCV) was still open and is **not** in the inventory unless marked. Where a statement depends on #800, it says so.

**What is decided and what is a recommendation.** Rules about *mechanism* (what an erase does,
idempotency, ordering) are decided by this document. On 2026-12-28 the owner answered the three open
questions (section 6): the deployment is treated as **EU / GDPR**, the recommended legal periods
(7 years, 13 months, 30 days, ledger, 72 hours) are **decided**, Credit Check keeps a history only
while there are open arrears or recent defaults, and an erasure **requests deletion at the external
providers by default**. The erasure journal is a versioned write-once bucket next to the off-host
backups (4.11); PITR is not required. Two figures the owner did not fix (what counts as a "recent" default and how
long a kept credit row is held) remain labelled **(recommendation)**. Nothing is open.

Related: [POSTGRES_STANDARDS.md](POSTGRES_STANDARDS.md) (audit and outbox rules),
[../BACKUP_RESTORE.md](../BACKUP_RESTORE.md), [../interfaces/customer-erasure.json](../interfaces/customer-erasure.json)
(the two event shapes), [../interfaces/external/README.md](../interfaces/external/README.md) (external
systems).

## 1. Scope and reading guide

* "Personal data" is any data relating to an identified or identifiable person (the customer, a
  person related to a customer, a person who only qualified an address). An opaque id such as a
  `customer_id` is **pseudonymous data**: personal while anything in the platform, or a backup, can
  still map it to a person. That is why this contract also covers tables that hold only a customer id.
* Migration citations are `<service>/<file>:<line>`; the directory of each service's migrations is
  in section 3.0. A line is the `CREATE TABLE` (or `ALTER TABLE ... ADD COLUMN`, or
  `CREATE TRIGGER`) it names. A script check that every citation exists and shows the named
  object is part of this task's verification.
* "Retention today" is what the code does on `origin/main`: a search of the non-test Go code for
  deletes found automatic expiry only for outbox rows (section 3.14), `pricing.pending_carts`,
  `quote.priced_carts` and `quote.cart_versions`. **Every other table below is kept forever.**
  `real-data-retention-policy` and `real-audit-log-retention` are open tasks that will set
  per-table retention; this document does not replace them, it tells them what an erase must
  additionally do.

## 2. Data classes

| Class | What | Erase action (section 4.6) |
|---|---|---|
| **D1** direct identifiers | names, e-mail, phone, postal and structured addresses, birth date, identification numbers, attachments, free text typed by a person or an agent | **Erase** (delete the row or null the column) |
| **D2** customer-keyed operational data with no legal retention duty | carts, qualification sessions, pending carts, pricing tier, notifications, loyalty, appointments, consent records, free-text tickets | **Erase** (delete the row) |
| **D3** legal-retention records | bills and bill lines, rated charges, payments, billing accounts, product orders and their totals, accepted quotes, signed agreements | **Anonymise** now (unlink from the person), **delete** when the legal period ends |
| **D4** payment data | payment-method tokens and details, the provider token stored on payments and on a saga | **Erase** the token here and at the provider; keep the payment record (D3) |
| **D5** credit data | `credit_history`, `credit_exemptions` | **Delete**, unless open arrears or a recent default: then keep restricted for a limited time, then delete (section 4.7, decided 2026-12-28) |
| **D6** audit copies | `audit.logged_actions` rows copying D1 to D5 rows | **Redact** in place (section 4.8) |
| **D7** messaging copies | `outbox_events` payloads, messages in queues and DLQs | **Scrub** / **purge** (section 4.9) |
| **D8** logs | structured log lines (customer ids, never names by rule) | Retention bound, no direct identifiers (section 4.11) |
| **D9** backups | database dumps and WAL | Not rewritten; the erasure is replayed after a restore (section 4.11) |

## 3. Inventory

### 3.0 Migration directories

Each service's migrations live in one directory; `<service>/<file>` below is relative to it.

| Service | Directory |
|---|---|
| customer-management, account-payment, credit-check, geo-address, order-decomposition, order-management, party-management, pocv, pricing, qualification, quote, shopping-cart, agreement, product-inventory, service-inventory | `services/<service>/internal/infrastructure/postgres/migrations/` |
| appointment, assurance, billing-invoicing, customer-engagement, rating, service-ordering, service-activation | `services/<service>/internal/adapter/repository/migrations/` |

### 3.1 customer-management (the customer record; publisher of the event)

| Table | Personal data | Class | Purpose | Erase on delete |
|---|---|---|---|---|
| `customers` (`customer-management/000001_init_customer_schema.up.sql:1`) | `name`, `status_reason`, `party_id`, `party_type` | D1 | the customer | deleted by `DeleteCustomer` (hard delete) |
| `customer_accounts` (`:14`; `bill_format`, `billing_cycle` in `000006_add_missing_tmf_features.up.sql:64`) | account `name`, type, status | D2 | accounts of the customer | cascade |
| `credit_profiles` (`:24`) | `credit_score`, `credit_risk_score` | D5 | customer-side copy of a score | cascade |
| `contact_mediums` (`:36`; structured address columns `000004_add_structured_contact_and_chars.up.sql:2`) | e-mail, phone, `street1`, `street2`, `city`, `postcode`, `country` | D1 | contact | cascade |
| `customer_characteristics` (`000004_add_structured_contact_and_chars.up.sql:10`) | free `name`/`value` pairs (the pricing `tier` lives here) | D1 | extension fields | cascade |
| `privacy_consents` (`000005_add_tax_and_consent.up.sql:16`) | consent type and status per customer | D2 | proof of consent | cascade; the ledger (4.10) is the proof afterwards |
| `related_parties` (`000006_add_missing_tmf_features.up.sql:1`) | `related_party_id`, `name` | D1 | contacts of a business customer | cascade |
| `payment_methods` (`000006_add_missing_tmf_features.up.sql:15`) | `token`, `details` (JSONB) | D4 | stored payment methods | cascade, plus provider-side deletion (4.6) |
| `market_segments` (`000006_add_missing_tmf_features.up.sql:30`) | segment of the customer | D2 | segmentation | cascade |
| `customer_interactions` (`000006_add_missing_tmf_features.up.sql:39`) | `description` (free text), `agent_id` | D1 | contact history | cascade |
| `outbox_events` (`000009_create_outbox_table.up.sql:1`; `headers` `000010_align_outbox_schema.up.sql:8`) | `payload` is the whole customer entity on `evt.customer.created` and `evt.customer.updated` (`handlers.go:267`, `:381`) | D7 | relay; PUBLISHED rows pruned after 7 days (`cmd/server/main.go:62`) | scrubbed in the delete transaction by `payload->>'id'` (done by `real-gdpr-erasure-customer-management`, `ErasureStore.ScrubOutbox`, status `DEAD` added by migration 14 and 15) |
| `audit.logged_actions` (`000002_add_audit_log.up.sql:5`) | `original_data`/`new_data` copy every row of the tables above, including the row deleted by `DeleteCustomer` | D6 | audit | redacted in the delete transaction by `audit.redact_subject` (migration 16, including the dropped tables; section 4.8) |

Triggers: `000003_enable_auditing.up.sql:9` (the tables that existed then: `customers`,
`customer_accounts`, `credit_profiles`, `contact_mediums`) and
`000011_audit_remaining_tables.up.sql:6-22` (the later tables; `outbox_events` is deliberately not
audited, `:3`). `applied_billing_rates` and `tax_exemptions` were dropped
(`000007_remove_applied_billing_rates.up.sql:1`, `000008_remove_tax_exemptions.up.sql:1`) but
their audit copies, including `certificate_number`, are still in `audit.logged_actions`.

Delete path as found when this inventory was written (the task `real-gdpr-erasure-customer-management` replaced it: `HandleDeleteCustomer` now records the intent, appends the journal entry and deletes through `internal/privacy`, and `handlePartyDeleted` erases the party's customers the same way, `services/customer-management/docs/ARCHITECTURE.md` section 8): `HandleDeleteCustomer` (`services/customer-management/internal/transport/rabbitmq/handlers.go:444`)
runs `DeleteCustomer` (`.../infrastructure/postgres/customer_repository.go:138`, a hard delete whose
`ON DELETE CASCADE` foreign keys remove every child row) and publishes `evt.customer.deleted`
(`handlers.go:457`) in one transaction. The customer's own rows are therefore erased already.
Not erased: the audit copies and the outbox payloads above. A *party* deletion does not delete the
customer: `handlePartyDeleted` (`handlers.go:569`) only sets the status to `Closed`.

### 3.2 party-management (the person)

| Table | Personal data | Class | Purpose | Erase |
|---|---|---|---|---|
| `parties` (`party-management/000001_init_schema.up.sql:1`; `status` `000002_add_status_column.up.sql:1`) | id, type, status | D1 | the person or organisation | see below |
| `individuals` (`000001_init_schema.up.sql:9`; `000007_add_individual_details.up.sql:1-3`) | `given_name`, `family_name`, `middle_name`, `birth_date`, `gender` | D1 | the person | erase |
| `organizations` (`000001_init_schema.up.sql:15`; `000008_add_org_type.up.sql:1`) | `trading_name` (a sole trader is a person) | D1 | organisation | erase |
| `party_contact_mediums` (`000005_add_party_details.up.sql:2`) | e-mail, phone, address; **unique e-mail index** (`000012_unique_party_email.up.sql:6`) | D1 | contact | erase (frees the e-mail) |
| `identifications` (`000005_add_party_details.up.sql:21`) | passport or national id number, issuing authority | D1 | KYC | erase |
| `related_parties` (`000005_add_party_details.up.sql:35`) | `related_party_name`, role, permissions (`000009_party_improvements.up.sql:44`) | D1 | relationships | erase |
| `party_characteristics` (`000006_add_party_characteristics.up.sql:1`) | free `name`/`value` | D1 | extension | erase |
| `external_references` (`000009_party_improvements.up.sql:1`) | the person's id in other systems | D1 | integration | erase |
| `party_tax_exemptions` (`000009_party_improvements.up.sql:12`) | `certificate_number` | D1 | tax | erase |
| `party_attachments` (`000009_party_improvements.up.sql:31`), `attachment_contents` (`:24`, `data BYTEA`) | uploaded documents, file names, URLs | D1 | documents | erase (bytes included) |
| `outbox_events` (`000010_create_outbox_table.up.sql:1`) | `payload` is the party entity | D7 | relay; PUBLISHED pruned after 7 days (`cmd/server/main.go`) | scrub |
| `audit.logged_actions` (`000003_add_audit_log.up.sql:5`) | copies of `parties`, `individuals`, `organizations` rows (names, birth date, gender) | D6 | audit | redact |

Audit: the first trigger attachment is `000004_enable_auditing.up.sql:9`, a loop over the tables that
existed then (`parties`, `individuals`, `organizations`). Migration `000021_audit_child_tables` (done by
`real-gdpr-erasure-party-management-followups`) attaches the trigger to the child tables too
(`party_contact_mediums`, `identifications`, `related_parties`, `party_characteristics`,
`external_references`, `party_tax_exemptions`, `party_attachments`) and re-renders `audit.redact_subject`
with their whitelists (id columns kept as the tombstone, the personal columns dropped), so the erase
redacts their audit copies too. `attachment_contents` stays unaudited on purpose (an audit copy would
duplicate the file bytes); `outbox_events` and `erased_customers` as before.

Retention and erasure (implemented, `real-gdpr-erasure-party-management`). Finalising a party deletion
(`cmd.party.finalize_deletion`, `HandleFinalizeDeletion`) is a **hard erase**, not a soft delete: in one
transaction, under the advisory lock of the person (the HMAC ref of the canonical party id), the service
re-checks the status (`DeletionPending`, or `Deleted` from an earlier release), deletes the party and every
child table row (attachment bytes included, which frees the unique e-mail index), turns other parties'
`related_parties` references to the person into the tombstone id with an empty name, redacts the audit rows
(whitelist: `parties` keeps `type`, `status` and the timestamps, `individuals` nothing, `organizations`
`is_legal_entity` and `organization_type`; the person's own writes, `user_name` equal to the party id,
become the tombstone), scrubs the party's `outbox_events` payloads (the saga's own `evt.party.deleted` and
`evt.party.stateChange`, which carry the id only, are kept), writes the ledger entry (`erased_customers`,
migration `000017`) and inserts the confirmation `evt.privacy.customer.erased` (`outcome` `erased`, or
`nothing_found` on a rerun) as an outbox row, so it is relayed to `privacy.events` after the commit, mandatory,
with no user header (a lost confirmation stays PENDING and is retried). Then `evt.party.deleted` and
`evt.party.stateChange` go out as before. The manual purge `HandlePurgeParty` calls the same erase (status
`Deleted` only), is idempotent (an already erased id answers `purged`, an id that never existed `NOT_FOUND`
and leaves no tombstone), and confirms. A start-up sweep (`EraseDeletedParties`) erases the parties earlier
releases soft-deleted, so no soft-deleted personal data remains. Late writes are refused: every create and
update takes the same advisory lock and checks the ledger (`ErrPartyErased`, CONFLICT), and the
`evt.customer.created` consumer acks an erased party without writing. Ids are stored in the canonical form
(migration `000018`: `canonical_party_id`, a BEFORE trigger on `parties.id` and
`related_parties.related_party_id`; the Go form is `internal/partyid`). Limit: an attachment of
`ref_type` S3 is a URL only; the object in the external bucket is not deleted by this service: the confirmation
carries `counts.external_attachments_left`, the references are logged once at erase time, and the operator deletes the
objects by hand (runbook section 8.3; task `real-gdpr-erasure-party-management-s3-attachments` automates it). Not audited (see the audit gap above): contact mediums and
the other child tables.

The party is the **person**; a customer is that person's role. This contract therefore does
**not** make `evt.customer.deleted` erase the party (a person can have another customer, or only
have ended one relationship). The erasure of a person's last customer starts the party deletion flow
(section 4.2 item 3), and that flow ends in a hard erase.

### 3.3 account-payment (consumes the event today: closes only)

| Table | Personal data | Class | Purpose | Retention today | Erase |
|---|---|---|---|---|---|
| `billing_accounts` (`account-payment/000001_init_schema.up.sql:3`; `name_derived` `000003_account_lifecycle.up.sql:11`) | `customer_id`; `name` (made up from the customer's name: "Billing account of <name>"; kept in step by `SyncCustomer`); `description` | D1 (name), D3 | the customer's one account | none | **today only `state = closed`** (`event_handler.go:80`, `ports.go:105`); name and `customer_id` stay: anonymise (gap) |
| `payments` (`:21`) | `payment_method_id` (the provider token of the customer's method), `name`, `description` (free text), amounts, `gateway_reference` | D3, D4 | payment records | none | anonymise: replace the token and the free text, keep the money fields |
| `payment_voids` (`000004_payment_void.up.sql:14`) | saga id only | none | dedupe of voids | none | nothing |
| `audit.logged_actions` | triggers `000002_add_audit.up.sql:61-62`, `000004_payment_void.up.sql:20` copy accounts (name) and payments (token) | D6 | audit | none | redact |

No outbox here (the saga replies are published directly). Payment-method tokens from #800 are
stored in POCV for the length of a checkout (section 3.10) and arrive here as
`payments.payment_method_id`; payment data is class D4.

### 3.4 credit-check

| Table | Personal data | Class | Purpose | Retention today | Erase |
|---|---|---|---|---|---|
| `credit_history` (`credit-check/000001_init_schema.up.sql:5`) | `customer_id`, `customer_since`, `defaults_last_24_months`, `arrears_amount` | D5 | the credit history the service owns (owner decision `gap-025-credit-history-source`, 2026-12-24, `services/credit-check/docs/ARCHITECTURE.md:14`) | none | **consumes `evt.customer.deleted`** (`q.credit-check.customer.erasure`): deleted unless `arrears_amount > 0` or `defaults_last_24_months > 0`; such a row is kept under the customer id, restricted (`erasure_requested_at`, `customer_since` cleared, never updated from `evt.customer.created|updated` again) and deleted by the service's retention job when nothing is owed and no default is recent, or `CREDIT_RESTRICTED_RETENTION_MONTHS` (default 24, recommendation) after the request; a late `evt.customer.created|updated` checks the tombstone ledger first and writes nothing; the `varchar` id is stored and matched in the canonical form (`domain.CanonicalCustomerID`, migration `000007` rewrites older rows and audit copies, merging two rows that differ only in case) (`services/credit-check/docs/ARCHITECTURE.md` section 2d; `real-gdpr-erasure-credit-check`) |
| `credit_exemptions` (`credit-check/000003_credit_exemptions.up.sql:6`; `real-credit-exemption-and-precheck-config`) | `customer_id`; `reason` (free text an operator types, may name the person: D1); `granted_by`, `revoked_by` (the operator's token subject: staff data, not the customer's) | D5 (the `reason` is D1) | customers approved without scoring, granted and revoked through the admin API (`services/credit-check/docs/ARCHITECTURE.md` section 2c) | none (a revoked or expired row stays as the record of who exempted whom) | **consumes `evt.customer.deleted`**; at erasure **deletes every row of the customer's `customer_id`, revoked and expired ones too**: an exemption is no debt record, so unlike `credit_history` it is never kept for debt recovery, and an erased customer must not stay exempt. The staff identity in `granted_by`/`revoked_by` goes with the row (the staff subject is out of scope, section 7). Nothing recreates the rows after an erase: they are written only by the admin API, which refuses (409) a customer in the tombstone ledger. Implemented by `real-gdpr-erasure-credit-check` |
| `audit.logged_actions` | triggers `000002_add_audit.up.sql:61` (`credit_history`), `000003_credit_exemptions.up.sql:28` (`credit_exemptions`; `user_name` is the operator's token subject) | D6 | audit | none | redacts in place (`000006_audit_redact_subject.up.sql`; `customer_since`, `reason`, `granted_by`, `revoked_by` are not kept); the actor pseudonymisation is adopted (migration `000011_audit_redact_pseudonymise_actor`, `PseudonymiseActor`; pinned by `TestErase_PseudonymisesTheCustomersOwnActorName`, `services/credit-check/internal/adapter/repository/erase_test.go`): a `user_name` equal to the customer becomes the tombstone id, a staff or system name is kept. No customer id is written as actor today: the erase and the retention job run as `system.credit-check` (`erase.go` `actAsSystem`), exemptions as the operator's token subject (`exemptions.go`), and the event-driven writes set no `app.current_user`, so the trigger records the database `session_user` (`000002_add_audit.up.sql:28-31`). The lookup indexes of the redaction are migrations `000013` to `000016` (`000015` is on `user_name`) |

### 3.5 customer-engagement (notifications and loyalty)

| Table | Personal data | Class | Purpose | Retention today | Erase |
|---|---|---|---|---|---|
| `communication_messages` (`customer-engagement/000001_init_schema.up.sql:3`; `bill_id` `000006_bill_messages.up.sql:6`) | `customer_id`, `subject`, `content` (order or bill ids, period, amount), `state`, `send_time` | D2 | TMF681 messages; idempotent per order or bill and type | none | delete |
| `loyalty_accounts` (`:19`) | `customer_id`, `balance` | D2 | TMF658 account | none | delete (the points are forfeited) |
| `loyalty_accruals` (`:28`; `customer_type` `000005_accrual_customer_type.up.sql:3`) | `customer_id`, `order_id`, points, basis | D2 | legacy ledger | none | delete |
| `loyalty_transactions` (`000004_loyalty_transactions.up.sql:10`) | `customer_id`, `order_id`, `reference`, points | D2 | the ledger | none (points expire, rows stay) | delete |
| `dead_lettered_completions` (`000007_dead_lettered_completions.up.sql`; `gap-025-customer-engagement-unclassified-replay`) | `customer_id`, `order_id`, `items` (the order's items with prices and VAT rates), `detail` (the error that refused it: the customer id again, no contact) | D2 | the completed-order events the consumer dead-lettered, kept so an operator can list them with their reason and replay the points by order id | none (a row stays after its replay, as the record of it) | **delete every row of the customer's `customer_id`, open and accrued ones alike** (a replay of an erased customer's order is then `404`: the order's points are forfeited with the account); no other service holds a copy. The broker's `q.customer.engagement.dlq` also holds the same event body: purge it of the customer's messages at erasure (`real-gdpr-erasure-customer-engagement`) |
| `audit.logged_actions` | triggers `000002_audit.up.sql:62-66`, `000004_loyalty_transactions.up.sql:34`, `000007_dead_lettered_completions.up.sql` | D6 | audit (`user_name` of a replay is the operator's token subject: staff data) | none | redact |

No e-mail or phone is stored: the recipient is resolved from Customer Management at send time
(`internal/adapter/customer/rpc.go`), and the mock channel logs ids only
(`services/customer-engagement/docs/ARCHITECTURE.md:312`). No outbox, no processed-event table:
idempotency is the unique keys (`communication_messages_order_type_key`, `000001_init_schema.up.sql:14`,
`communication_messages_bill_type_key`, `000006_bill_messages.up.sql:7`). Does **not** consume the event.

### 3.6 appointment

| Table | Personal data | Class | Purpose | Retention today | Erase |
|---|---|---|---|---|---|
| `appointments` (`appointment/000001_init_schema.up.sql:13`; `place_city`, `place_postcode` `000005_technician_availability.up.sql:32-33`) | `customer_id`, `order_id`, `place_id` (a geo-address id), city and postcode of the booked place | D1 (location), D2 | the visit | none | **implemented** (`real-gdpr-erasure-appointment`): live visits are cancelled and withdrawn from the WFM, then `customer_id`, `order_id`, `place_id`, city and postcode are set to `''` (the slot stays as an anonymous booking until the work order's retention ends) |
| `work_orders` (`:36`) | `order_id` | D2 | the technician's job | none | `order_id` set to `''`; the work order audit rows (keyed by order id) are redacted by order id |
| `technicians` (`:3`), `technician_shifts`, `technician_areas` (`000005_technician_availability.up.sql:4`, `:16`) | technician `name` | **staff data**, a different data subject | roster | none | **out of scope** of customer erasure (staff data policy) |
| `outbox_events` (`000003_outbox_events.up.sql:7`) | event payloads (customer, order, place ids) | D7 | relay | PUBLISHED pruned after 7 days (`cmd/server/main.go:68`) | scrub PENDING, FAILED, DEAD; the erase cancels the live visits with `Scheduling.CancelForErasure`, which writes `evt.appointment.cancelled` and `evt.workorder.cancelled` **pseudonymised** in the cancel's own transaction (`publisher/events.go`: appointment or work order id, `workOrderId`/`appointmentId`, `technicianId`, slot and state, top level `payload.anonymised: true` (the literal field name is historical: the data is pseudonymous, not anonymous); no `customerId`, `productOrderId` or `placeId`). The scrub leaves them (`outboxMatch` excludes `payload.anonymised`) and the relay publishes them on the same routing keys, so no row naming the customer exists for the relay between the cancels and the scrub and subscribers still see the cancellation. **Pseudonymised, free of this service's customer data, but still personal data for a subscriber that can join it** (4.6: data that can be joined back is pseudonymisation): the events carry the appointment and work order ids, and a subscriber that kept the earlier `evt.appointment.booked` (which carries `customerId`) can join them back to the customer; the cancel event itself does not tell a subscriber who the customer was, so subscribers must erase their copies on `evt.customer.deleted`. `technicianId` is the retained booking data (the slot stays as an anonymous booking); the technician's name is staff data and is not in the event |
| `audit.logged_actions` | triggers `000002_audit.up.sql:62-66`, `000005_technician_availability.up.sql:35,37` | D6 | audit | none | redact |

Does **not** consume the event.

### 3.7 order-management, quote, shopping-cart (the commercial chain)

| Table | Personal data | Class | Retention today | Erase |
|---|---|---|---|---|
| `product_orders` (`order-management/000001_init_schema.up.sql:4`; fulfilment `000005_fulfilment.up.sql:4-8`) | `customer_id`, `cart` JSONB (the snapshot: items, product configuration, ids of the place), `fulfilment_reason` | D3 | none | anonymise: tombstone `customer_id`, strip place and free-text fields from `cart`; keep items and totals. **Done** (`real-gdpr-erasure-order-management`): `customer_id` becomes one `erased-<uuid>` per run; `cart` keeps only a whitelist (cart id, status, totals, `cartTotalPrice`, and per item offering, quantity, prices, and for a termination order the ended product ids; `productConfig`, notes and every other field are dropped); `fulfilment_reason` is set to NULL |
| `outbox_events` (`:17`, payload and `headers`) | payload carries `customerId` | D7 | PUBLISHED pruned after 7 days (`cmd/server/main.go:84`) | scrub. **Done**: `payload` becomes `{"redacted": true}` (a PENDING row becomes `DEAD`, never relayed; the column has no status constraint, so no status migration), `headers` (the acting user) is nulled; a late write on an erased customer's order is queued without user headers (the correlation id stays) |
| `audit.logged_actions` | trigger `000002_add_audit.up.sql:62` (`product_orders` only) | D6 | none | redact. **Done**: `audit.redact_subject` (migration 000009) keeps `id`, `saga_id`, `cart_id`, `state`, `kind`, the timestamps and the fulfilment and installation ids and states; a late write on an erased customer's order is audited as `system.order-management`, never as the customer |
| `quotes` (`quote/000001_init_schema.up.sql:19`) | `customer_id`, `items` JSONB, prices | D3 if accepted (`accepted_at`), else D2 | none | accepted: anonymise; others: delete. **Done** (`real-gdpr-erasure-quote`): an accepted quote keeps its row with `customer_id` replaced by one `erased-<uuid>` per run (items, prices, state and times are not personal and stay; **`cart_id` is kept as a link column**: the cart itself is deleted by shopping-cart, so the id no longer leads to a person); every other state (approved, rejected, cancelled) is deleted; the customer's quote rows are locked first, so an accept that is committing as the erase runs is anonymised, never deleted and never left under the real id |
| `priced_carts` (`:3`) | `customer_id`, `items` | D2 | pruned 30 days after the last cart event (`PruneCartReplicas`, `internal/adapter/repository/postgres_repo.go:263`; default `cmd/server/main.go:52`) | delete now. **Done**; a priced cart that arrives after the erase is dropped (ledger check under the customer's advisory lock) |
| `cart_versions` (`000003_outbox_and_cart_versions.up.sql:18`) | cart id only | none | same pruner | nothing |
| `outbox_events` (`000003_outbox_and_cart_versions.up.sql:3`) | payload (`evt.quote.accepted` carries `customerId`) | D7 | PUBLISHED pruned after 7 days (`cmd/server/main.go:57`) | scrub. **Done**: `payload` becomes `{"redacted": true}` (a PENDING row becomes `DEAD`, never relayed; the status column has no constraint, so no status migration). The table has no header column, so no row names a user; the confirmation is relayed to `privacy.events` with a context that holds no values |
| `audit.logged_actions` | trigger `000002_add_audit.up.sql:61` (`quotes` only) | D6 | none | redact. **Done**: `audit.redact_subject` (migration 000007) keeps `id`, `cart_id`, `cart_version`, `state`, items, amounts, currency, `one_time` and the timestamps; the erase and any change to a quote that was anonymised are audited as `system.quote`, never as the caller, who may be the customer |
| `carts` (`shopping-cart/000001_init_schema.up.sql:1`) | `customer_id`, totals | D2 | **Done** (`real-shopping-cart-expiry-retention`): a retention job deletes a cart, with its items, once the latest of `valid_for_end`, `updated_at` and `created_at` is older than `SHOPPING_CART_ABANDONED_GRACE` (**default 168h, 7 days: a recommendation, not decided; owner decision task `real-shopping-cart-retention-owner-decision`**), in batches of `SHOPPING_CART_PRUNE_BATCH` (500), every `SHOPPING_CART_PRUNE_INTERVAL` (1h), as `system.shopping-cart`. `valid_for_end` is 24 hours after the first add and never extended, so an edited cart counts from its last edit and is never taken while in use. The audit copies of a pruned cart stay for the audit retention (13 months, decided; `real-audit-log-retention` owns the job). The service's `erased_customers` ledger is pruned with `erasure.LedgerPruneSQL` at `ERASURE_LEDGER_RETENTION`: unset keeps the rows and logs a warning at start (the figure depends on the environment's backup retention, 4.5 item 4), a value under 2160h stops the service | delete. **Done** (`real-gdpr-erasure-shopping-cart`): every cart of the customer is deleted (matched on `customer_id::text`); nothing of it is kept |
| `cart_items` (`:13`) | `product_config` JSONB (configuration chosen, may carry a place id) | D2 | none | delete. **Done**: deleted with the cart |
| `outbox_events` (`:24`; `headers` `000003_outbox_headers.up.sql:5`) | payload (the whole cart on `evt.cart.session.updated`) | D7 | PUBLISHED pruned after 7 days (`cmd/server/main.go:66`) | scrub. **Done**: a row whose payload names the customer becomes `{"redacted": true}` and loses `headers` (a PENDING one becomes `DEAD`, never relayed; the column has no status constraint, so no status migration); a row addressed to the customer by header only (`evt.cart.item.add_failed`) loses `headers` and, when still waiting, becomes `DEAD`; a write by an erased customer's id is queued without user headers (the correlation id stays) |
| `audit.logged_actions` | triggers `000002_add_audit.up.sql:61-63` | D6 | none | redact. **Done**: `audit.redact_subject` (migration 000009): `carts` rows are found by `customer_id` and keep ids, status, totals, currency, timestamps; `cart_items` rows (no customer column) are found by the id of their cart, run once per deleted cart with the same tombstone, and keep ids, offering, quantity, prices, timestamps (`cart_id` becomes the tombstone, `product_config` is dropped); a write by an erased customer's id is audited as `system.shopping-cart`, never as the customer |

order-management consumes the event (`q.order-management.customer.erasure`, `real-gdpr-erasure-order-management`: s.4.6 to 4.10 as above; a create or a termination that arrives after the erase checks the tombstone ledger: the order is stored under a tombstone id of its own with an anonymised cart, the termination is refused as an unknown product, and a fulfilment event does not give an anonymised order its reason back; every write on an anonymised order stores its outbox row without user headers and runs its audit row as `system.order-management`). Quote consumes it too (`q.quote.customer.erasure`, `real-gdpr-erasure-quote`: s.4.6 to 4.10 as above; a priced cart for an erased customer is dropped, a quote for one is refused, and a state change of an anonymised quote runs as `system.quote`). Shopping-cart consumes it too (`q.shopping-cart.customer.erasure`, `real-gdpr-erasure-shopping-cart`: the carts are deleted, not anonymised, s.4.6 to 4.10 as above; a cart write for an erased customer is dropped, a write by an erased customer's id for another cart runs as `system.shopping-cart` with no user headers, and the confirmation is published with the correlation id as its only header).

### 3.8 qualification and geo-address (addresses)

| Table | Personal data | Class | Retention today | Erase |
|---|---|---|---|---|
| `qualification_sessions` (`qualification/000001_init_schema.up.sql:4`; `customer_id` nullable `000004_customer_id_nullable.up.sql:3`) | `customer_id`, `address` JSONB (the street address typed), `qualified_offers` | D1, D2 | `expires_at` is set to 24 hours and the RPC refuses an expired session; the retention job deletes a session (anonymous ones too) `QUALIFICATION_SESSION_GRACE` (default 24 hours) after it expired, at start and hourly, and redacts its audit copies (`audit.redact_sessions`, migration 000011) (`real-qualification-session-expiry-retention`, qualification `ARCHITECTURE.md` 5.11) | delete. **Done** (`real-gdpr-erasure-qualification`): the customer's sessions are deleted in the erase transaction; a late command of an erased customer stores neither session nor event |
| `outbox_events` (`000005_create_outbox_events.up.sql:3`) | payload, `headers` | D7 | PUBLISHED pruned after 7 days (`cmd/server/main.go:81`) | scrub. **Done**: rows whose stored `X-User-ID` or `user` header is the customer lose their payload and the user, relayable ones (`PENDING`, `FAILED`, `IN_FLIGHT`) become `DEAD`; the confirmation is queued here and relayed to `privacy.events` |
| `audit.logged_actions` | loop `000003_enable_auditing.up.sql:9` (copies sessions including the address) | D6 | none | redact. **Done**: `audit.redact_subject` (migration 000010): `qualification_sessions` rows are found by `customer_id` and keep `id`, `status`, `created_at`, `expires_at` (`address` and `qualified_offers` are dropped); `user_name` equal to the customer becomes the tombstone |
| `addresses` (`geo-address/000001_init_schema.up.sql:6`) | `street`, `number`, `city`, `zip`, `country`; **shared register keyed by a fingerprint, no customer column** | D1 | 365 days after the address was last validated or read (`GEO_ADDRESS_RETENTION_DAYS`, `gap-025-geo-address-register-retention`) | expiry job, and by id: `DELETE /operator/v1/geographicAddress/{id}` on a loopback-only listener, reached by `kubectl port-forward` and curl (distroless image). **Done** (`real-gdpr-erasure-geo-address`): 204, then 404; cannot be driven by a customer id |
| `address_validations` (`000004_stored_checks.up.sql:7`) | the typed address and the validation result | D1 | 365 days from `validation_date` (same setting) | expiry job; the operator erasure of the address also deletes the validations that name it (by `address_id` or the typed address) |
| `service_qualification_items` (`000004_stored_checks.up.sql:37`) | the typed address per item | D1 | 365 days from `effective_date` (same setting) | expiry job; the operator erasure also deletes the checks that hold an item with the address (the whole check) |
| `gazetteer_ranges` (`000003_gazetteer.up.sql:15`) | street ranges (reference data) | none | n/a | nothing |
| `audit.logged_actions` | triggers `000002_add_audit.up.sql:61`, `000004_stored_checks.up.sql:61-63` | D6 | none | redact. **Done**: the operator erase and the expiry jobs call `audit.redact_subjects` (migrations 000009, 000010) for the address, validation and check ids |

Geo-address does not consume the event and cannot: nothing in its schema says whose address a row
is. Its erasure is by retention (365 days, `gap-025-geo-address-register-retention`) and by address
id (`real-gdpr-erasure-geo-address`: an operator call on a loopback-only port reached by `kubectl port-forward`, off unless
`GEO_ADDRESS_OPERATOR_PORT` is set through the chart's `env.extra`). `audit.user_name` is the service's, not a person's: nothing to
pseudonymise.

### 3.9 billing-invoicing and rating (the legal ledger)

| Table | Personal data | Class | Retention today | Erase |
|---|---|---|---|---|
| `charges` (`rating/000001_init_schema.up.sql:7`) | `customer_id`, `order_id`, `item_key`, amounts | D3 | none | anonymise |
| `audit.logged_actions` | trigger `000002_audit.up.sql:62` | D6 | none | redact |
| `bills` (`billing-invoicing/000001_init_schema.up.sql:8`), `credit_notes` (`000006_credit_notes.up.sql:7`) | `billing_account_id` **is the customer id** (Rating's charges, Billing's bill run and `evt.bill.issued` name a customer's one billing account by the customer id, and the API authorises a customer token on it: API_AUTH.md, Billing's scopes); there is no separate customer column, so the id is the link. Period, amounts | D3 | none | customer-keyed data: `real-gdpr-erasure-billing-invoicing` must treat rows whose `billing_account_id` is the erased customer as the person's (anonymise the key, as for `charges.customer_id`, or delete under the ledger's legal retention), not as data reachable only through account-payment's account. The same key sits in `order_sagas` (`000008_payment_allocation.up.sql:7`, `billing_account_id` at `:9`, also the customer id; it also holds the `saga_id` of the paying checkout), `payment_allocations` (`:23`), `terminated_items` (`000005_terminated_items.up.sql:5`), `bill_collections` (`000011_bill_collections.up.sql:21`) and `bill_dunning` (`000012_bill_dunning.up.sql:15`) |
| `bill_lines` (`:25`) | `order_id`, `charge_id`, `description` (offering text) | D3 | none | follows its bill (reached through `bill_id`) |
| `outbox_events` (`000004_outbox_events.up.sql:7`) | `evt.bill.issued` payload carries `customerId` (`internal/adapter/publisher/events.go:18`) | D7 | PUBLISHED pruned after 7 days (`cmd/server/main.go:45`) | scrub |
| `audit.logged_actions` | triggers `000002_audit.up.sql:62,65` | D6 | none | redact (account ids only) |

Neither consumes the event.

**The bill run's `X-User-ID` (decided, `gap-025-invoicing-api-auth-followups`).** The bill run and the
payment allocation are operator-only (`billrun:create:any`), and a token issued to a customer (one that
carries the customer claim) is refused `403` even when it holds the scope. The token `sub` that Billing
puts on `evt.bill.issued`'s `X-User-ID` header (relayed to customer-engagement) and in the audit rows is
therefore always a staff or service identity, never the customer, so the header rule of 4.9 and 4.10 (an outbox
row never carries the data subject as its user) holds without relaying the system user instead, and
`audit.redact_subject` has nothing to match on the rows of a bill run. The erase still scrubs
the payload's `customerId` and, as for every outbox row naming the customer, drops the `user` header.

### 3.10 pocv (the checkout saga)

| Table | Personal data | Class | Retention today | Erase |
|---|---|---|---|---|
| `saga_instances` (`pocv/000001_init_schema.up.sql:4`; `user_id` `000007_saga_user_id.up.sql:6`) | `customer_id`, `payload` JSONB (the cart snapshot, address and product configuration), `history` JSONB, `user_id` (the identity subject of the caller) | D2 | none | anonymise terminal sagas (tombstone `customer_id`, empty `user_id`, strip place data from `payload`); an in-flight saga is finished first (section 4.5) |
| `saga_instances.payment_method_token` (**#800, `000011_saga_payment_method_token.up.sql:8` on its branch, not on main**) | the provider token of the payment method | D4 | cleared after the PAYMENT step and when the saga ends; excluded from the audit copy by the same migration | nothing to erase when the PR holds; the erase must still null it for a saga that never ended |
| `saga_aliases` (`000003_saga_aliases.up.sql:13`) | cart and saga ids | none | none | nothing |
| `outbox_events` (`000001_init_schema.up.sql:16`) | commands and events with the cart | D7 | PUBLISHED pruned after 7 days (`POCV_OUTBOX_RETENTION`, default 168h: `cmd/server/main.go:70`, `internal/app/app.go:77`) | scrub |
| `audit.logged_actions` | trigger `000002_add_audit.up.sql:63` copies `saga_instances` | D6 | none | redact |

### 3.11 pricing

| Table | Personal data | Class | Retention today | Erase |
|---|---|---|---|---|
| `customer_tiers` (`pricing/000001_init_schema.up.sql:12`; ordering `000003_replica_ordering.up.sql:13`) | `id` is the customer id, `tier` | D2 | none | delete, and leave a tombstone so `evt.customer.created|updated` redelivered later cannot recreate it (`rabbitmq_handler.go:190`) |
| `pending_carts` (`000004_pending_carts.up.sql:4`) | `customer_id`, `items` JSONB | D2 | pruned 720 hours after the last write (`cmd/server/main.go:119-121`) | delete now |
| `outbox_events` (`000001_init_schema.up.sql:18`) | payload | D7 | none | scrub |
| `audit.logged_actions` | triggers `000002_add_audit.up.sql:63`, `000004_pending_carts.up.sql:15` | D6 | none | redact |

### 3.12 agreement, assurance, order-decomposition, service-ordering, service-inventory, product-inventory, service-activation

| Table | Personal data | Class | Retention today | Erase |
|---|---|---|---|---|
| `agreements` (`agreement/000001_init_schema.up.sql:6`) | `customer_id`, `name`, `saga_id`, `items`/`terms` JSONB, `signature_state`, `signed_at` | D3 (a signed agreement) | none | anonymise; **implemented** (`real-gdpr-erasure-agreement`): `customer_id` replaced by one `erased-<uuid>` per erase, `name` and `saga_id` replaced, `items` and `terms` projected onto the keys the service writes, the order, validity and signature kept for the 7-year period (the deleting retention job is `real-data-retention-policy`, `real-gdpr-erasure-agreement-followups`); `agreement/000005` (ledger), `000006` (canonical ids and trigger) and `000007` (`audit.redact_subject` with the actor pseudonymisation); no outbox, so the confirmation is published directly after the commit and on every redelivery; a late `evt.order.management.completed` of an erased customer is stored anonymised, and signing an anonymised agreement is refused (`services/agreement/docs/ARCHITECTURE.md` s.5) |
| `trouble_tickets` (`assurance/000001_init_schema.up.sql:2`) | `customer_id`; free text typed by an operator: `name`, `description`, `resolution`, `status_change_reason` | D1, D2 | none | free text erased (a manual ticket can name the person), `customer_id` tombstoned, the ticket kept as an operational record; **implemented** (`real-gdpr-erasure-assurance`, when `ASSURANCE_ERASURE_QUEUE` is set): `name`, `description`, `resolution` and `status_change_reason` cleared, `customer_id` replaced by one `erased-<uuid>` per erase; `assurance/000008` (ledger) and `000009` (`audit.redact_subject`, keeps only ids, state, dates and the resolution code; actor pseudonymisation on); outbox rows naming the customer or one of its tickets scrubbed and moved to `DEAD`; the confirmation is queued in the outbox; a manual ticket for an erased customer is refused (`409 customerErased`) and the ticket of an event is stored as the erase leaves one (`services/assurance/docs/ARCHITECTURE.md` s.10) |
| `order_slas` (`assurance/000005_order_sla.up.sql`, the B2B order clock, `gap-025-assurance-b2b-order-sla`) | `customer_id` (opaque; an open clock holds a B2B organisation's id; a `pending` row (migration `000006`) holds the id of any customer, B2C individuals included, from the placement until the Customer Management lookup succeeds, retried with no cap while that service is down; the id is cleared when the row resolves to `not_b2b`/`unclassified` or a pending row is closed by an end event, so resolved non-B2B rows and tombstones hold none), `order_id`, `saga_id` | D2 | none | open clock: `customer_id` tombstoned, the clock kept (`real-gdpr-erasure-assurance-order-sla`); pending row: erased by customer id and its retry stopped (follow-up of `gap-025-assurance-b2b-order-sla-followups`); `audit.logged_actions` rows keep the pending-time `customer_id` until the redact step |
| `decompositions` (`order-decomposition/000001_init_schema.up.sql:6`) | `customer_id`, `service_order` JSONB (a `SiteID` characteristic is the place id, `services/order-decomposition/docs/ARCHITECTURE.md:188`) | D2 | none | anonymise. **Done** (`real-gdpr-erasure-order-decomposition`): `customer_id` and `service_order.customerId` become a tombstone id and the `SiteID` characteristic is removed; a late order of an erased customer is stored the same way |
| `service_orders` (`service-ordering/000001_init_schema.up.sql:3`), `service_order_items` (`:27`, `characteristics` JSONB with the place id) | `customer_id`, place id | D2 | none | anonymise; **implemented** (`real-gdpr-erasure-service-ordering`): `customer_id` of the customer's orders replaced by one `erased-<uuid>` per erase, the `SiteID` and `Place` characteristics removed from their items, the orders kept as the supporting record of an invoiced product order (4.7); `service-ordering/000010` (ledger) and `000011` (`audit.redact_subject`, actor pseudonymisation on; `service_order_items` audit rows are found by `service_order_id`); outbox rows naming the customer or one of its orders (the activation command holds the place id) scrubbed and moved to `DEAD`; the confirmation is queued in the outbox; an order or retry for an erased customer is stored under a tombstone id without the place, and every write on an anonymised order runs as `system.service-ordering` with no user header (`services/service-ordering/docs/ARCHITECTURE.md` s.10) |
| `services` (`service-inventory/000001_init_schema.up.sql:5`) | `customer_id` | D2 | none | anonymise |
| `products` (`product-inventory/000001_init_schema.up.sql:4`) | `customer_id`, offering, quantity | D2 | none | anonymise; **implemented** (`real-gdpr-erasure-product-inventory`): `customer_id` replaced by one `erased-<uuid>` per erase, the rest of the row kept; `product-inventory/000006` (ledger) and `000007` (`audit.redact_subject`, keeps only ids, offering, quantity, status and dates; `saga_id` is dropped); no outbox, so the confirmation is published directly after the commit and on every redelivery; a late `evt.order.management.completed` of an erased customer is stored under a tombstone owner, and a termination of such a product is still applied; both late writes and the erase itself are audited as `system.product-inventory`, never as the event's user, which may be the customer (`services/product-inventory/docs/ARCHITECTURE.md` s.1.2) |
| `activations` (`service-activation/000001_init_schema.up.sql:5`) | no customer column; `characteristics` JSONB may hold the place id | D2 (indirect) | none | not keyed by customer: no consumer; the place id dangles once geo-address erases |
| `outbox_events` (each service: `assurance/000003_outbox_events.up.sql:7`, `order-decomposition/000001_init_schema.up.sql:20`, `service-ordering/000003_outbox_events.up.sql:7`, `service-activation/000003_outbox_events.up.sql:7`) | payloads carry customer or order ids | D7 | PUBLISHED pruned after 7 days in each (`cmd/server/main.go`) | scrub |
| `audit.logged_actions` | triggers: `agreement/000002_add_audit.up.sql:61`, `assurance/000002_audit.up.sql:62`, `order-decomposition/000002_add_audit.up.sql:61`, `service-ordering/000002_audit.up.sql:62`, `service-ordering/000002_audit.up.sql:64`, `service-inventory/000002_add_audit.up.sql:61`, `product-inventory/000002_add_audit.up.sql:61` | D6 | none | redact |

### 3.13 Services with no personal data

`recommendation` (stateless, no database, `services/recommendation/docs/ARCHITECTURE.md:10`),
`self-service` BFF (no database: it provisions a party and customer from the identity provider's
e-mail, `services/self-service/bff/internal/transport/http/me_handlers.go:166`, and stores nothing),
`product-catalog-management`, `service-catalog`, `product-configurator`, `resource-allocation`,
`resource-inventory` (catalogue, pool and resource data, no customer or person column: their
`name` columns are specification or resource names), and `pricing.price_lookup` / `campaigns`.
The browser holds the access token and nothing else of the platform's data.

### 3.14 Cross-cutting stores

* **Audit** (`audit.logged_actions`, 26 databases): every audited table copies the full old and new
  row as JSON (`audit.if_modified_func`, for example `customer-management/000002_add_audit_log.up.sql:19`),
  with `user_name`, timestamp, transaction id and `query` (`current_query()`; GORM sends bound
  parameters, so values are normally not in it: to be verified per service). Access:
  `REVOKE ALL ... FROM public` (`:3`, `:17`). **No service deletes or redacts audit rows**, and the
  retention task `real-audit-log-retention` is open. #800 changes the function in POCV to leave the
  payment token out of the copy; no other service filters columns.
* **Outbox** (`outbox_events`): PUBLISHED rows are pruned after 7 days (default,
  `<SERVICE>_OUTBOX_RETENTION`) in every service that has an outbox **except pricing**, whose
  PUBLISHED rows are kept (pocv prunes: `POCV_OUTBOX_RETENTION`, `internal/app/app.go:77`; #801,
  `fb9db945`, wired the pruner in the last ones; the shared `pkg/outbox/pruner.go:18`). `PENDING`,
  `FAILED` and `DEAD` rows are never pruned anywhere.
* **Processed-event and dedupe tables**: there is no generic "processed events" table. Idempotency
  is by unique keys on the business tables (customer-engagement above), by the stored result
  (account-payment), by `payment_voids` and `cancelled_product_orders` (`service-inventory/000003_cancelled_product_orders.up.sql:5`, `service-ordering/000006_product_order_cancels.up.sql:5`):
  these hold order or saga ids, no customer id.
  service-inventory's `cancelled_product_orders` and `terminated_service_items` are kept forever by decision
  (`services/service-inventory/docs/ARCHITECTURE.md` s.1: a dead-letter replay has no horizon), so the
  retention sweep (`task/real-data-retention-policy.json`) adds no prune for them.
* **Messages in flight**: `customer.events` and `tmf.events` carry the whole customer entity
  (name, contacts) on `evt.customer.created|updated`; copies wait in consumer queues and in
  dead-letter queues (`q.*.dlq`) until replayed or purged
  (`task/gap-006-dlq-operability-and-topology.json`).
* **Logs**: services log `customerId` (for example `account-payment` `event_handler.go:94`); the
  convention is ids, not names. Log retention is an infrastructure setting outside this repository.
* **Backups**: dumps taken by the backup script contain everything above
  (`docs/BACKUP_RESTORE.md:56`: at least 7 daily and 4 weekly copies recommended).
* **External systems** (outside the platform's databases): the identity provider (Auth0) holds the
  user's e-mail and name; the payment provider holds the method behind every token; the notification
  provider holds delivery logs; the credit bureau holds the enquiries made. Each needs its own
  erasure request (section 4.6, task `real-gdpr-erasure-external-systems`).

## 4. Erasure contract

### 4.1 The event today

`evt.customer.deleted` is published by Customer Management **through its transactional outbox in
the same transaction as the delete** (`handlers.go:452-459`), body `{"id": "<customer id>"}`
(`DeleteCustomerPayload`, `handlers.go:156`; the outbox adds the `user` header only, which the erase strips: see 4.10). The relay
publishes to the topic exchange `customer.events` (`outbox_worker.go`, `EventsExchange`) at least
once, oldest first, in batches (`outbox_repo.go:41`). `scripts/rabbitmq/definitions.json:2179`
binds `q.account.payment` to it; `evt.customer.#` is also forwarded to `tmf.events`
(`services/customer-management/docs/ARCHITECTURE.md:75`). The only consumer is account-payment
(`event_handler.go:80`). The shape is documented for consumers in
`docs/interfaces/account-payment.json:25`; this contract adds `docs/interfaces/customer-erasure.json`
as the platform-wide description.

### 4.2 Meaning (decided)

1. **`evt.customer.deleted` means: erase this customer from every service.** It is published after
   the customer record is gone, so it is the point of no return; there is no "restore".
2. The body stays `{"id"}`. It is **not** extended with the party id or a reason: every service
   keys its data by the customer id, and the id is the only thing a consumer needs.
3. **The person (party) is a separate subject, erased with its last customer (decided by the owner
   on 2026-12-31).** `evt.customer.deleted` itself never erases the party (a person can have another
   customer). Customer Management starts the party deletion instead: in the same transaction as the
   customer's delete it takes a per-party advisory lock, counts the other customers of the person that are
   still active (not `Closed` and not `Suspended`, the same definition as the saga check below,
   `domain.CustomerStatus.KeepsParty`) and, when there are none, queues `cmd.party.initiate_deletion` (`{"id": <party id>}`, no user
   header, no token) in its outbox. The relay publishes it to `customer.events`, which
   `scripts/rabbitmq/definitions.json` forwards through `tmf.party` to `party.commands`;
   party-management runs the party deletion saga (`evt.party.deletion_initiated`, the check by
   Customer Management, `cmd.party.finalize_deletion`), which ends in the hard erase of the party
   (section 3.2). A person with another active customer (for example a business and a private account) keeps
   the party; one whose other customers are only `Closed` or `Suspended` is erased with the last active one; the erasure of that customer, if it is the last, starts the deletion then. The decision
   is atomic with the delete and race-safe (two customers of one person erased at once: the lock
   serialises the two transactions, so exactly one sees no active customer left, never zero). It applies to
   self-service `DELETE /api/customers/{id}` and to staff `cmd.customer.delete`; an erasure that a
   party deletion itself caused (`requested_by = system`: `handlePartyDeleted`, the retry worker) never
   starts one, so there is no loop. The check before the finalise (customer-management's reply to
   `evt.party.deletion_initiated`) still cancels the deletion when a customer was created for the
   person meanwhile. The erasure of the customer is complete when the customer-side confirmations
   arrive; the erasure of the **person** is complete when party-management confirms
   (`evt.privacy.customer.erased` with `service = party-management`): an answer to the data subject
   must wait for both. A person's own deletion request (`cmd.party.delete`) is unchanged: the
   pre-check refuses it while a customer exists, and `handlePartyDeleted` erases the person's
   customers.
4. Every service that holds a column that links to a customer (`customer_id`, or a customer id
   inside JSON) **or** a copy of customer or person data **must consume the event**, even when it
   holds only an opaque id. One uniform rule is easier to verify than a judgement about
   re-identifiability, and the id stays re-identifiable while Customer Management's backups and the
   audit copies exist.

### 4.3 What every consumer does

* Binds its **own durable queue** `q.<service>.customer.erasure` to `customer.events` with the key
  `evt.customer.deleted`, with the dead-letter exchange and DLQ the other consumers use
  (`pkg/rabbitmq`; for example `q.account.payment.dlx`). A queue per service, so one service's
  failure never blocks another's erasure.
* Validates the body: not a JSON object, an id that is not a string, blank or over 255
  characters: **dead-letter without retries** (`rabbitmq.Permanent`, as account-payment does). A
  database failure: **retry** (never acknowledge a failed erase).
* Runs the erase for that customer id as **one local transaction** that contains: the domain
  changes (4.6), the redaction of audit rows (4.8), the scrub of its own outbox rows (4.9), the
  insert of the tombstone (4.5) and the confirmation to publish (4.10). All or nothing, so a crash
  leaves no half-erased customer.
* Acknowledges only after the commit.

### 4.4 Idempotency (decided)

The operation is `erase(customerId)`, a set-based delete or update whose result does not depend on
how many times it ran:

* A second run finds nothing to change and still **succeeds**; it re-publishes the confirmation
  (4.10), because the first confirmation may have been lost.
* **Anonymise replaces the customer id by a fresh random tombstone id** (`erased-<uuid v4>`) per
  service and run, never by a hash or a constant. A hash would be the same in every service and
  would link an erased subject's records across them (pseudonymisation, not anonymisation); a
  constant would collide with unique keys (`billing_accounts.customer_id`, `credit_history`'s primary
  key). A rerun does not match the old id any more, so it creates no second tombstone id.
* A customer unknown to the service (never ordered, already erased, id from another environment) is
  `nothing_found` and a success.
* Within one service the tombstone id is generated once per transaction and applied to every table.

### 4.5 Ordering, redelivery and late writes (decided)

The broker orders messages per queue only, and dead-letter replays, requeues and a second queue
break even that: `evt.customer.updated` can arrive **after** `evt.customer.deleted`. Customer
replicas use last-write-wins on `source_updated_at` (`pricing/000003_replica_ordering.up.sql:13`;
credit-check keeps the earliest date), so a late update **recreates** the row an erase removed.

1. **Tombstone ledger per service**: table `erased_customers(customer_ref text primary key, erased_at
   timestamptz)`, written in the erase transaction. `customer_ref` is
   `hex(HMAC-SHA-256(customerId, ERASURE_REF_KEY))`, not the id: customer ids are chosen by the caller
   on create (`handlers.go:181-183` derives one only when none is given), so they may embed
   something identifying and the ledger must not become a list of them. The key is a deployment
   secret (`ERASURE_REF_KEY`, documented in `docs/PRODUCTION_SECRETS.md`; the kit's `erasure.LoadConsumerKeys` refuses to start without it unless `APP_ENV` is `dev`, `development`, `test` or `local`, and logs a warning when it falls back to the public dev key; unset or unknown `APP_ENV` fails closed). The tombstone is written
   only by an erase that ran; a journal entry (4.11) is not a tombstone and is never a reason for a
   consumer to reject an event, so an intent that is still pending or was voided blocks nothing.
2. **Consumers of `evt.customer.created|updated|stateChange` check the ledger first** (pricing,
   credit-check, account-payment's `SyncCustomer` and account creation, party-management's
   `evt.customer.created` handler) and acknowledge the event without writing when the customer is
   erased.
3. **Late writes**: a command or event that arrives after the erase for an erased customer id (the
   checkout saga of the customer is still running; `evt.order.management.created` redelivered) must
   not recreate a row that carries that id. The service stores the record with its own tombstone id
   when the record is a legal one (D3), and drops it otherwise. A saga in flight when the event
   arrives is allowed to reach a terminal state first; the erase then anonymises it (POCV), and
   the compensation commands it still sends carry no personal data.
4. **Ledger retention (decided 2026-12-28)**: at least the backup retention plus 30 days and never under
   90 days. After that the id can no longer come back from a backup or a DLQ replay.
   **Outcome kept (credit-check, migration `000012_erased_customers_outcome`)**: `erased_customers.outcome` (`erased`, `retained` or `nothing_found`, a CHECK constraint, nullable) holds the outcome of the first erase, so a redelivery after a lost confirmation reports it instead of `nothing_found` derived from its own empty run (`services/credit-check/internal/adapter/repository/erase.go`: `ledgerInsertSQL` writes it, a rerun keeps the first). A row from before `000012` has no outcome and its redelivery derives it from the run. Other services still derive it from the rows of the run (gap for product-inventory: section 5).

### 4.6 Erase or anonymise, per data class (decided; periods in 4.7)

| Class | Action | Examples |
|---|---|---|
| D1 direct identifiers | **Erase**: delete the row, or null the column when the row is a D3 record | contacts, addresses, names, identifications, attachments, free text in tickets, the customer's name in `billing_accounts.name` |
| D2 operational, no legal duty | **Erase**: delete the row | carts, sessions, pending carts, tiers, messages, loyalty, consent records, appointments of a cancelled visit |
| D3 legal records | **Anonymise**: keep the row, replace the customer link by the tombstone id, null or replace every D1 and D4 field in it. Delete when the legal period ends (a retention job, owned by `real-data-retention-policy`) | bills, bill lines, charges, payments, billing accounts, product orders, accepted quotes, signed agreements |
| D4 payment data | **Erase** `payment_methods.token` and `details`, the saga token, and replace `payments.payment_method_id` by `erased`. **Ask the provider to delete the vaulted method** (a port operation, task `real-gdpr-erasure-external-systems`) | |
| D5 credit | **Delete**, unless open arrears or a recent default (4.7, decided 2026-12-28); `credit_exemptions` rows are always deleted (no legal duty, and `reason` is free text) | `credit_history`, `credit_exemptions` |
| D6 audit | **Redact** (4.8) | |
| D7 messaging | **Scrub** and **purge** (4.9) | |

Appointments deserve one note: the visit of an erased customer is kept only as an anonymous slot
(technician time) until the work order's own retention ends, with `place_id`, city and postcode
nulled.

### 4.7 What is kept for legal reasons, and for how long

**Decided by the owner on 2026-12-28**: the deployment is subject to **EU law and the GDPR**, and the
periods below marked decided are adopted as proposed. Only the two credit-history figures are still
labelled **(recommendation)** because the owner gave no value. Two constants of the
mechanism are decided: a retained record is **anonymised** (never kept under the customer's id), and
it is **deleted** when its period ends.

| Record | Where | Period | Basis |
|---|---|---|---|
| Invoices (bills, bill lines) and the charges they were built from | `bills`, `bill_lines`, `charges` | **7 years from the end of the financial year of issue, decided** (accounting and tax duties commonly require 6 to 10 years depending on the member state) | accounting and tax law |
| Payment records (captured, declined and voided payments, the closed billing account) | `payments`, `billing_accounts` | **7 years, decided**, same clock as the invoice they paid: from the end of the financial year of issue. account-payment reads that year end from the deployer's `ACCOUNT_PAYMENT_FINANCIAL_YEAR_END` (`MM-DD`, default `12-31`, a deployer setting and not a fact about the business: set it if the financial year is not the calendar year; the payment date is read in `ACCOUNT_PAYMENT_FINANCIAL_YEAR_TIMEZONE`, default `Europe/Amsterdam`) | accounting law, payment-scheme rules |
| Orders and accepted quotes behind an invoice | `product_orders`, `quotes`, `decompositions`, `service_orders` | **7 years, decided**, anonymised; operational copies in services that do not back an invoice (service and product inventory) are anonymised and follow `real-data-retention-policy` | supporting documents |
| Signed agreements | `agreements` | **7 years after the end of the agreement, decided** (limitation period for contract claims differs widely) | contract and limitation law |
| Credit history | `credit_history` | **Decided 2026-12-28: delete at erasure unless there are open arrears (`arrears_amount` above zero) or a recent default (`defaults_last_24_months` above zero); those rows are kept** on legitimate interest, **under the customer id, restricted to debt recovery and fraud checks, for a limited time, then deleted**. What "recent" means and how long: **(recommendation)** a default in the last 24 months; hold until the arrears are settled, and in any case at most 24 months after the erasure request, then delete. A kept row stops being updated from `evt.customer.created\|updated` and is deleted by a retention job. Confirmation outcome: `retained` when kept, `erased` otherwise | legitimate interest (GDPR Art. 6(1)(f), Art. 17(3)(e)), local credit-reporting rules |
| Proof that an erasure happened | the ledger in 4.10 | the same period as the tombstone ledger (4.5) | accountability |
| Audit rows | `audit.logged_actions` | rows of D3 tables: the table's own period; others: **13 months, decided**; in both cases personal columns are redacted first (4.8). The platform-wide figure belongs to `real-audit-log-retention` | security and accountability |
| Consent records | `privacy_consents` | **deleted with the customer**; the erasure ledger is the proof | n/a |

### 4.8 Audit tables (decided mechanism and periods)

`audit.logged_actions` copies every row, so erasing a table without the audit copies erases
nothing. The trail of **who did what and when** is wanted; the **content of the rows** is not.

* Erasure **redacts in place** and never deletes: for every audit row of the customer, keep
  `schema_name`, `table_name`, `user_name` (unless the service has opted in to the actor
  pseudonymisation below), `action_tstamp_clk`, `transaction_id`, `action`; set
  `original_data` and `new_data` to the projection of the row that keeps only the whitelisted
  non-personal keys of that table (ids, state, amounts, timestamps) with `customer_id` replaced by
  the service's tombstone id, and set `query` to null. A redacted row is marked with
  `"redacted": true`.
* **`user_name` is pseudonymised where a service opts in** (owner decision 2026-12-29). The rule
  is the kit's, and it is **opt-in**: the `PseudonymiseActor` field of `erasure.AuditRedactConfig` (default false,
  which renders the migration byte-identical to the one every erasing service has already applied,
  so their template-match tests are unchanged). For a service that has it on, every
  `audit.logged_actions.user_name` **equal to the erased customer's id** becomes the tombstone id, in
  every audit row of the service, also one whose data names another customer (such a row keeps its data
  and loses only the actor name and the statement text). The customer's own self-service writes
  carried the customer's id as `user_name`, so keeping it would leave the id in the audit trail of an
  erased customer. The match is **exact** and case-sensitive (`user_name = subject`: no pattern, no
  prefix, no case folding); the names of staff, admin and system users (`system.<service>`) are kept,
  since the trail of who did what stays. Because the redaction matches the id as the audit trigger
  recorded it, a service passes the same canonical id it passes to its other statements
  (`erasure.CanonicalCustomerID`, 4.13), and the id must also be **recorded** in that form: shopping-cart
  sets `app.current_user` (the X-User-ID of the consumed message, which the BFF takes from the token
  subject) through `erasure.CanonicalCustomerID`, and so do the other four adopters (task
  `real-gdpr-erasure-audit-user-pseudonymise-services-followups-followups`: order-management, quote and
  product-inventory through the shared `audituser.FromContext`, which canonicalises whatever actor it
  returns, and customer-management in `TransactionManager.RunInTransaction`; `pkg/audituser` imports
  `pkg/erasure`, which imports neither `audituser` nor any third-party module beyond the ones `pkg`
  already requires, so there is no cycle and every other service that uses `audituser` records a uuid
  actor in canonical form too), so a uuid actor in upper case, braced or unhyphenated is
  written lower case and hyphenated, like `customer_id`, and the exact match finds it. A subject that is
  not a uuid (staff, operator) is recorded as given. The alternative, a case-insensitive match in the
  kit's template, would touch all five services and need a new migration each; it was rejected because
  normalising at record time makes the exact match right for shopping-cart, whose self-service writes carry the customer's
  id as actor (decision of `real-gdpr-erasure-audit-user-pseudonymise-services-followups`). **Until a service adopts it, that service keeps
  `user_name`** in the rows it redacts. Adopted by customer-management, order-management,
  product-inventory, quote and shopping-cart (status per service in 5; each by a new migration
  rendered with `PseudonymiseActor: true`, task `real-gdpr-erasure-audit-user-pseudonymise-services`).
* A row matched by `user_name` only (the actor is the customer, the data names another customer)
  has its **`query` cleared** too: the statement text can hold the subject's own bound values (a
  customer's email in an `INSERT`, say), and the row's data stays because it is another person's.
  What else such a row keeps (other columns of the actor's statement) is the follow-up the reviewer
  filed (`real-gdpr-erasure-audit-user-pseudonymise-followups`).
* The audit rows of a customer are found by `original_data->>'customer_id'` or
  `new_data->>'customer_id'` (and `'id'` for the `customers` and `customer_tiers` rows); a
  service with only a person's id uses that column. **Rows of tables dropped since** (customer-management's
  `tax_exemptions`, `applied_billing_rates`) are matched by `table_name`.
* The redaction runs as a `SECURITY DEFINER` function in the `audit` schema
  (`audit.redact_subject(...)`), because the application role has no privilege on the table and
  must not get one (`REVOKE ALL`, `customer-management/000002_add_audit_log.up.sql:3`). The function is created by a
  migration in each service from one template (`erasure.AuditRedactMigration` in `pkg/erasure`, section 4.13).
* The erase transaction runs as the service's system user (`system.<service>`, for example `system.order-management` or `system.shopping-cart`), never as the user in the request that triggered
  it: a self-service deletion carries the customer's own id, so the erase's own audit rows are
  attributed to the system (a service that has opted in to the actor pseudonymisation would rewrite
  one that was not; a service that has not would keep the customer's id as `user_name`).
* New audit rows for an erased customer's tombstoned rows carry no personal data, because the row
  no longer has any. Rows written by the erase itself are the whitelist projection too: the audit
  trigger copies the **old** row on UPDATE, so the redaction runs after the data change in the same
  transaction.
* Audit retention itself is `real-audit-log-retention`'s decision. This contract needs only that its
  prune job keeps working on redacted rows.

### 4.9 Outbox rows, queues and dead letters

* **Outbox**: in the erase transaction, every `outbox_events` row whose payload names the customer is
  **scrubbed**: `payload` replaced by `{"redacted": true}` for rows still `PENDING`, `FAILED` or
  `DEAD` (they would be published or replayed with personal data) and for `PUBLISHED` rows younger
  than the pruner's retention. A scrubbed pending row is moved to **a terminal, never-relayed status**
  instead, so a relay never publishes the empty body. That status is per service: `DEAD` where the
  service's relay already has it (for example appointment, assurance, billing-invoicing, pocv,
  service-ordering), **added where missing** (customer-management, shopping-cart, quote and others
  have only `PENDING`, `PUBLISHED`, `FAILED` as a status value; shopping-cart and order-management have no CHECK constraint on the column, so they need no migration);
  the kit defines it: it is `DEAD` everywhere (`erasure.TerminalOutboxStatus`), added where missing by `erasure.OutboxStatusMigration`, and `erasure.OutboxScrubStatement` uses it (section 4.13). The `evt.customer.deleted` row itself is never scrubbed (it carries only
  the id). Customer Management scrubs its own `evt.customer.created|updated` rows by
  `payload->>'id'`.
  Exception by design, appointment's own choice and not kit behaviour: `erasure.OutboxScrubStatement` scrubs every row of the customer unless the service narrows it with the `Match` field of `erasure.OutboxScrubConfig`. Appointment sets `Match` (`outboxMatch`) to skip rows marked `payload.anonymised: true` (a historical field name; the data is pseudonymous) and relays its cancel events of an erased
  customer's visits that way (3.6). They carry ids, not the customer, but a subscriber holding an earlier `evt.appointment.booked` can still join them to the customer (pseudonymisation, 4.6), so the
  subscribers' own erasure (on `evt.customer.deleted`) is what removes that link. Another service that wants this exception needs its own decision and its own test; it is not inherited.
* **Queues and DLQs**: messages already published carry the customer entity. They are not
  rewritten. The erasure runbook ([`docs/ERASURE_RUNBOOK.md`](../ERASURE_RUNBOOK.md), task `real-gdpr-erasure-customer-management`) lists the
  queues that can hold `evt.customer.*` and `evt.*` with a customer id (`q.account.payment`,
  `q.credit.check...`, the party and pricing queues, all `q.*.dlq`) and **purges** the messages of
  that customer from the DLQs; the live queues are drained by consumption, and tombstone checks (4.5)
  make a late message harmless.

### 4.10 Confirmation and reporting (decided shape)

* **Decided (2026-12-31, `real-gdpr-erasure-appointment-followups`): the outcome of a rerun is
  `nothing_found`, for every service.** A delivery after the one that performed the erase finds nothing
  to change and reports `nothing_found`, even when the first delivery's confirmation was never seen.
  This is safe because the completion ledger counts a service as confirmed on any outcome, and a
  service with an outbox queues the first confirmation (outcome `erased`) in the erase transaction, so
  it cannot be lost after the commit; a service that publishes after the commit and again on every
  redelivery reports `nothing_found` only when the first publication was lost, which still completes
  the ledger. The outcome is therefore not derived from the tombstone ledger.
* Each service publishes one event when its erase transaction commits, **through its outbox when
  it has one** (in the same transaction), otherwise directly after the commit and again on every
  redelivery (idempotent). Exchange `privacy.events`, routing key `evt.privacy.customer.erased`,
  body in `docs/interfaces/customer-erasure.json`:
  `{customerRef, service, outcome (erased | nothing_found | retained), erasedAt, counts {table: rows}}`.
  `customerRef` is the HMAC of 4.5, never the id.
* **Customer Management owns the completion ledger** (`erasure_requests`: `customer_ref`,
  `requested_at`, `expected_services`, `confirmed` per service, `completed_at`). `expected_services`
  is configuration (`ERASURE_EXPECTED_SERVICES`) so a missing consumer is visible. A customer is
  **complete** when every expected service has confirmed. A row is created (state `committed`) only
  after authentication, authorisation and eligibility pass, is the durable retry record of the
  erasure journal's committed intent (4.11 item 2). Its states are `committed` (created),
  `deleted` (set by the transaction that deletes the customer), `completed` (every expected service
  confirmed) and `voided` (cancelled before any delete); `erasure.GuardedDelete` and
  `erasure.GuardedVoid` enforce the transitions (4.11 item 2).
* **Reporting**: metric `customer_erasures_pending` and an alert when a request is not complete
  after **72 hours** (decided 2026-12-28; a data subject must be answered within one month at the
  latest), plus a read-only query by `customer_ref` for the operator who answers the data subject.
  A service whose queue is dead-lettered is the usual reason: the DLQ depth alert
  (`gap-006-dlq-operability-and-topology`) is the first signal.
* The ledger holds the HMAC and the encrypted id (4.11), never the clear id; it is kept as long as the tombstone ledger (4.5).
* **`requested_by` is the KIND of requester, never an identifier**: `self` (the acting user is the
  customer), `staff` (any other authenticated user) or `system` (a service: a party deletion event,
  the replay). For a self-service erasure the acting user is the data subject's own identifier, and the
  ledger is kept, restored from backups and copied into `audit.logged_actions`, where
  `audit.redact_subject` does not reach (the table holds `customer_ref`, not the customer id). A column
  constraint accepts only the three kinds. The token subject of a self-service caller differs from the
  customer id, so such a request reads `staff`: the column is no evidence of who asked. `voided_by` and
  `void_approved_by` hold the operator ids of the `erasure-void` command (staff, never the subject;
  an automatic void records `system.customer-management`).
* **The erase runs as the system user.** Every write of the erase path (the intent, the attempts, the
  delete transaction with its state changes; the replay command runs as `erasure-replay`) is audited as
  `system.customer-management`, whatever user the command carried, so `audit.logged_actions.user_name`
  of the erasure's rows (the `erasure_requests` rows too) never names the data subject. The
  `user` header (X-User-ID on the wire) is stripped from **every outbox row that names the customer**
  (`payload->>'id'`: `evt.customer.deleted` and the created, updated and stateChange rows, whatever their
  status or age) in the delete transaction, so a published `evt.customer.deleted` carries no user. The
  customer's own earlier audit rows and the `user_name` of the changes the customer made become the
  tombstone id (the actor pseudonymisation, 4.8, owner decision 2026-12-29, opt-in, adopted by
  customer-management in migration 18; status in 5): `audit.redact_subject` finds them
  by `user_name` equal to the customer id, whatever the audit table, as long as `user_name` holds the
  customer id (a service whose self-service callers are recorded by a token subject that differs from
  the customer id, `real-auth0-customer-id-claim`, does not match).
* **One committed request per customer id, not per erasure.** A request is reused only while it is
  `committed`; a `deleted` one belongs to a customer that is gone, so a customer created again with the
  same id gets a new request, journal entry and delete (the unique index covers `committed` only).
  A `cmd.customer.delete` redelivered after the delete committed (the customer no longer exists, a
  `deleted` or `completed` request does) answers with that request, so the reply is `deleted` again.

### 4.11 Backups, logs, external systems

* **Backups are not rewritten.** A restore (`docs/BACKUP_RESTORE.md`) brings erased customers back,
  and it also rolls back everything that records the erasure **inside the restored databases**: the
  customer-management completion ledger (4.10), every service's tombstone ledger (4.5) and the
  `evt.customer.deleted` outbox rows. Dumps are taken at least every 6 hours and PITR does not exist
  yet (`docs/BACKUP_RESTORE.md` s.2 and s.8), so **an erasure made after the newest backup would be
  lost with the restore and could not be replayed from any of those tables.** The replay record must
  therefore live outside the restored databases. Rule (decided):
  1. **Erasure journal (the replay record).** An append-only log written **outside Postgres**, in
     durable storage that a restore does not touch and that is copied off the Postgres host. Customer
     Management appends one **request entry** per erasure request: `request_id`, `customer_ref` (4.5),
     the customer id **encrypted** with `ERASURE_LEDGER_KEY` (a key held outside the database and
     outside the journal), `key_version`, `requested_at`, and a `signature`: an HMAC under the same
     key over every other field, so an object planted by anyone who holds the append-only credential
     is recognisable (`erasure.Writer.AppendRequest`). Entries are never updated or deleted before
     the ledger retention of 4.5 ends (backup retention + 30 days, at least 90). Store (decided by the
     owner on 2026-12-28): a versioned, write-once (object lock) bucket next to the off-host backups,
     one object per entry (key `requests/<customer_ref>/<request_id>`, so a retried append is
     idempotent). PITR of the customer-management database is not required.
  2. **A journal entry is a committed intent (decided).** Because the bucket is immutable and replay
     deletes what it finds, an entry must never describe a request that was not going to be carried out:
     * **When to append.** Only after authentication, authorisation and the existence/eligibility
       checks have passed (the customer exists, the caller may erase it, nothing refuses the erasure),
       and immediately before the delete transaction. A request that fails any of those checks writes
       no entry. If the journal cannot be written the request fails and is retried; it is never
       silently skipped.
     * **Order inside Customer Management.** (a) one local transaction records the intent in
       `erasure_requests` (4.10, state `committed`) and, in the same transaction, a retry row in the
       service's outbox; (b) the entry is appended and confirmed; (c) the delete transaction runs.
       Steps (b) and (c) are driven by a **durable retry** (the outbox relay or a worker over
       `erasure_requests` rows not yet `completed`), not by the caller's HTTP request. A caller that
       gives up, or a crash after the append, therefore does not leave an orphan: the retry finishes
       the erasure. The append is idempotent (fixed object key), so retrying it is safe. A restore
       that rolls back the intent row loses the retry row but not the journal entry, which is then
       completed by replay (item 4).
     * **Re-read before the delete (the void-versus-retry race).** The durable retry runs the delete
       through `erasure.GuardedDelete`: in one transaction it re-reads the `erasure_requests` state
       under its row lock (`SELECT ... FOR UPDATE`), does nothing when the request is `voided` (or
       already `deleted`), and otherwise deletes and sets `deleted` in the same transaction.
     * **Non-retryable refusal after the append.** If the delete is refused for a reason that will not
       go away (for example the customer was meanwhile found not eligible), the service appends a
       **void entry** (next point) and marks the request `voided`. Transient failures (database,
       broker, provider) are retried, never voided; they keep the request pending and raise the 72 hour
       alert of 4.10.
     * **Void entries.** The bucket is write-once, so a mistaken or refused entry cannot be edited or
       removed; it is cancelled by appending a **void entry** `voids/<customer_ref>/<request_id>`
       that references the request (`request_id`, `reason`, `voided_by`, `voided_at`, `key_version`)
       and carries an HMAC signature under `ERASURE_LEDGER_KEY` so replay can tell it from a
       planted object. Who may write one: (i) Customer Management's own append-only credential,
       automatically, for a non-retryable refusal after the append; (ii) an **operator** through the
       `erasure-void` command, which needs a named reason and a second approver, runs under the same
       append-only credential and logs `request_id`, operator id and reason to the audit log (4.8,
       ids only) and to the completion ledger. Recommendation (not an owner decision): operators
       use the command rather than a bucket console, so every void is signed and audited; a void is
       itself immutable and is never undone, a wrongly voided request is re-issued as a new request
       with a new `request_id`. The command runs through `erasure.GuardedVoid`, which takes the same
       row lock and **refuses once the delete has committed** (state past `committed`:
       `ErrDeleteCommitted`), so a late void cannot make replay skip a customer that was erased and
       later restored.
  3. **Append first, then delete.** The entry is written and confirmed **before** the delete
     transaction runs. Rejected: writing the entry to a table and shipping it asynchronously, which
     leaves a window in which the erasure exists only in the database a restore rolls back. An
     entry whose delete has not yet finished is **not harmless by itself**: it is only safe because of
     item 2 (committed intent, retried to completion, or voided).
  4. **After any restore, before the platform serves traffic**, the operator replays the journal
     (`docs/BACKUP_RESTORE.md` s.5, step 6). The replay takes **every request entry still inside the
     retention, not only those newer than the backup**: backups are taken database by database,
     one database may be restored alone, and an entry costs one idempotent erase, so no restore-time
     comparison is needed. First it reads the void entries and **skips every voided request**. Replay **ignores and alerts
     on** any object under `requests/` or `voids/` whose signature is missing or invalid, whose
     `key_version` it does not know, or whose object key does not match its `request_id` and
     `customer_ref` (`erasure.Reader.Replay`): a planted request erases nobody, and a foreign or
     unsigned void suppresses nothing. For
     each remaining entry Customer Management deletes the customer if the restored database has it
     again, restores the ledger row, and publishes `evt.customer.deleted`, so every
     consumer re-erases, re-writes its tombstone and confirms, and the external providers are asked
     again (a provider answering `nothing_found` is a success). The command exits when the ledger shows
     every expected service confirmed for every replayed entry; only then is traffic opened.
     * **A customer created again after the request** (same id, `created_at` later than the entry's
       `requested_at`) is a new person's record, not the erased one: replay leaves it alone, restores
       nothing, publishes nothing and logs an error naming the request for the operator. Without the
       ledger key (`-ledger-key-lost`) the request time is unknown and every present customer matching
       the ref is erased.
     * **An unvoided entry whose customer is present and was never confirmed erased** (the request
       crashed after the append, or the restored database predates the retry) is **completed** by
       replay, not skipped. Reasoning: the entry was only written after authentication,
       authorisation and eligibility passed, and the service owed the data subject that erasure; an
       unvoided entry is by construction a committed intent that has not been cancelled. Skipping it
       would leave a requested erasure undone. The reverse mistake (erasing a customer who still
       exists because a request was abandoned) is excluded by item 2, which voids every refused
       request and retries every other one to completion.
  5. **Credentials and key (decided unless marked).**
     * **Two credentials.** The runtime credential of the services can **append** (create objects
       under `requests/` and `voids/`) and cannot read, overwrite or delete, so a compromised service
       cannot read or alter the journal. The **replay command** uses a separate **read-only
       credential** that can list (object versions) and read the bucket and write nothing; it is issued to the operator
       for a restore and revoked afterwards (recommendation: short-lived, issued per restore).
     * **Delete markers.** Object lock does not stop `DeleteObject` from adding a delete marker on a
       versioned bucket: the locked version stays but a plain listing no longer shows the entry, and
       a restore would then not re-erase that customer. The replay therefore lists **object
       versions** and **fails** (and logs each marker at error level) on a delete marker under
       `requests/` or `voids/` (`s3journal.ErrDeleteMarker`); without markers the current version of
       a key is its latest non-marker version. An operator investigates and removes the marker as
       the bucket's administrator before the replay is run again. Tested against SeaweedFS, which
       implements `ListObjectVersions` and delete markers.
     * **`ERASURE_LEDGER_KEY` custody.** A key outside the database and outside the bucket, in the
       deployment's secret store, readable by Customer Management (to encrypt ids) and by the replay
       command (to decrypt), with an offline escrow copy held separately from the backups. Rotation
       (recommendation: yearly and on suspicion): a new key version is added; **each entry records
       its `key_version`**, so entries written under an old key stay decryptable; old versions are
       kept until the last entry encrypted under them leaves the retention.
     * **Losing the key.** The entries can no longer be decrypted. Decided fallback: replay does not
       need the clear id to find a customer that reappeared, because `customer_ref` is a deterministic
       HMAC (4.5, key `ERASURE_REF_KEY`, a different key): it recomputes the ref for the restored
       database's customers, matches them against the entries' `customer_ref` and the per-service
       tombstone ledgers, and deletes the matches. That is slower and needs `ERASURE_REF_KEY`; if that
       key is lost too, replay is impossible and item 6 applies. A lost key must be treated as an
       incident: rotate, record it, and re-derive the refs at once.
  6. **Gap until the journal exists, stated plainly.** Until the journal bucket is operated, an erasure made after the newest backup **is lost in
     a restore and cannot be replayed by the platform**. The operator then has only the identity
     provider's records of deleted users and the support requests that triggered erasures, and must
     re-issue those by hand; this is a known compliance gap, not a supported path. PITR is not required: it would keep only the
     customer-management ledger, not the consumers' tombstones, which the replay recreates.
* **Logs**: no name, e-mail, phone or address in a log line (ids only, as today); retention of
  application logs **30 days** (decided 2026-12-28), set where logs are shipped. A check for direct
  identifiers in log statements is part of each service task.
* **External systems (decided 2026-12-28: deletion is requested by default)**: an erasure sends a
  delete request to each external provider: the identity provider, the payment provider (delete the
  vaulted method behind each erased token), the notification provider (delivery logs) and the credit
  bureau. This is a default step of every erasure, not an opt-in. A failed request is **retried**
  with backoff and, when it still fails, **reported** (it keeps the request pending in 4.10 and
  raises the alert, so it is never silently dropped). Each is a port operation that does not exist
  yet; they are documented in the provider contracts (`docs/interfaces/external/`) by
  `real-gdpr-erasure-external-systems`. Data a provider must keep by law is named in its contract.

### 4.12 Failure handling

An erase that cannot complete is never silently dropped: it is retried, then dead-lettered into
`q.<service>.customer.erasure.dlq`, which pages (DLQ depth alert) and shows as pending in 4.10.
Replaying a dead letter is safe because the erase is idempotent.

### 4.13 Reference example: how a service wires the kit

The kit is `pkg/erasure` (module `tmf/pkg`); its journal adapter is `pkg/erasure/s3journal`, a module
of its own (`tmf/pkg/erasure/s3journal`) because the S3 client is a heavy dependency that must not be a
requirement of `tmf/pkg`, which every service has in its module graph: only customer-management and the
replay command require it. The real-Postgres tests of the SQL templates are likewise in the module
`pkg/erasure/pgtest`. The kit owns no table or queue of a service. A service does these things, in this order; every call below exists
and is tested.

**1. Migrations** (one per service, rendered from the kit's templates, so every service has the same
SQL): the tombstone ledger, the audit redaction function, and, only when the service's relay has no
`DEAD` status, the terminal outbox status.

```go
up, down := erasure.LedgerMigration()                       // erased_customers (4.5)
auditUp, auditDown, err := erasure.AuditRedactMigration(erasure.AuditRedactConfig{
    AppRole: "tmf_quote",                                   // the role the service connects as
    Tables: []erasure.AuditTable{
        {Name: "quotes", Keep: []string{"id", "state", "total"}},          // customer_id is the default id key
        {Name: "customers", IDKeys: []string{"id"}, Keep: []string{"state"}},
        {Name: "tax_exemptions", IDKeys: []string{"customer_id"}},          // a table dropped since: matched by name
    },
})
status, err := erasure.OutboxStatusMigration(erasure.OutboxStatusConfig{ // only where DEAD is missing
    Statuses:           []string{"PENDING", "PUBLISHED", "FAILED", "DEAD"},
    PreviousStatuses:   []string{"PENDING", "PUBLISHED", "FAILED"}, // what the down migration restores
    ExistingConstraint: "outbox_events_status_check",               // the service's real name (default <table>_<column>_check)
})
```

The rendered text is written into the service's `migrations/` as ordinary numbered files (generated
once, reviewed, committed). The relay of a service that adds `DEAD` keeps selecting only `PENDING`
and `FAILED`. The status migration is **two migrations**: `status.Up` drops the service's existing
status CHECK (by `ExistingConstraint`: the service task looks the name up in `pg_constraint`, because
a differently named constraint would otherwise survive and still reject `DEAD`) and adds the new one
`NOT VALID`, which scans nothing; `status.Validate` is a second migration file that validates the old
rows in a transaction of its own, so the table lock of the add is not held through the scan. Roll back
with `status.ValidateDown` then `status.Down`, which restores `ExistingConstraint` with
`PreviousStatuses` (and fails while a `DEAD` row exists: move those rows first).

**2. Start-up**: load the keys, failing closed without them, then build the consumer.

```go
keys, err := erasure.LoadConsumerKeys(os.Getenv) // ERASURE_REF_KEY (docs/PRODUCTION_SECRETS.md)
if err != nil { return err }                     // no key and APP_ENV not dev|development|test|local (unset too): does not start
// customer-management and the replay command load erasure.LoadKeys instead: ERASURE_REF_KEY and ERASURE_LEDGER_KEY
c, err := rabbitmq.NewConsumer(url, "customer.events", "q.quote.customer.erasure")
err = c.Subscribe("evt.customer.deleted", erasure.Handler(svc.Erase))
```

`erasure.Handler` parses the body (`{"id": ...}`): a malformed body, an id that is not a string, blank
or over 255 characters, is `rabbitmq.Permanent` (dead-lettered without retries); any error `Erase`
returns is retried; nil acknowledges, after the commit.

**3. The erase** (`svc.Erase`): one transaction, idempotent. **Canonical ids**: `Keys.CustomerRef`
canonicalises a uuid id (`erasure.CanonicalCustomerID`, lowercase and hyphenated, from exactly four arrival
forms in either case: hyphenated, 32 hex, `{hyphenated}`, `urn:uuid:<hyphenated>`; not `uuid.Parse`'s odd
`x<uuid>y` / `[<uuid>]` forms, which it ignores the first and last byte of; the SQL functions of credit-check,
agreement and party-management and the Auth0 Action accept the same set) before the HMAC,
so one uuid has one ref and an uppercase id cannot pass the tombstone-ledger check; an id that is not
a uuid is used as given. Existing ledgers stay valid for ids the platform generates (`uuid.NewString`,
already canonical), whose refs written before map to themselves. **Exception**: customer-management
accepts a client-supplied id (`payload.ID`), so a ref written from a non-canonical uuid before this
change (upper case, braced, unhyphenated) would no longer match its ledger row. Erasure merged on
2026-12-29 and no ledger holds production rows yet, so nothing is migrated; a ledger that did would
need its refs recomputed from the canonical id. A service whose id column is a `uuid` passes the
canonical id to its statements too (`erasure.CanonicalCustomerID`). Appointment adopted it the same way (`Book`, the list filter, the token's customer and the erase use `domain.CanonicalCustomerID`; migration `000009` rewrites the stored rows and adds a trigger).

```go
func (s *Svc) Erase(ctx context.Context, customerID string) error {
    ref := s.keys.CustomerRef(customerID)               // hex HMAC, never the id; a uuid id is canonicalised first
    tombstone := erasure.NewTombstoneID()               // erased-<uuid v4>, once per transaction
    return s.inTx(ctx, func(tx *sql.Tx) error {
        counts := s.anonymiseAndDelete(tx, customerID, tombstone)       // the service's own tables (4.6)
        tx.ExecContext(ctx, erasure.AuditRedactSQL, customerID, tombstone) // after the data change (4.8)
        tx.ExecContext(ctx, scrubSQL, customerID, erasure.IntervalArg(s.outboxRetention)) // (4.9)
        tx.ExecContext(ctx, erasure.LedgerInsertSQL, ref)               // the tombstone (4.5)
        c, _ := erasure.NewConfirmation(s.keys, "quote", customerID, outcome, time.Now(), counts)
        payload, _ := c.Payload()                                       // the outbox row of the confirmation (4.10)
        return s.insertOutbox(tx, erasure.ConfirmationExchange, erasure.ConfirmationRoutingKey, payload)
    })
}
```

`scrubSQL` is rendered once at start-up with `erasure.OutboxScrubStatement(erasure.OutboxScrubConfig{Match:
"payload->>'customer_id' = $1", Keep: "routing_key = 'evt.customer.deleted'"})`. A service without an
outbox publishes the confirmation after the commit instead (and on every redelivery) with
`erasure.NewConfirmationPublisher(publisher).Publish(ctx, c)`, which strips the identity itself: the
context it publishes with holds no `X-User-ID`, `user` or `Authorization` (it keeps the correlation
id), whatever the caller's context held, so the confirmation of a self-service erasure never carries
the customer's id to the broker. A service with an outbox stores the confirmation without a user. The consumers of
`evt.customer.created|updated|stateChange` run `erasure.LedgerCheckSQL` with the ref first and
acknowledge without writing when it is true (4.5).

**4. Customer Management only: the journal and the guard.** The runtime credential appends, never
reads; the replay command holds the read-only one.

```go
store, _ := s3journal.New(cfg)                          // cfg from s3journal.ConfigFromEnv: the append-only credential
w := erasure.NewWriter(keys, store)
// (a) intent transaction -> erasure_requests row `committed` + retry row in the outbox
// (b) append, confirmed, before the delete; an error fails the request (it is retried)
_, err := w.AppendRequest(ctx, requestID, customerID)
// (c) the delete, driven by the durable retry: re-reads the state under the row lock
err = erasure.GuardedDelete(ctx, txRunner, requestID, func(ctx context.Context) error { return s.deleteCustomer(ctx, customerID) })
// errors.Is(err, erasure.ErrRequestVoided) / ErrAlreadyDeleted: do nothing and acknowledge
// the void command, or a refusal that will not go away:
err = erasure.GuardedVoid(ctx, txRunner, requestID, func(ctx context.Context) error {
    _, err := w.AppendVoid(ctx, requestID, ref, "customer not eligible", "customer-management")
    return err
})   // errors.Is(err, erasure.ErrDeleteCommitted): refused, the customer is already erased
```

The replay command (separate read-only credential, `s3journal.New(readOnlyCfg)`):

```go
set, err := erasure.NewReader(keys, store, alert).Replay(ctx)
// set.Requests: erase each (decrypted CustomerID), set.Voided: skip, set.Rejected: already alerted
// A delete marker under requests/ or voids/ (an admin DeleteObject hides an entry even under object
// lock) makes Replay fail with s3journal.ErrDeleteMarker: it never proceeds on a journal with a hidden entry.
```

**What the kit tests.** The SQL templates run against real Postgres (a `SECURITY DEFINER` function
called by a role with no privilege on the audit table, the real audit trigger's rows, the scrub of
every outbox status), the confirmation against a real RabbitMQ and `definitions.json`, the journal
adapter against a real S3-compatible server with object lock (SeaweedFS in the tests; MinIO is the
usual choice but is not pullable without credentials), and the void-versus-retry race with
concurrent transactions.

## 5. Coverage and follow-up tasks

"Consumes today" is what `origin/main` does with `evt.customer.deleted`. Every task depends on
`real-gdpr-erasure-contract`; every service task also on `real-gdpr-erasure-consumer-kit`.

| Service | Personal data | Consumes today | Task |
|---|---|---|---|
| customer-management | yes (3.1) | publishes; erases its rows | `real-gdpr-erasure-customer-management` (audit, outbox, ledger, completion, party flow, runbook) |
| party-management | yes (3.2) | no `evt.customer.deleted` (the party is the person, not the customer): finalising a party deletion (`cmd.party.finalize_deletion`) hard-erases the person in one transaction (every table, attachment bytes included), redacts audit, scrubs the outbox, writes the ledger and confirms through the outbox; the manual purge goes through the same erase; a start-up sweep erases the parties earlier releases soft-deleted; no consumer queue of its own | `real-gdpr-erasure-party-management` |
| account-payment | yes (3.3) | closes only | `real-gdpr-erasure-account-payment` |
| credit-check | yes (3.4) | yes: deletes exemptions and a clean history, keeps and restricts a history with open arrears or a recent default (retention job), redacts audit, confirms (`retained` when kept) | `real-gdpr-erasure-credit-check`; follow-ups `real-gdpr-erasure-credit-check-followups` |
| customer-engagement | yes (3.5) | no | `real-gdpr-erasure-customer-engagement` |
| appointment | yes (3.6) | yes: cancels the live visits and withdraws their dispatch from the WFM (the customer goes on the ledger first, so a booking is refused while the erase is in flight; each cancel is its own transaction, before the erase transaction, so a slow provider cannot roll the erase back, and a delivery stops starting cancels when its time runs out; a retry carries on; `appointments_cancelled` is counted from the database), then in one transaction sets the customer, order and place links to empty, redacts audit (work orders by order id), scrubs the outbox (except the pseudonymised cancel events of the visits it cancelled, which the relay publishes), writes the ledger and confirms through the outbox; a late booking is refused (`customerErased`, 409) | `real-gdpr-erasure-appointment`, `real-gdpr-erasure-appointment-followups` |
| order-management | yes (3.7) | yes: anonymises orders, redacts audit, scrubs outbox, confirms | `real-gdpr-erasure-order-management` |
| quote | yes (3.7) | yes: deletes unaccepted quotes and priced carts, anonymises accepted quotes, redacts audit, scrubs outbox, confirms | `real-gdpr-erasure-quote` |
| shopping-cart | yes (3.7) | yes: deletes carts and items, redacts audit, scrubs outbox, confirms | `real-gdpr-erasure-shopping-cart` |
| qualification | yes (3.8) | yes, when `QUALIFICATION_ERASURE_QUEUE` is set (off until the chart, compose and gitops set it, `real-gdpr-erasure-qualification-followups`): deletes the customer's sessions, redacts audit, scrubs outbox, confirms through the outbox; a late command is dropped | `real-gdpr-erasure-qualification` |
| geo-address | yes, not customer-keyed (3.8) | cannot: erased by retention and by address id, an operator call | `real-gdpr-erasure-geo-address` (with `gap-025-geo-address-register-retention`) |
| rating | yes (3.9) | no | `real-gdpr-erasure-rating` |
| billing-invoicing | outbox only (3.9) | no | `real-gdpr-erasure-billing-invoicing` |
| pocv | yes (3.10) | no | `real-gdpr-erasure-pocv` |
| pricing | yes (3.11) | no | `real-gdpr-erasure-pricing` |
| agreement | yes (3.12) | yes: anonymises the customer's agreements in place (contract records kept for the legal period), redacts audit, confirms; no outbox | `real-gdpr-erasure-agreement` |
| assurance | yes (3.12) | yes, when `ASSURANCE_ERASURE_QUEUE` is set (off until the chart, compose and gitops set it, `real-gdpr-erasure-assurance-followups`): clears the free text and the customer link of the customer's tickets (kept as operational records), redacts audit, scrubs outbox, confirms through the outbox; a late manual ticket is refused, a late event ticket is stored anonymised; `order_slas` is `real-gdpr-erasure-assurance-order-sla` | `real-gdpr-erasure-assurance` |
| order-decomposition | yes (3.12) | yes, when `ORDER_DECOMPOSITION_ERASURE_QUEUE` is set (off until the chart, compose and gitops set it): anonymises the customer's decompositions, redacts audit, scrubs outbox, confirms through the outbox; a late order is stored anonymised | `real-gdpr-erasure-order-decomposition` |
| service-ordering | yes (3.12) | yes: anonymises the customer's orders, strips the place id, redacts audit, scrubs the outbox, confirms through the outbox | `real-gdpr-erasure-service-ordering` |
| service-inventory | yes (3.12) | no | `real-gdpr-erasure-service-inventory` |
| product-inventory | yes (3.12) | no | `real-gdpr-erasure-product-inventory` (gap: `erased_customers` has no outcome column; `usecase/product.go` derives the outcome from the rows of the run, so a redelivery after a lost confirmation can report `nothing_found`) |
| service-activation | indirect place id (3.12) | no customer key | none: covered by geo-address erasure and outbox pruning |
| recommendation, BFF, catalogues, resource-* | none (3.13) | n/a | none |
| shared pieces | | | `real-gdpr-erasure-consumer-kit`, `real-gdpr-erasure-external-systems`, `real-gdpr-erasure-e2e` |

**Actor pseudonymisation of `audit.user_name`** (4.8) is a kit opt-in
(the `PseudonymiseActor` field), and the "redacts audit" above does not include it: a
service that has not adopted it keeps `user_name` in its audit rows. Status per service:

| Service | Adopted | Task |
|---|---|---|
| customer-management | yes: `user_name` equal to the customer becomes the tombstone | `real-gdpr-erasure-audit-user-pseudonymise-services` |
| order-management | yes: `user_name` equal to the customer becomes the tombstone | `real-gdpr-erasure-audit-user-pseudonymise-services` |
| product-inventory | yes: `user_name` equal to the customer becomes the tombstone | `real-gdpr-erasure-audit-user-pseudonymise-services` |
| quote | yes: `user_name` equal to the customer becomes the tombstone | `real-gdpr-erasure-audit-user-pseudonymise-services` |
| shopping-cart | yes: `user_name` equal to the customer becomes the tombstone | `real-gdpr-erasure-audit-user-pseudonymise-services` |
| agreement | yes: `user_name` equal to the customer becomes the tombstone (migration `000007`; the creation runs with the `X-User-ID` of the consumed event and the signature with the request's identity) | `real-gdpr-erasure-agreement` |
| party-management | yes: `user_name` equal to the party (the person's own writes) becomes the tombstone (migration `000019`); the staff's names are kept; the erase itself is audited as `system.party-management` | `real-gdpr-erasure-party-management` |
| qualification | yes: `user_name` equal to the customer becomes the tombstone (migration `000010`; a write whose acting user is an erased customer is audited as `system.qualification`). The retention job redacts the audit copies of the sessions it deletes by session id (`audit.redact_sessions`, migration `000011`), the anonymous ones included | `real-gdpr-erasure-qualification` |
| credit-check | yes: `user_name` equal to the customer becomes the tombstone (migration `000011`; no customer id is written as actor today) | `real-gdpr-erasure-credit-check-followups` |
| other services | not erasing yet; each adopts it with its own erasure task | |

The subject access export task `real-gdpr-subject-access-export` depends on this inventory; it
should reuse the same per-service table list.

## 6. Decisions and open questions

Recorded on the task (`decisions`, `questions`):

* **Decided**: the event means erase from every service (4.2); the person is a separate subject;
  every service with a customer link consumes; one transaction per service; random per-service
  tombstone id; HMAC ledger; audit is redacted, not deleted; confirmation event and the completion
  ledger in Customer Management; backups replay the erasure from an erasure journal kept outside the restored databases (4.11).
* **Decided by the owner on 2026-12-28**: jurisdiction EU / GDPR; 7 years for invoices, payments,
  orders and agreements (anonymised); 13 months for other audit rows; 30 days for logs; ledger
  retention of backup retention + 30 days (at least 90); 72 hours completion alert; Credit Check
  deletes a former customer's history unless there are open arrears or recent defaults, which it
  keeps restricted for a limited time and then deletes; an erasure requests deletion at the external
  providers by default, with retries and reporting.
* **Decided 2026-12-28**: the erasure journal lives in a versioned write-once (object lock) bucket next to the off-host backups (4.11); PITR is not required.
* **Recommendation (no value decided)**: "recent default" = within 24 months; kept credit rows are
  held until the arrears are settled and at most 24 months after the erasure request.
* **Open questions**: none.

## 7. Not covered

Staff data (technicians, agents: a different data subject), the subject access export
(`real-gdpr-subject-access-export`), consent management beyond deleting the record, cookie and
browser storage, and the retention tasks that implement the periods above
(`real-data-retention-policy`, `real-audit-log-retention`, `gap-025-geo-address-register-retention`).
