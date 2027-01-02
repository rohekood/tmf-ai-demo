# Architecture: Account Payment Service

## Overview
Account Management (TMF666) and Payment Management (TMF676) are the first money components of the
order-to-cash scope (`docs/ANALYSIS.md` s.2.2, owner answer D to Q1, task
`gap-025-order-to-cash-scope`); they are grouped because each is tiny and they are coupled (a payment
is booked against a billing account). One **billing account per customer**, created by consuming Customer Management's
`evt.customer.created` or explicitly over a TMF666 REST API, and read over it, and **payment capture** against a **gateway** (the in-process mock until a real provider's adapter exists), with an
**idempotency key**, over a TMF676 REST API. Hexagonal layout like the other Postgres services
(`internal/core`, `internal/usecase`, `internal/adapter`), PostgreSQL via GORM, golang-migrate
migrations; modelled on `services/agreement`.

**The checkout saga's payment step** (`services/pocv`, `docs/interfaces/billing.json`) is answered by this
service since `gap-025-account-payment-saga-payment-step` (section 5): it consumes
`cmd.payment.transaction.authorize` and `cmd.payment.void` and publishes the replies, instead of
`mock-billing` (now an opt-in stand-in). It also consumes `evt.order.management.cancelled` and gives
the cancelled order's payment back (section 5, "Order cancelled").

The service **consumes** `evt.customer.*` (section 1) and the saga's payment commands (section 5),
and publishes the saga's replies directly and the operator's refund notice through a transactional outbox
(section 3a), so it has supervised consumers (`pkg/rabbitmq`, as `services/agreement`), a publisher, an
outbox relay (`internal/adapter/worker`) with the shared pruner (`pkg/outbox`), and two queues with their
dead-letter chains in `scripts/rabbitmq/definitions.json`.

## 1. Billing accounts
* `POST /tmf-api/accountManagement/v4/billingAccount` with
  `{"name"?, "description"?, "relatedParty":[{"id":"<customerId>","role":"customer"}]}` creates the
  customer's account (201, `Location`); `GET .../billingAccount/{id}` and
  `GET .../billingAccount?relatedParty.id=<customerId>` (plus `offset`, `limit` <= 500,
  `X-Result-Count`) read it. There is no PATCH and no DELETE yet.
* **One account per customer**: `billing_accounts.customer_id` is unique, so a second create for a
  customer is 409 `accountExists` (the insert is `ON CONFLICT DO NOTHING`, so concurrent creates store
  one). Not an idempotent create: a client that wants the existing account reads it with the
  `relatedParty.id` filter.
* The state is `active` when the account is created and then follows the customer (`inactive` when
  it is suspended, `closed` when it is closed or its customer is erased; see "Following the customer" below); no currency is stored on the account (a payment carries its own `unit`).
* **How an account is created (decision).** Two ways, one result: explicitly by POST, and from
  `evt.customer.created` (next section), so every customer gets an account without a caller asking
  (the saga's payment step, `gap-025-account-payment-saga-payment-step`, needs one). Rejected:
  creating it on the customer's first order (needs the order event and an order-to-customer read, as
  Agreement Management does, and the account would not exist for a payment taken before). The customer
  id of a POST is not checked against Customer Management: it is the id the caller says.

### Consuming `evt.customer.created`
* **Contract.** Customer Management writes the event to its transactional outbox with the customer
  entity as the body and relays it to exchange `customer.events` (topic; `scripts/rabbitmq/definitions.json` forwards `evt.customer.#` from it to `tmf.events`, which party-management and pricing bind, see the note below), routing key `evt.customer.created`
  (`services/customer-management/internal/transport/rabbitmq`, `handlers.go`; it also publishes
  `evt.customer.updated` and `deleted`, consumed as described under "Following the customer", and
  declares `stateChange` without publishing it). Only `id` and `name` are read; the rest is ignored (documented in
  `docs/interfaces/account-payment.json`).
* **Topology.** Queue `q.account.payment` bound to `customer.events` with that key, `x-dead-letter-exchange`
  `q.account.payment.dlx` (fanout) to `q.account.payment.dlq`, in `scripts/rabbitmq/definitions.json`;
  `cmd/server/topology_test.go` pins the consumed queue and the bindings against the definitions
  (`pkg/rabbitmq/topologytest`), and the file is in the topology test's recorded seams. Retries and
  dead-lettering are `pkg/rabbitmq`'s: a transient failure is retried 3 times with backoff, then
  dead-lettered.
* **Idempotent per customer id (decision).** The handler calls `EnsureAccount`, which is
  `CreateAccount` with `domain.ErrAccountExists` turned into success. The unique
  `billing_accounts.customer_id` and the `ON CONFLICT DO NOTHING` insert already make the creation
  atomic, so a redelivery, two replicas and the race with POST (either order) store one account: a POST
  after the event is 409 `accountExists`, an event after a POST leaves the POST's account as it is
  (no rename). Rejected: an advisory lock as the payment capture uses (it serialises a lookup, a call
  to a gateway and a save; here there is one atomic insert and nothing else to protect) and a
  processed-events table (the unique key is the dedupe key; a table would only repeat it).
* **What the account gets (decision).** The name is `Billing account of <customer name>` (cut on a
  character boundary to 255; `Billing account of customer <id>` when the event has no name), state
  `active`, no description, and **no currency**: the account stores none (a payment carries its own
  `unit`) and the customer entity has none to give, so inventing one (EUR) would be a guess. The
  customer's status is not looked at (a created customer gets its account).
### Following the customer (`evt.customer.updated`, `stateChange`; `deleted` is the erasure below)
* **Contract (checked in customer-management).** It publishes `evt.customer.updated` with the full
  customer entity (`id`, `name`, `status` Active/Suspended/Closed, ...) for every update, a status
  change included (there is no other way to change a status over its RPC), and `evt.customer.deleted`
  with `{"id"}`. `evt.customer.stateChange` is declared in its constants but never published, so no
  real event carries it today (`TestCustomerManagementPublishesNoStateChangeYet` in `cmd/server` fails when
  customer-management's sources start to reference it, as the reminder to check the body; the binding stays
  until the owner says to drop it; the test reads `services/customer-management` from the repository root it
  finds above its own file, so it needs a full checkout, never a sparse one, and fails with a message saying so
  otherwise); it is consumed all the same (same handler as `updated`, entity body) so
  that publishing it later needs no change here. All four keys are bound from `customer.events` to
  `q.account.payment` in `definitions.json`; `cmd/server/topology_test.go` checks that every key the
  service subscribes to routes to the queue there.
* **Which name is renamed (decision).** `billing_accounts.name_derived` (migration 000003) is true while
  the service made the name up (from an event, or the default of a POST without a name) and false when a
  client chose it with POST. A customer rename renames only a derived account, to the same
  `Billing account of <name>` the created event would give; a chosen name is never touched. Rejected:
  comparing the current name with a name computed from the old customer name (the event does not carry
  the old name, and a customer renamed twice would stop matching), and renaming every account (it would
  overwrite a name somebody chose). Accounts that existed before the migration are derived when their name
  starts with `Billing account of `. **Known limit of that backfill (decision,
  `gap-025-account-payment-customer-created-consumer-followups-followups`):** the heuristic cannot tell a name a
  client chose that happens to start with `Billing account of ` from one the service made up, so such an
  account counts as derived and a later customer rename overwrites its name. Rejected: tightening it with a
  corrective migration (000003 is applied in the environments and is not edited; a new one would have to
  clear `name_derived` on accounts whose name is not `Billing account of customer <customer_id>`, but the
  customer's name, which the other derived names are built from, is not stored here, so it would wrongly
  freeze every account derived from an event, which then never follows a rename). Only accounts that
  existed when 000003 ran are affected; every account created since sets the flag from how its name was made. A customer update without a name keeps the name.
* **Which state (decision).** TMF666 `BillingAccount.state` is a lifecycle: Active -> `active`,
  Suspended -> `inactive`, Closed -> `closed`; an erased customer's account is `closed` (and anonymised, see
  "Erasing a customer"). The account is not deleted with its customer: payments reference it
  (`payments.account_id` is a foreign key) and must stay readable; the retention job deletes it after the
  legal period.
  An Active status reactivates an `inactive` account, but `closed` is terminal: a late or redelivered Active or Suspended update never reopens an account closed by the customer's deletion or a Closed status (the write is `WHERE state <> 'closed'`; closing is unconditional). Rejected: letting Active reopen a closed account (an old event would undo a deletion); deleting the
  account with its customer (loses payment history), and a `suspended` state (not a TMF666 value; the
  account is `inactive`). Any other status string is dead-lettered as malformed.
* **Idempotent, no lost updates.** Rename and state change are each one conditional `UPDATE` (the rename
  `WHERE name_derived AND name <> $new`, the state `WHERE state <> $new`, plus `AND state <> 'closed'` unless it closes) writing only its own column, so
  a redelivery, two replicas, and a rename racing a state change are no-ops or independent writes, and
  there is no read-modify-write. A customer without an account (a customer that predates this service,
  or an event before the created event is processed) is acknowledged and ignored.
* **Malformed events** (not JSON, a field of the wrong type, a blank id, an unknown status) are
  dead-lettered (`rabbitmq.Permanent`); a database failure is retried like the created event.
* **Not done:** event ordering is not enforced beyond closed being terminal (an old `updated`
  redelivered after a newer one can move an `active`/`inactive` account back; the events carry no
  version).

* **One event, three consumers.** Customer Management publishes to `customer.events` only. This
  service binds that exchange directly; party-management (`party.events`) and pricing
  (`q.pricing.customer.sync`) bind `tmf.events`, which receives `evt.customer.#` through the
  exchange-to-exchange binding `customer.events` -> `tmf.events` in `definitions.json` (fixed by
  `gap-025-customer-created-exchange-mismatch`; before it only this queue received the event from
  the real publisher). `customer-management/internal/infrastructure/postgres/outbox_topology_test.go`
  pins that all three queues are reached from the publisher's exchange.
* **Malformed events are dead-lettered** (`rabbitmq.Permanent`, no retries): a body that is not a JSON
  object, an `id` or `name` that is not a string, or a missing, blank or over-long (255) id. A database
  failure is returned and retried.

### Erasing a customer (`evt.customer.deleted`, `real-gdpr-erasure-account-payment`)
Contract: `docs/architecture/PERSONAL_DATA.md` section 4; rows: section 3.3. The event used to close the
account only; the customer's name and id stayed for ever. It now erases the customer in one local transaction
(`repository.Eraser.EraseCustomer`, behind `handler.ErasureHandler` and `erasure.Handler`):

* **Consumption.** A body that is not `{"id": <string of 1-255 characters>}` is dead-lettered without
  retries (`rabbitmq.Permanent`); a database failure is retried and never acknowledged; the ack follows the
  commit. **Queue (decision).** The contract wants a queue of its own, `q.account-payment.customer.erasure`, so one failing
  consumer never blocks another's erasure. `scripts/rabbitmq/definitions.json` (shared) does not declare it and
  the broker's queues are declared passively in production, so the service reads the queue from
  `ACCOUNT_PAYMENT_ERASURE_QUEUE`, **default `q.account.payment`**: that queue is already bound to
  `customer.events` for `evt.customer.deleted`, so the service starts on today's topology and erases from the first
  deploy. Rejected: defaulting to the contract's name (a passive declare of a queue that does not exist stops
  the service in production until a shared file is changed) and declaring the queue from the service (the
  topology is owned by `definitions.json`). Switching is two steps, in this order: add the queue, its
  dead-letter exchange and DLQ and the binding `customer.events` -> `q.account-payment.customer.erasure` for
  `evt.customer.deleted` to `definitions.json` and gitops (follow-up
  `real-gdpr-erasure-account-payment-followups`), then set the variable; the customer queue then no longer
  subscribes to the key (a message of it that is still queued there is acknowledged without a handler, the
  binding to be removed with the switch).
* **What the transaction does**, as the system user (`system.account-payment`), under the customer's advisory
  lock: (1) scrubs the outbox rows that name the customer or his account (`payload->>'customerId'`, or a
  `billingAccountId` of his account: the refund notice) with `erasure.OutboxScrubStatement`: stored `X-User-ID`
  headers are nulled, payloads become `{"redacted": true}`, a row still to be relayed becomes `DEAD`, which the
  relay never selects; (2) **billing_accounts** (kept for the legal period): `customer_id` becomes a tombstone id
  (`erased-<uuid>`, fresh per run), `name` "Erased billing account", `description` empty, `name_derived` false (a late
  customer update cannot rename it), `state` closed, `erased_at` set; (3) **payments** (kept: amounts, currency, status,
  `gateway_reference`, dates, bill link, the idempotency key): `payment_method_id` becomes `erased` (D4: the provider
  token), `name` and `description` (free text) are cleared, and `request_hash`, which fingerprints the token and the text
  and so is a dictionary oracle for them, is replaced by a hash of the payment id; (3b) **recurring_payment_consents** (section 3c; kept with the payments as the proof
  of what the customer agreed): `payment_method_ref` (the same token) becomes `erased:<consent id>` (one value per row: a shared one would collide on the standing index, 23505, when an account holds two standing consents for different cards, and roll the erasure back), the text version, times, channel and
  order stay; (4) the audit rows are
  redacted in place (`audit.redact_subject`, after the data change because the trigger copies the old row; a payment
  has no customer id, so its audit rows are matched by the account id, which becomes the tombstone, and the whitelist
  keeps ids, amounts, status, dates; a consent's audit rows are matched the same way and keep ids, text version, channel, order
  and times, migration 000012); `audit.logged_actions.user_name` equal to the customer (the customer's own
  writes) is pseudonymised (`PseudonymiseActor`, 4.8, adopted here: migration 000009); the function finds a subject's audit rows
  through five expression indexes on `audit.logged_actions` (`original_data ->> 'account_id'` and `'customer_id'`, the same on
  `new_data`, and `user_name`; migrations 000013 to 000017, one `CREATE INDEX CONCURRENTLY` file each, the kit's
  `AuditRedactIndexMigrations`) instead of reading every audit row (measured by the kit: 4 to 6 s over 1 000 000 audit rows scanning,
  13 to 24 ms indexed), and migration 000018 re-renders it with `IndexedLookup`. Rolling back past 000018 needs nothing: the
  older function is correct with the indexes, only slow; a failed index build leaves an `INVALID` index to drop by hand
  (MIGRATIONS.md s.3); (5) the tombstone ledger row;
  (6) the confirmation `evt.privacy.customer.erased` in the outbox, with the correlation id and no user. The relay publishes
  it to `privacy.events` (`OutboxWorker.exchangeFor`), the service's own events to `ex.domain.billing` as before.
* **Idempotent.** A second delivery finds no account of the id (it carries a tombstone id now), changes nothing,
  mints no second tombstone and confirms again with outcome `nothing_found`; an unknown customer is `nothing_found` and
  is written to the ledger too. The id is matched as the event gave it, in canonical form (a uuid in lower case with
  hyphens) and, for an account stored in upper case, case-insensitively (decision: the column is text and rows keep the
  id as the creating event or POST gave it; rejected: rewriting every stored id in a migration, which could collide with
  the unique `customer_id`). Braced and unhyphenated forms of a stored uuid are not matched.
* **Late events (4.5).** The ledger is read with the customer's lock before an account is created, so a create
  racing the erase either commits first (and is anonymised) or sees the ledger: `EnsureAccount` (the created event) acknowledges
  and writes nothing, POST billingAccount is 409 `customerErased`, `SyncCustomer` (updated, stateChange) is a no-op for a
  ledger customer. A saga or capture for an erased customer finds no account of that customer id; an anonymised account is
  `closed`, so it takes no new charge, and a replay of an old capture is 422 `idempotencyKeyReused` (the stored request
  fingerprint is gone).
* **What is kept, and why (decision, 4.6 and 4.7).** The payments and the closed account are accounting records (payment
  records: 7 years, decided by the owner 2026-12-28), so they are **anonymised, not deleted**. Rejected: deleting them at
  once (accounting and payment-scheme duties), and keeping them under the customer's id or a hash of it (a hash links the
  records across services, 4.4). The money fields, the gateway reference and the dates stay: they identify no person
  without the token.
* **Retention job.** `usecase.PurgeErased` runs at start and every `ACCOUNT_PAYMENT_RETENTION_INTERVAL` (default 24h): it
  deletes the payments of anonymised accounts whose financial year (the one that holds the payment date, 4.7) ended
  `ACCOUNT_PAYMENT_RETENTION_MONTHS` ago (default and minimum 84: the period can be made longer, never shorter than the legal
  one), then the anonymised accounts that have no payment left and were created that long ago. Only accounts with
  `erased_at` are ever touched: a customer who exists keeps everything. The deletes are audited as the system; the audit
  rows already hold anonymised data. A consent is deleted with its account (`ON DELETE CASCADE`), so the proof
  outlives nothing it proves. The financial year ends on `ACCOUNT_PAYMENT_FINANCIAL_YEAR_END` (`MM-DD`, default
  `12-31`): a **deployer setting, not a fact about the business**: the default is the calendar year until the deployer says
  what the financial year is, and a deployer whose year ends on another day must set it, or the job counts from the wrong
  day (deleting a payment up to 11 months early cannot be undone). The year end is a local business date, so `payment_date` (a
  timestamp without time zone, written in UTC) is read in the zone `ACCOUNT_PAYMENT_FINANCIAL_YEAR_TIMEZONE` (IANA name, default
  `Europe/Amsterdam`; an unknown name stops the start): a payment at 23:30 UTC on 31 December is 1 January in Amsterdam and belongs
  to the next year. The cutoff is the local midnight after that year end, converted back to UTC and compared with the job's UTC clock,
  plus the retention months. Rejected: reading the date in UTC (a payment made in the last hour or two of the year would be deleted a year early). An impossible day (`02-30`, `04-31`) or any other
  form stops the start; `02-29` is accepted and means the last day of February (29 February in a leap year, 28 February
  otherwise). The start logs the effective clock (`payment retention clock`). Rejected: counting from the erasure date (the clock of the legal duty is the
  invoice's, and an old payment would be kept 7 more years).
* **Not here.** Asking the payment provider to delete the vaulted method (D4, task `real-gdpr-erasure-external-systems`);
  the platform-wide audit retention (`real-audit-log-retention`); the ledger's own retention (4.5).
* **Deployment.** The service needs `ERASURE_REF_KEY` (`docs/PRODUCTION_SECRETS.md`; without it it starts only with
  `APP_ENV` dev, development, test or local) and, for the confirmation to be delivered, `privacy.events` and the queue of Customer
  Management in the broker (already in `definitions.json`). Chart and compose values for the key are a follow-up
  (`real-gdpr-erasure-account-payment-followups`).

## 2. Payment capture
`POST /tmf-api/paymentManagement/v4/payment` with header `Idempotency-Key` and body
`{"name"?, "description"?, "amount":{"unit":"EUR","value":12.50}, "account":{"id":"<billingAccountId>"},
"paymentMethod":{"id":"<token>"}, "paymentItem"?:[...]}`; `GET .../payment/{id}` and
`GET .../payment?account.id=<billingAccountId>` read payments.

* **Money**: `amount.value` is a plain positive decimal with at most two fraction digits (no exponent,
  at most 999,999,999.99), parsed from the JSON number's text, never through a float, and stored as
  integer minor units (`amount_minor BIGINT`) and rendered back exactly from them with integer arithmetic (`12.50`, `0.01`; never a float). A value that would need rounding is 400, not rounded.
  `unit` is an ISO 4217 code (three upper-case letters; not checked against the list).
* **The bill a payment pays (decision, `gap-025-invoicing-payment-allocation`).** A payment made after checkout can name the customer bill it
  pays with the TMF676 `paymentItem`: `[{"item":{"id":"<customerBillId>","@referredType":"CustomerBill"}}]` (at most one item, a UUID, referred type
  `CustomerBill` or absent: anything else is 400). It is stored (`payments.bill_id`, migration 000006, NULL for a payment that names none, as the
  checkout payments do), echoed as `paymentItem`, and added to the request fingerprint **only when present**, so every stored payment still replays
  with the same hash. Account Payment does not call Billing and does not check the bill exists: Billing reads the payments (pull,
  `services/billing-invoicing/docs/ARCHITECTURE.md` s.2) and allocates the captured ones that name a bill (s.4a). Rejected: a payment event
  (no consumer needs to be told; a later notice, `evt.payment.refunded`, exists only for refunds, section 3a), and a bill id on the account (a payment, not the account, pays a bill).
* **Status**: `done` (captured), `declined`, `voided` (a captured payment the saga undid, section 5) or `refunded` (a captured payment given back in full because its order was cancelled, section 5; `refunded_at` and `refund_reference` are stored);
  a decline is a stored result (201, `statusReason`), not an HTTP error. `authorizationCode` is the
  gateway's reference.
* **Payment method (decision, `real-payment-method-tokenization`).** `paymentMethod.id` is the provider's token as the saga received it from the customer's hosted capture, never a card number: `CaptureRequest.Validate` refuses a value that reads as one (`paymenttoken.LooksLikeCardNumber`, 12 to 19 digits, dashes allowed). The mock gateway logs it masked (`paymenttoken.Mask`), never whole.
* **Mock gateway (decision).** `internal/adapter/gateway`, an in-process adapter behind
  `ports.Gateway`: deterministic, stateless, no network. It captures up to 1000.00 and declines above
  (the limit `mock-billing` uses) and always declines payment method `pm-declined`, so a decline can be
  provoked with a small amount; the decline reasons are the codes `AmountAboveThreshold` and
  `PaymentMethodDeclined` (the saga's decline events carry them); the reference is `mock-` plus a hash of account and key.
  `Void(reference)` gives a capture back, idempotently, and `Refund(RefundRequest)` gives money back
  under the refund's own idempotency key (`refund-<payment id>`), refusing a sum above the capture. Rejected: a
  new mock container (the task says none), and calling `mock-billing`: it is a RabbitMQ-only stand-in
  for the saga (commands in, events out, keyed by saga id) with no HTTP endpoint, so reusing it would
  need a new request-reply contract on the saga's exchange. A real provider replaces the adapter behind
  the same port; the per-key lock below already makes the call happen once under concurrency.
* **The gateway is an external system (decision).** `ports.Gateway` has a provider contract,
  `docs/interfaces/external/payment-gateway.md` (capture, void, idempotency key, SCA/3DS, error
  mapping, timeouts, what the mock does not do), and a contract test every adapter must pass,
  `internal/core/ports/gatewaycontract` (the mock passes it in `internal/adapter/gateway`). The
  adapter is chosen by `GATEWAY_PROVIDER` (`mock`, the default and the only value until a real
  adapter exists; anything else stops the start). With `APP_ENV=production` (or `prod`) the mock is
  refused unless `GATEWAY_ALLOW_MOCK=true` (then a warning is logged); the check runs before the
  database and the broker are opened (`cmd/server/gateway.go`, as geo-address does for its GIS).
  `docker-compose.yml` and the Helm chart (`env.appEnv`, `env.gatewayProvider`, `env.gatewayAllowMock`, empty by
  default and then unset) forward the three variables, and `GATEWAY_TIMEOUT` (`env.gatewayTimeout`); the tmf-gitops values do not set them yet. **Refund** is on the port since
  `real-payment-refund-on-cancel` (decision), added with its caller (section 5, "Order cancelled"), the
  mock and a case in the contract test (`gatewaycontract.Fixture.Refund`). **Every gateway call is
  bounded (decision):** `Capture`, `Void` and `Refund` each run under a context deadline,
  `GATEWAY_TIMEOUT` (default 10 s, a Go duration, refused at 30 s or above, the consumers' message
  timeout), because they run inside the payment lock's transaction, which holds an advisory lock and a
  connection; a call cut off by it stores nothing and is retried with the same key
  (`usecase.WithGatewayTimeout`; the pattern of `APPOINTMENT_WFM_TIMEOUT` in appointment). Rejected:
  no deadline (a hung provider would pin the lock and a pool connection until the 30 s message
  timeout, per message), and leaving it to each adapter (the platform's own transaction is what needs
  the bound). Rejected: a startup flag per environment other than `APP_ENV` (the BFF and geo-address already
  read it). `mock-billing` (pocv) is not an adapter of this port: it replaces the saga consumer as a
  whole (`SAGA_PAYMENT_CONSUMER=false`), so the refusal does not apply to it; it is retired in the
  cluster by `gap-025-account-payment-saga-cluster-enable`.
* **Idempotency (decision).** The key is scoped to the billing account: `(account_id,
  idempotency_key)` is unique in `payments`. Every stored payment carries `request_hash`, a SHA-256 of
  the account, name, description, payment method, currency and amount in minor units (not the key).
  * New key: the gateway is asked, the result is stored, **201** with `Location`.
  * Same key, same request: the stored payment is returned unchanged, **200** with
    `Idempotent-Replayed: true`; the gateway is not asked again (also for a declined payment).
  * Same key, another request: **422** `idempotencyKeyReused`. 422 (not 409) follows the IETF
    Idempotency-Key draft; 409 is left for a request that is still in flight, which cannot happen here
    because the mock answers synchronously.
  * Concurrent requests with one key (also across replicas) are serialised by a Postgres
    `pg_advisory_xact_lock` on a hash of `(account_id, key)`, held around lookup, gateway call and
    save, so the gateway is asked once: the others wait, then find the stored payment and are judged
    against it like a later retry (replay 200, or 422 for another body). The lock is released when
    the transaction ends or the connection dies, so a crashed request never blocks the key; a waiter
    stops waiting when its request context ends. Rejected: a pending claim row (needs a crashed-claim
    timeout and a 409 "in progress" response for waiters, a new contract state) and a plain
    `ON CONFLICT DO NOTHING` (kept as the last-line guard, but it lets every racer reach the gateway).
    The lock holds one pooled connection per waiting request, bounded by the server's concurrency.
  * **Lock order (decision).** Inside the lock transaction `CapturePayment` reads the account with
    `LockAccount` (`SELECT ... FOR SHARE` on the account row), so the customer consumer's state `UPDATE`
    of that row waits for the capture, and a capture that starts after the update commits sees the new
    state (an `inactive` or `closed` account is refused). The order is always **advisory lock, then account
    row**; the state change and the rename take only the row, so there is no cycle. A later writer that
    takes the account row lock before the advisory lock (or a second row lock in the other order) would
    deadlock against a capture: keep the order. The consumer's `UPDATE` waits for the gateway call's
    duration, which is why `GATEWAY_TIMEOUT` (see "The gateway is an external system") stays well
    under the consumers' 30 s message timeout; a real adapter must not lengthen it, and a message whose
    `UPDATE` is still blocked at 30 s fails transiently, is retried 3 times with backoff and is then
    dead-lettered.
  * A gateway error stores nothing (500), so the retry with the same key asks the gateway again.
  * The header is required: missing or malformed (1-255 visible ASCII characters) is 400. An unknown or
    non-UUID account is 422 `unknownAccount`.
  * A new key on an `inactive` or `closed` account is 422 `accountNotActive` and asks the gateway nothing
    (422, like `unknownAccount`: the body names an account that cannot take the charge). A key that
    already captured is still replayed (200) after the account closed: it is the stored result, not a new charge.
* Both writes are audited (`audit.logged_actions`, triggers on `billing_accounts` and `payments`) as
  `system.account-payment`: the REST API carries no identity yet.

## 5. The saga's payment step (`gap-025-account-payment-saga-payment-step`)
`internal/adapter/handler/saga_handler.go` is a RabbitMQ adapter over two use cases
(`AuthorizeSagaPayment`, `VoidSagaPayment`, `internal/usecase/saga.go`). Queue `q.account.payment.saga`
(dead-letter chain `.dlx`/`.dlq`, in `definitions.json`) is bound to `ex.domain.order` with
`cmd.payment.transaction.authorize` and `cmd.payment.void`; replies go back to `ex.domain.order`.
`SAGA_PAYMENT_CONSUMER=false` switches the consumer (and the publisher) off, for a deployment that still
runs `mock-billing`; the Helm chart defaults it off (`sagaPayment.enabled`) until the cluster's broker
topology carries the queue.

* **Why RabbitMQ and not REST from pocv (decision).** The saga is asynchronous and outbox-driven and
  reacts to reply events; the commands and replies of `billing.json` already describe exactly this
  provider. An adapter here leaves pocv and the contract untouched (pocv only adds the optional
  `customerId` to the command and rounds the amount to cents) and keeps its late-reply and timeout
  compensation (design 04, section 4.4) as it is. Rejected: a REST call from pocv's outbox worker (a
  second delivery mechanism, an HTTP client with its own retries and timeouts, a new way to turn the
  answer into a reply event, a hard dependency on this unauthenticated API's address) and changing the
  saga's contract to request/response (every provider and the compensation would change).
* **Authorize.** The command names the saga (`sagaId`, the idempotency key), the customer
  (`customerId`), `amount:{value,currency}`, `paymentMethodToken`, `description`. The value is read
  from the JSON text, never a float. The customer's account is looked up by customer id and the amount
  is captured exactly as `POST payment` does (`CapturePayment`, same lock, same stored result), with
  `Idempotency-Key = sagaId`, name `Checkout`. A redelivered command, or a retry after a failed reply
  publish, finds the stored payment and answers again; the gateway is asked once. The answer is
  `authorized {sagaId, transactionId = the gateway reference}` or `declined {sagaId, reason}`:
  `AmountAboveThreshold`/`PaymentMethodDeclined` (gateway), `InvalidAmount` (missing, null, negative,
  more than two fraction digits), `InvalidRequest`, `BillingAccountNotFound` (no account for the
  customer, or no customer in the command), `BillingAccountNotActive`, `SagaVoided`,
  `IdempotencyKeyReused`. A zero amount is a free cart: authorised (`free-<sagaId>`) with no payment row
  and no account needed, as `mock-billing` did. Only a failure to produce an answer (database, gateway
  down, broker) is an error and is retried; a command with no usable `sagaId` is dead-lettered.
* **No outbox for the saga's replies (decision; the operator's refund notice has one since
  `gap-025-invoicing-payment-reversal-trigger-followups`, section 3a, which supersedes the blanket "no outbox"
  decision recorded here before).** The payment is stored before the reply is published; a reply that fails
  makes the command retry (3 times with backoff, then the DLQ) and the retry re-answers from the
  stored payment. An outbox would add a relay for a state the payment row already is.
  Rejected: the outbox for these replies, because the command's own idempotency gives the same guarantee. That
  guarantee does not exist for the operator's refund, which has no message to redeliver (section 3a).
* **Void.** `cmd.payment.void {sagaId, reason}` records the saga id in `payment_voids` and then, for
  every payment stored under that key, asks the gateway to `Void` the reference and moves the payment
  `done -> voided` (one conditional UPDATE). The result is `voided`, `already_voided` (a repeat; nothing
  is voided twice) or `not_authorized` (no payment, or only a declined one), always answered. Void is
  not a refund of settled money: the mock gateway has no settlement; a real provider adapter maps it to
  its void/reversal. Not exposed over REST (the API has no authentication; voiding moves money).
* **A late authorize after a void (decision).** Void and authorisation of one saga take the same
  Postgres advisory lock (on the saga id alone: a void does not know the account), and a void leaves a
  row in `payment_voids` even when nothing was captured yet. So the two orders both end with no money
  captured: authorize first, void second gives it back (`voided`); void first, authorize second is
  declined `SagaVoided` and captures nothing. `mock-billing` could only void an authorisation if the late
  `authorized` reply reached pocv; here it does not depend on that. Rejected: voiding only what exists
  (leaves the overtake case to the reply), and keeping the tombstone in the payments table (a payment
  needs an account and an amount that a void does not have).
* **Order cancelled (`real-payment-refund-on-cancel`).** `evt.order.management.cancelled {sagaId,
  orderId, customerId, result, reason?}` (published by Order Management through its outbox; `sagaId` is
  the order's own saga, the idempotency key of its payment) is consumed from the same queue
  `q.account.payment.saga` (binding `ex.domain.order -> q.account.payment.saga` for the key, in
  `definitions.json`; `TestDefinitionsBindTheCustomerEventFlow` and `TestRun_EverySubscribedKeyIsBoundInDefinitions` in `cmd/server/topology_test.go`, and `TestDefinitionsBindThePaymentCommandsToAccountPayment` in `pkg/rabbitmq`, pin it).
  `HandleOrderCancelled` acts on `result` `cancelled` and `already_cancelled` (a repeat re-delivers the
  cancel, which also repairs a lost first event) and ignores `not_found`. `CancelSagaPayment` runs under
  the saga's lock (the one authorise and void take), so a cancel racing either is serialised with it:
  * a **`done` payment is refunded in full** through `Gateway.Refund` (key `refund-<payment id>`, reason
    `OrderCancelled`), then moved `done -> refunded` (`RefundPayment`, one conditional UPDATE, with
    `refunded_at` and `refund_reference`), and `evt.payment.refunded {sagaId, orderId, paymentId, result:
    refunded, amount, reference}` is published. If storing fails after the gateway answered, the retry
    finds the payment still `done` and asks again with the same key, so the provider refunds once;
  * a **redelivery** finds `refunded`, asks the gateway nothing and publishes the same event with result
    `already_refunded` (this also re-publishes after a lost publish);
  * a payment the saga's **compensation already voided** (`cmd.payment.void`, pocv's timeout path, which
    also makes Order Management cancel a late order) is left alone: `evt.payment.voided
    {already_voided}`. In the other order, a void after the refund finds `refunded` and answers
    `already_voided` without calling the gateway's `Void`: the money is never given back twice;
  * when **nothing was captured** (the cancel arrived before the capture result, a declined payment, a
    free cart) there is nothing to refund: the saga id is recorded in `payment_voids` (as a void does),
    so the capture that is still on its way is declined `SagaVoided`, and `evt.payment.voided
    {not_authorized}` is published.
  **Void versus refund (decision):** the platform chooses by what it stored, not the caller: captured is
  refunded, never voided (there is no separate authorisation here, and a settled capture needs a
  refund), nothing captured is recorded. Rejected: calling `Void` and letting the provider decide
  (the platform could not tell whether money moved, and the compensation's `Void` would then double
  up with the cancel's), and a refund of an uncaptured saga (nothing to refund, and it would leave a
  late capture free to take money for a cancelled order).
  **Partial cancel (decision):** none exists. `cancelProductOrder` names an order, not items or an
  amount, so the refund is always the payment's full amount; the port and the mock handle partial
  refunds and the contract test pins the sum rule, but no status or table tracks a sum, which
  the first partial caller adds. A refund the gateway definitely **refuses** (`Refunded false`, for
  example beyond the capture) is `domain.ErrRefundDeclined`: logged at Error and dead-lettered to
  `q.account.payment.saga.dlq` for an operator, the payment stays `done`; a gateway that does not
  answer, answers after `GATEWAY_TIMEOUT` or a storage failure is retried (3 times with backoff, then
  the DLQ), with the transaction rolled back. **No outbox for this path** (kept on purpose, see
  section 3a for the one that has it): the refund is stored before the event is published, and a failed publish
  retries the whole message, which finds the stored refund and publishes again, so a consumer of
  `evt.payment.refunded` must tolerate a duplicate. Moving it onto the outbox was considered and left: the broker's own
  redelivery of `evt.order.management.cancelled` already makes the loss recoverable without anyone, and the handler's
  answer shape (refunded or voided by outcome) would have to move into the use case for no gain.
  Billing and Invoicing consumes `evt.payment.refunded` (section 3a); a customer notice is a follow-up. The cluster does
  not run this path until `sagaPayment.enabled` is on and the tmf-gitops topology carries the queue
  and this binding (tmf-gitops is on hold). Not done: a cancellation fee, and the pro-rata credit for
  a terminated product (Billing credits the unused days on the next bill, `real-product-termination-refund-policy`; a credit balance stays as account credit; refunding it on request or account closure, as a partial refund, is `real-product-termination-credit-payout`).
* **Missing billing account (decision).** Declined `BillingAccountNotFound`, not an error and not a
  retry: accounts come from `evt.customer.created` (and its backfill), so a missing one is a customer
  the service does not know, which a retry cannot fix. The saga takes its decline path.
* **Amount.** The recurring gross only: the one-time install fee is not added
  (`gap-008-onetime-fee-payment` is an open owner question: first payment or a payment of its own).
  The shape fits both: a larger `amount.value`, or a second command with its own key. Credit-exempt
  customers in a currency without limits are an open owner question about credit, not payment, and
  unchanged here.

## 3. Interfaces
Contract: `docs/interfaces/account-payment.json` (pinned by
`internal/adapter/handler/contract_test.go`). Errors are `{code, reason}`: 400 `badRequest`, 404
`notFound`, 409 `accountExists` / `customerErased` / `notRefundable`, 409 `noPaymentMethod`, 409 `noConsent` / `consentWithdrawn` / `consentAfterBill` (section 3c), 422 `unknownAccount` / `accountNotActive` / `idempotencyKeyReused` / `notBillPayment` / `refundDeclined`, 500 `internalError`.

**Authentication: three groups of routes only.** The operator's refund of a bill payment (section 3a, scope `payment:refund:any`), the
collection of a bill (section 3b, scope `payment:collect:any`) and the consent to recurring charges (section 3c, scopes
`paymentconsent:read|write[:any]`) are behind a bearer token (`pkg/apiauth`); the rest of the API is
open, as below, until `gap-025-account-payment-api-auth`.

**No authentication yet (but for that route).** No backend service validates a JWT, so, like Agreement and Quote, the API is
published on `127.0.0.1` in the compose stack only and must not be exposed beyond the cluster; since it
moves (mock) money this matters more than for a read-only service. Authentication and
customer-scoped access wait for `gap-010-backend-scope-enforcement` and are the follow-up task
`gap-025-account-payment-api-auth`.

## 3b. Charging a bill (`real-recurring-bill-collection`)
`POST /tmf-api/paymentManagement/v4/billCollection` with `{"customerId", "bill":{"id"}, "billIssuedAt", "amount":{"unit","value"}}` takes the money of a
customer bill from the payment method on file, off session (the customer is not there). Billing and Invoicing calls it for each issued bill
(its ARCHITECTURE.md section 4b); an unknown bill is not checked here (Billing only asks for its own bills, and the payment names the bill so
Billing allocates it).
* **Who may.** A token with the scope `payment:collect:any`, granted to Billing's service credential only (never an operator or a customer:
  the route moves money without the payer present). 401 without a token, 403 (`insufficient_scope`) without the scope, checked before the
  body is read. Like the refund it is mounted per route (`handler.WithBillCollection`) and without it the route does not exist (404).
* **Exactly once per bill.** The idempotency key is derived from the bill, `bill-<billId>` (`domain.BillKeyFor`), never taken from the caller.
  `CollectBill` runs under `WithPaymentLock(account, key)` (the lock of every capture): it first looks for the payment stored under the key
  and, if there is one, answers it (200, `Idempotent-Replayed: true`) whatever the method on file is now; the same bill with another amount
  or currency is 422 `idempotencyKeyReused`. Only when there is none does it capture, with the same key to the gateway. So a repeat after a lost
  answer, a crash after the money moved, two Billing replicas or a retry after a restart find the first result (proved with 8 concurrent calls:
  one 201, seven 200 replays, one capture).
* **Method on file.** The payment method of the account's latest payment that was not declined (`Repository.PaymentMethodOnFile`, by payment
  date), which is the one the customer gave at checkout. No such payment is 409 `noPaymentMethod` (the customer has never paid, so there is
  nothing to charge: Billing records the bill's collection as failed). The method is charged only under the customer's consent
  (next bullet, section 3c). That the checkout token must be reusable for later charges is a
  requirement of the gateway contract (`docs/interfaces/external/payment-gateway.md` section 2.4), not something this service can create.
* **No charge without consent (`real-bill-collection-consent`).** Before it resolves anything for the gateway, a new charge reads the
  account's consents for the method on file (`Repository.ConsentsFor`, inside the payment lock, `FOR SHARE`) and asks
  `domain.ConsentFor(consents, billIssuedAt)`: a consent covers the bill when it was **given at least `domain.ConsentClockSkew` (10 s) before the bill's issue time** (see "Two clocks" in section 3c) and is
  **not withdrawn** (a withdrawal stops every later charge, also of a bill that was issued while the consent stood). Otherwise nothing is
  captured and the answer is 409 `noConsent` (no consent for that method), `consentWithdrawn` or `consentAfterBill` (the customer agreed only
  after the bill: a bill issued before the consent is never charged automatically). The check comes **after** the replay of a stored payment:
  a charge that was made stays the answer, a replay is not a new charge. Read under the lock, a withdrawal (an UPDATE of the row) waits for a
  charge that has read the consent, or the charge sees the withdrawal: no charge crosses a withdrawal. The method must be the one the customer
  agreed to: a later checkout with another card makes that card the method on file and it is not charged until the customer agrees to it.
  The check is here, where the money moves, and not only in Billing, so no caller can skip it. Billing records the three refusals as a skipped
  collection, not a failure (its ARCHITECTURE.md section 4b). `BILL_COLLECTION_ENABLED` therefore charges only consented customers; the bills
  of everyone else are skipped, so switching it on never charges the backlog.
* **Off session.** The capture request says `OffSession` (the fingerprint includes it only when true, so the keys and results of every earlier
  capture are unchanged): the gateway treats it as a merchant-initiated charge and may decline it with `AuthenticationRequired` when the
  customer's bank wants them present. That is a decline like any other and is recorded on the bill.
* **Answers.** 201 a new payment, 200 a replay; the payment is `done` or `declined` (a decline is a result, stored, not an HTTP error, and
  is not charged again for the same bill: a repeat replays it). 400 invalid body, 409 `noPaymentMethod`, 409 `noConsent` / `consentWithdrawn` / `consentAfterBill` (section 3c), 422 `unknownAccount`,
  `accountNotActive`, `idempotencyKeyReused`; 409 `noConsent`, `consentWithdrawn`, `consentAfterBill`. The payment carries `paymentItem` naming the
  bill, which is how Billing allocates it.

## 3c. The customer's consent to recurring charges (`real-bill-collection-consent`)
Bill collection charges a card with the customer absent (a merchant-initiated transaction): PSD2/SCA wants a mandate and evidence of it. The
consent is that evidence. One row of `recurring_payment_consents` (migration 000011) per agreement: the billing account, the payment method ref
(the provider token, the value of `payments.payment_method_id`), the **version id of the consent text** the customer saw (`consentText.id`, the
wording itself is not stored and the backend does not depend on it), the channel (`web`, `mobile`, `agent`), the order it was given on (optional),
`given_at` and `withdrawn_at`. Who recorded and who withdrew is in the audit trail (`audit.logged_actions`, the token subject), not in the row.

* **Owner of the consent (decision, TM Forum).** Account Payment. TMF670 (Payment Method Management) is where the authorisation and status of a
  customer's payment method live, and TMF676 (Payment) only refers to the method; this service already owns both the method on file and the
  charge that uses it, and is where the charge must be refused. Rejected: TMF651 Agreement (a commercial agreement between parties about product
  offerings, owned here by `services/agreement`: a card mandate is not a product contract and would put a second service on the money path) and
  Billing (it does not know the method). TM Forum has no resource for the customer's evidence of a mandate, so the consent is an extension
  resource `recurringPaymentConsent` under the payment API with TMF fields (`account`, `paymentMethod`, `relatedParty`, `validFor`, `status`).
* **Routes** (`handler.WithRecurringConsent`, contract `docs/interfaces/account-payment.json`): `POST .../recurringPaymentConsent` records
  (201; a repeat of an agreement that stands, same account, method, text version and order, is 200 `Idempotent-Replayed: true`),
  `GET` lists (`relatedParty.id`) and reads, `POST .../{id}/withdraw` withdraws (200, idempotent, the first withdrawal's time stands). The
  **time is the service's clock**, never the client's, so a consent cannot be backdated over earlier bills. A card number as the method ref is
  400 (PCI, like a payment), a customer without an account 422 `unknownAccount`.
* **Two clocks (decision, `real-bill-collection-consent-followups`).** The bill's issue time is Billing's clock (`bills.bill_date`), a consent's
  `given_at` is this service's, and two hosts may differ by seconds. No clock synchronisation is assumed; the rule is a margin on the safe side:
  a consent covers a bill only when it was given **at least `ConsentClockSkew` (10 s) before** `billIssuedAt`. Whichever clock runs ahead by
  less than the margin, a consent that postdates the bill is never taken for one that predates it, so a bill is never charged on a consent
  given after it (the owner's rule: a bill issued before the consent is never charged automatically). The price is a consent given in the
  last 10 s before a bill not covering it (`consentAfterBill`, skipped, never retried); a consent is given at checkout and bills come later, so
  the case is rare and errs toward not charging. Rejected: comparing on one clock (Billing cannot read the consent, and this service only
  knows the bill's time as Billing says it) and a tolerance in the charging direction (that would charge on a postdating consent). Pinned by
  `TestConsentFor` (the margin's edges) and `TestCollectBillIssuedWithinTheClockSkewOfTheConsentIsNotCharged`.
* **The method must be the account's own (decision, TM Forum).** Recording a consent checks `Repository.HasPaymentMethod`: one of the
  account's payments the gateway did not decline carries the token, otherwise 422 `unknownPaymentMethod` and nothing is stored. TMF670 ties a
  payment method to the party and the account it belongs to, and a mandate for a method that is not the account's is not a mandate of the
  customer; a token with `paymentconsent:write` for the own customer could otherwise record consents for any token (an authorisation gap, even if
  harmless for charging, which uses the account's own method on file). A payment with that token on the customer's own account in any status except declined (done, voided, refunded) proves the method; a payment
  provider reusing one token across customers would need a provider-side binding. Consequence for the checkout: checkout answers 202 and the saga
  captures the payment later, so a consent recorded right after placing the order gets 422 `unknownPaymentMethod` and nothing is stored; the
  caller records the consent once the payment shows up: it learns the billing account id from GET /tmf-api/paymentManagement/v4/account?relatedParty.id=<customer id>, then polls GET /tmf-api/paymentManagement/v4/payment?account.id=<billing account id> (newest first; offset, limit) until a payment with paymentMethod.id equal to that token and a status other than declined appears (done normally; a payment voided or refunded before the poll never shows status done, yet `HasPaymentMethod` accepts it), or relies on a bounded retry of the 422 (the order is created only after the payment, so its state is not a payment signal, and the payment events are internal saga traffic, not a caller-facing signal). GET payment and GET account are open today (no token, no own-records check); `gap-025-account-payment-api-auth` will gate them and then needs a customer/`:any` read scope for this payment list, so the poll keeps working. Rejected: accepting it as a property (the record would be false evidence) and a declined payment as proof (a
  declined token proved nothing about the method, as for the method on file).
* **Recording races a withdrawal.** `SaveConsent` reads the standing consent back when its insert was a repeat; if that consent was withdrawn
  in between, the insert is tried once more (it now succeeds); a consent that keeps vanishing is `domain.ErrConsentChanged`, 409 `consentChanged`
  (record again), never a 500.
* **The erasure form.** A consent may not name `erased` or `erased:<anything>` (what erasure writes, case sensitive like the value written); a
  token that only starts with the letters (`erasedtoken`) is an ordinary method.
* **Scopes** (`docs/architecture/API_AUTH.md`): `paymentconsent:write` / `paymentconsent:read` reach only the token's own customer (the
  customer claim); `:any` is a calling service's (the BFF) or an operator's. Another customer's consent is a 404, a record for another customer
  403, a list filtered on another customer 403. Checked before the body or id is read. The token subject is the audit user.
* **Never deleted or edited.** A withdrawal only sets `withdrawn_at`; an agreement after it is a new row (the unique index covers standing
  agreements only). The rows are deleted with the anonymised account by the retention job, after the payments they belong with.
* **Erasure.** See the erasure section: the method ref is replaced by `erased:<consent id>`, the rest is kept as the proof for the legal period, and the audit
  whitelist (migration 000012) keeps no token. The consent entry of `docs/architecture/PERSONAL_DATA.md` is added by
  `real-bill-collection-consent-checkout`.
* **Not here.** The checkout text, the tick box, the customer's own view and withdraw in the UI: `real-bill-collection-consent-checkout`. The
  wording is the owner's (a question on that task).

## 3a. The operator's refund of a bill payment (`gap-025-invoicing-payment-reversal-trigger`)
`POST /tmf-api/paymentManagement/v4/payment/{id}/refund` with `{"reason": "<why>"}` gives a payment that names a customer bill
(`payments.bill_id`) back to the payer. It exists so that a bill payment can be undone at all (before it, void was by saga id and refund only
on an order cancel) and so that Billing and Invoicing can notice it (`docs/interfaces/billing-invoicing.json`, `evt.payment.refunded`).
* **Who may (decision, from the platform's role model, `docs/architecture/API_AUTH.md`).** A valid token of the configured issuer and
  audience (`AUTH_ISSUER_URL`, `AUTH_AUDIENCE`, both required: the service does not start without them, so the money-moving route is never
  open) carrying the operator scope `payment:refund:any` (the `<resource>:<verb>:any` convention, operators only, no customer variant, granted
  to named operators and never to a customer-facing or service credential). 401 without a token, 403 (`insufficient_scope`) without the scope,
  checked before the id or body is read. Only this route is behind the token: the rest of the API stays open until
  `gap-025-account-payment-api-auth`, so the middleware is mounted per route (`handler.WithOperatorRefund`) and, without it, the route is not
  registered at all (a 404), never served unauthenticated. **Not in this decision:** a refund limit, a second approver (four eyes) or a
  per-operator quota. The refund is always the payment's whole amount, of a payment that exists and was captured, so there is nothing to size;
  the owner's earlier decision ("Refund on request only", on the credit payout task) is about credit balances, not payments. Rejected:
  inventing a limit or an approval flow nobody asked for (add it when the owner names one: it would sit in `RefundBillPayment`'s caller).
* **Audit (decision).** The change of the payment (`done -> refunded`) is audited by the existing trigger with `audit.logged_actions.user_name`
  = the token's `sub` (the handler puts it on the context the way a message's `X-User-ID` is carried, `audituser.FromContext`; a request header
  is never read). The operator's free-text reason (required, at most 255 characters) is logged at Warn with the actor, payment, account and
  bill; it is not stored (rejected: a `refund_reason` column and migration, for a text the audit trail and the log already hold with the actor)
  and not sent to the gateway (its refund request is fingerprinted and must be identical on every repeat, so it carries the fixed code
  `OperatorRefund`).
* **What it does.** `RefundBillPayment` reads the payment (a payment that names no bill is 422 `notBillPayment`: a checkout payment is given
  back by the order's cancel under the saga's lock, and an operator refund of it would race that lock), takes the payment's capture lock
  (account and idempotency key), reads it again, and refunds a `done` payment in full through `Gateway.Refund` with the key `refund-<payment
  id>` (the same `refund` as the order cancel, reason code `OperatorRefund`). A payment already `refunded` is answered again with the stored
  refund (`Idempotent-Replayed: true`); a declined or voided one is 409 `notRefundable`; a gateway refusal is 422 `refundDeclined` (Error log,
  the payment stays `done`); a gateway that does not answer stores nothing and a repeat asks again with the same key. Void and refund are not
  the operator's choice: as for the cancel, a captured payment is refunded.
* **The notice (transactional outbox, decision `gap-025-invoicing-payment-reversal-trigger-followups`).**
  `evt.payment.refunded {paymentId, billingAccountId, customerId, billId, result, amount, reference}` on `ex.domain.order`.
  The use case writes it to `outbox_events` (migration 000007, `Repository.SaveOutboxEvent`) on the transaction of the payment lock that
  also stores the refund, so the two commit or roll back together; the service's relay (`internal/adapter/worker`, a copy of the
  pattern of `services/billing-invoicing`: `FOR UPDATE SKIP LOCKED` batches, retry with backoff up to 8 attempts, then `DEAD`, reported
  at Error) publishes it, and the shared `pkg/outbox` pruner deletes the published rows older than
  `ACCOUNT_PAYMENT_OUTBOX_RETENTION` (default 168h). The route answers 200 as soon as the refund is stored: a broker that is down
  then delays the notice, it does not lose it and does not need an operator to repeat the request. Delivery is at least once and
  a repeat of the request stores the notice again, so consumers tolerate a duplicate (Billing's allocation reversal is idempotent).
  Only the acting user and the correlation id are stored as headers, never the bearer token. This **supersedes the earlier decision**
  here that the notice be published by the handler without an outbox (a failed publish answered 502 `noticeNotPublished` and
  Billing then reversed only at the next bill run unless an operator repeated the request). Rejected: accepting that fallback
  (money moved, the invoice stays paid until the next run, nothing alerts anyone); publishing from the use case after commit
  (the same loss window). `billingAccountId` is this service's account;
  **`customerId` is the key Billing and Invoicing names the same account by** (its billing account id is the customer id), so that is what its
  consumer calls `AllocatePayments` with. The order cancel's `evt.payment.refunded` now carries `billingAccountId` and (copied from the order
  event, when present) `customerId` too. `evt.payment.voided` is not changed: nothing voids a bill payment (the saga's void is by saga id and a
  checkout payment's), so there is no account to name.
* **Tests.** Use case with a fake repository (`usecase/refund_test.go`), the route with a test issuer (`handler/refund_handler_test.go`:
  401/403 before anything is read, the audit subject, the notice, every refusal), and the real service on PostgreSQL and RabbitMQ
  (`cmd/server/refund_test.go`: eight concurrent refunds refund once and announce eight times, the audit user is the operator's, the notice
  names the account; with the broker unavailable the refund is answered 200 and the notice is delivered once it is back), the repository's
  atomicity of refund and notice (`repository/postgres_repo_test.go`) and the relay (`worker/outbox_worker_test.go`). Deployment: chart `env.authIssuerUrl`/`env.authAudience` (required by the umbrella guard), compose `AUTH_ISSUER_URL` and
  `AUTH_AUDIENCE`; the broker binding on Billing's queue is in `scripts/rabbitmq/definitions.json` and its gitops mirror is
  `raise-gitops-payment-refund-notice-items`.

## 4. Operation
* `DB_URL` (required), `RABBITMQ_URL` (default `amqp://guest:guest@localhost:5672/`),
  `HTTP_PORT` (default 8080; the API and the probes `/healthz`, `/readyz`, `/health` share it;
  readiness is `pkg/health` with `.WithConsumers(sup.ConsumersHealthy)`: it reports the database, the
  supervisor's current broker connection and that the `q.account.payment` consumer is subscribed), and the `DB_*` pool settings of `pkg/dbpool`.
* Compose database `tmf_account_payment_db` (`scripts/db-init.sql`, fresh volume only), host port
  `ACCOUNT_PAYMENT_PORT` (default 8089; 8088 is the demo UI).
* `AUTH_ISSUER_URL` and `AUTH_AUDIENCE` (both required, `pkg/apiauth`; a plain-http issuer is refused in Kubernetes and with `APP_ENV=production`;
  `CUSTOMER_ID_CLAIM_KEY` is not used) validate the token of the operator's refund route. The publisher is created at start whether or not
  the saga consumer is on, because the outbox relay and the saga's replies need it.
* `ACCOUNT_PAYMENT_OUTBOX_RETENTION` (default `168h`): how long the relay's published outbox rows are kept before the hourly pruner deletes them.
* `ERASURE_REF_KEY` (required unless `APP_ENV` is dev, development, test or local), `ACCOUNT_PAYMENT_ERASURE_QUEUE` (default
  `q.account.payment`), `ACCOUNT_PAYMENT_RETENTION_MONTHS` (default and minimum `84`), `ACCOUNT_PAYMENT_FINANCIAL_YEAR_END` (`MM-DD`, default
  `12-31`, a deployer setting), `ACCOUNT_PAYMENT_FINANCIAL_YEAR_TIMEZONE` (IANA name, default `Europe/Amsterdam`), `ACCOUNT_PAYMENT_RETENTION_INTERVAL` (default `24h`): see "Erasing a customer".
* `SAGA_PAYMENT_CONSUMER` (default on; `false` turns the saga's payment consumer and publisher off).
* `GATEWAY_TIMEOUT` (default `10s`): the deadline of each gateway call, a Go duration above 0 and below
  30s; anything else stops the start.
* Not covered here: the gitops deployment (`raise-gitops-account-payment-deployment-items`, which also
  carries the RabbitMQ topology, now including `q.account.payment.saga`), authentication
  (`gap-025-account-payment-api-auth`, for everything but the refund route), a REST void (the platform chooses void versus refund), partial refunds, a cancellation fee, account update,
  payment methods as a resource, BFF/UI access, Customer Bill / invoicing.
