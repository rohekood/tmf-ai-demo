# GDPR erasure runbook (operators)

Task `real-gdpr-erasure-customer-management`. Contract: [architecture/PERSONAL_DATA.md](architecture/PERSONAL_DATA.md)
(sections 4.8 to 4.11). Keys and credentials: [PRODUCTION_SECRETS.md](PRODUCTION_SECRETS.md). Restore:
[BACKUP_RESTORE.md](BACKUP_RESTORE.md) step 6. Service design: `services/customer-management/docs/ARCHITECTURE.md` s.8.

This is the page for the person who answers a data subject's erasure request and for the on-call
engineer who gets the alert. Nothing here is automatic except what the service does by itself (the
retry, the confirmations, the gauges).

## 1. Who answers the data subject

* **Owner of the answer: the data-protection contact of the operating company** (the controller). They
  receive the request, verify the identity of the requester, and decide that it is an erasure.
  The platform does not authenticate a requester by itself: it erases what an authenticated,
  authorised caller asks for (a customer for their own account through the self-service BFF, an
  agent through the BFF's agent endpoints, or the deletion of a party).
* **The statutory clock is one month** from the request (GDPR Art. 12(3)). The platform alerts at **72 hours**
  so there is time to fix a stuck service.
* The answer to the data subject is allowed when the request is `completed` (every expected service
  confirmed). Records the law makes the company keep (invoices, payments, orders and agreements for 7 years,
  anonymised; credit rows under open arrears or a recent default) are named in the answer
  (PERSONAL_DATA.md 4.7). Leftover account credit is refunded on request or at erasure by the payout
  task, not here.
* `erasure_requests.requested_by` is the kind of requester (`self`, `staff`, `system`), never an identifier, and every
  audit row of the erasure is attributed to `system.customer-management`: the ledger does not say who asked, so keep the
  data subject's request and its identity check in the data-protection contact's own records. `voided_by` is the operator
  of an `erasure-void` (staff).
* Look a request up by `customer_ref` (the HMAC the data subject's id maps to; the clear id is never in the
  ledger). The operator who knows the customer id computes the ref with the same key the service uses
  (`erasure.Keys.CustomerRef`, `ERASURE_REF_KEY`), then:

```sql
-- read-only: one request, which services confirmed and which are missing
SELECT request_id, state, requested_at, deleted_at, completed_at, attempts, last_error,
       expected_services, confirmations, void_reason
FROM erasure_requests WHERE customer_ref = '<hex ref>' ORDER BY requested_at DESC;

-- everything not complete, oldest first (the rows behind the customer_erasures_pending gauge)
SELECT request_id, customer_ref, state, requested_at, attempts, last_error,
       (SELECT jsonb_agg(s) FROM jsonb_array_elements_text(expected_services) s
         WHERE NOT confirmations ? s) AS missing_services
FROM erasure_requests WHERE state IN ('committed', 'deleted') ORDER BY requested_at;
```

## 2. The states and what pending means

| State | Meaning | If it stays |
|---|---|---|
| `committed` | the intent is recorded; the journal entry and the delete have not both succeeded | the **retry worker** (every `ERASURE_RETRY_INTERVAL`, default 30 s) retries it; `last_error` says why (journal bucket unreachable, database). Fix the cause, the worker finishes it. |
| `deleted` | the customer is deleted and `evt.customer.deleted` is in the outbox | waiting for the other services' confirmations: see section 3 |
| `completed` | every expected service confirmed | done |
| `voided` | cancelled before the delete (a signed void entry is in the journal) | done; re-issue as a new request if it was a mistake |

Two concurrent `cmd.customer.delete` of one customer are serialised by a lock per customer: the second is answered with the
request that deleted it, and leaves no extra request row.

**Ledger retention.** Completed and voided rows are pruned daily once `ERASURE_LEDGER_RETENTION` is set (the backup retention plus 30 days,
never under 90 days; PRODUCTION_SECRETS.md). Unset (or an explicit `0`, which means the same), the ledger is kept for ever and the service logs a warning at start: set it when
the deployment's backup retention is known. An open request (`committed`, `deleted`) is never pruned. Pruning a row also ends the
idempotent answer to a redelivered delete command for that customer (after the retention no such message can be in flight).

Metrics (`/metrics` of customer-management): `customer_erasures_pending` (open requests) and
`customer_erasures_overdue` (open requests older than 72 hours). **Alert: `customer_erasures_overdue > 0`**
(for example a Prometheus rule `expr: customer_erasures_overdue > 0`, `for: 15m`, severity page). The
chart can render it (`prometheusRule.enabled`, needs the Prometheus Operator CRDs). The DLQ depth alert
(`gap-006-dlq-operability-and-topology`) is the first signal when a service's queue is dead-lettered.

## 3. A service did not confirm

1. Find the missing service in the query above (`missing_services`).
2. Look at its queue `q.<service>.customer.erasure` and `q.<service>.customer.erasure.dlq` in the RabbitMQ
   management UI. A message in the DLQ is a body the service refused (not a JSON object, an id that is
   not a string, blank or over 255 characters) or an erase that failed after the retries.
3. Fix the cause (a migration not applied, a database down), then **replay the dead letter**: shovel or
   move the message from the DLQ back to the queue. It is safe: the erase is idempotent and the service
   confirms again.
   **appointment:** a customer with more live visits than `1 + rabbitmq.DefaultMaxRetries` (each attempt cancels one visit when the provider is slow) can be dead-lettered half-erased (on the ledger, the visits
   cancelled so far stay cancelled, nothing anonymised, no confirmation). The same replay finishes it with a fresh
   cancel budget; details in `services/appointment/docs/ARCHITECTURE.md` ("Runbook: a dead-lettered erase").
4. A service that is not deployed yet can never confirm: take it out of `ERASURE_EXPECTED_SERVICES` only
   when it holds no personal data (PERSONAL_DATA.md section 5 lists who must consume), never to silence the alert.

The consumers of the confirmations run in customer-management: its queue
`q.customer.management.erasure.confirmations` and `.dlq` belong to the same checklist. A confirmation in that DLQ is a
body that is not a valid confirmation (`erasure.Confirmation`): the sender is a bug to fix.

## 4. Queues and DLQs that can hold the customer's events

Messages already published are not rewritten. They carry the customer entity (`evt.customer.created`,
`evt.customer.updated`, `evt.customer.stateChange`) or only the id (`evt.customer.deleted`). The live queues are
drained by consumption and the tombstone checks of every service make a late message harmless
(PERSONAL_DATA.md 4.5). **What must be purged by hand are the DLQs**: they keep a message until an operator
removes it.

| Queue (and its DLQ) | Holds | Exchange and key |
|---|---|---|
| `q.account.payment` (`.dlq`) | customer created, updated, stateChange, deleted | `customer.events` |
| `q.credit.customer` (`.dlq`) | customer created, updated | `customer.events` |
| `q.credit-check.customer.erasure` (`.dlq`) | customer deleted (the id) | `customer.events` |
| `q.agreement.customer.erasure` (`.dlq`) | customer deleted (the id) | `customer.events` |
| (party-management has no erasure queue of its own: it does not consume `evt.customer.deleted`; its confirmations go out through its outbox to `privacy.events`) | party deletion finalised (`cmd.party.finalize_deletion`, the party id), purge command | `party.events` (`customer.dlq` for commands) |
| `q.agreement` (`.dlq`) | order completed (the customer id and the order items) | `ex.domain.order` |
| `q.pricing.customer.sync` (`.dlq`) | customer created, updated | `tmf.events` |
| `party.events` (`customer.dlq` for commands) | customer created | `tmf.events` |
| `customer.events` (queue; `tmf.dlx` then `customer.dlq`) | party events (`evt.party.*`), not customer data | `tmf.events` |
| `q.<service>.customer.erasure` and `.dlq` (each consumer of the erasure) | customer deleted (the id) | `customer.events` |
| `q.customer.management.erasure.confirmations` and `.dlq` | confirmations (the HMAC ref, never the id) | `privacy.events` |
| `q.bff.events`, `q.pocv.saga` and other `evt.#` consumers | order events that name the customer id | `catalog_events`, `ex.domain.order` |

How to purge the customer's messages from a DLQ (a message names the customer by id inside the body, and a
message a self-service caller caused also carries the caller in its **headers**):

1. In the RabbitMQ management UI open the DLQ, **Get messages** with *Ack mode: Nack message requeue true*,
   and look for the customer id in the payload **and in the headers `user` and `X-User-ID`**. An `evt.customer.created|updated|stateChange`
   relayed before the erasure keeps that header until it is consumed or purged (the erase strips it only from the rows still in
   the outbox): it holds the token subject of the caller, which is the customer's id (dev issuer) or the identity provider's subject
   (Auth0, a value that differs from the customer id). Search both the customer id and the subject. (`rabbitmqadmin get queue=<dlq> count=100 ackmode=ack_requeue_true`
   prints them for a script.)
2. Remove exactly those messages. The management UI cannot delete one message: **move the
   queue's other messages** to a holding queue with the shovel plugin, purge the DLQ, then shovel the
   others back (or, for a DLQ that only holds this customer's messages, **Purge Messages**).
3. Do this after the request is `completed`, not before: a message purged while a service has not yet
   erased is a service that never sees the id, and `evt.customer.deleted` is the only thing that
   makes it erase.
4. Record in the ticket which queues were checked and how many messages were removed.

## 5. Void a mistaken request

Only a request still in `committed` can be voided (the delete has not run). The command appends a signed
void entry to the journal (so a replay after a restore skips the request), marks the row `voided` and audits the
operator. It needs a named reason (no personal data in it) and a **second approver**:

```sh
erasure-void -request-id <request id> -reason "<reason>" -operator <your id> -approver <second person's id>
```

The second approver is an **operational two-person rule**, not an authenticated approval (decision recorded on task
`real-gdpr-erasure-customer-management-followups`): the platform has no identity-backed operator flow to take an approval from,
so the two ids are typed by the operator. The command refuses the same id twice whatever the case or spacing, and records both
in the ledger row (`voided_by`, `void_approved_by`; the signed journal entry names the operator). What makes the rule real is the ticket:
the second person must actually approve in the data-protection contact's records before the command runs, and is not the one
who runs it. It is replaced by an authenticated approval when such a flow exists.

It runs in the customer-management image (`/app/erasure-void`) with the service's environment: the
**append-only** journal credential and the ledger key. It refuses once the delete has committed
(`the delete of request ... already committed`): a late void could make a replay skip a customer that was erased and later
restored. A void is immutable and is never undone: if it was wrong, make a new erasure request.

## 6. After a restore

See [BACKUP_RESTORE.md](BACKUP_RESTORE.md) step 6. In short, with ingress and the BFF closed and the services started:

```sh
# the READ-ONLY journal credential (ERASURE_JOURNAL_ACCESS_KEY / _SECRET_KEY), issued per restore
erasure-replay -wait 30m
```

The command reads the journal, skips voided requests, re-erases every other journaled customer that came back,
restores the ledger rows, publishes `evt.customer.deleted` through the outbox (the running service relays it) and waits
until every expected service confirmed. **Exit 0: open traffic.** Exit 1: a service did not confirm, or the replay failed:
use section 3, run it again (it is idempotent). Exit 3: the journal holds objects that were ignored (a bad signature, an unknown
`key_version`, a key that does not match): the error log names each one; investigate (a planted or foreign object, a rotated-out key), then
run again with `-accept-rejected`.

A customer created again with the same id after the erasure request is **not** deleted by the replay: the command logs an
error (`erasure replay skipped: the customer was created again`) with the request id and `customer_ref`. Check that the record
is a new person's, not the erased one restored; if it is the erased person's, erase it with a new `cmd.customer.delete`.

A **delete marker** in the bucket stops the replay (`erasure journal: delete marker found`): someone deleted an entry. Investigate
who, remove the marker as the bucket's administrator, run again.

If `ERASURE_LEDGER_KEY` is lost this is an incident (PERSONAL_DATA.md 4.11 item 5). `erasure-replay -ledger-key-lost` matches the
journal's customer_ref against the restored customers (needs only `ERASURE_REF_KEY`), re-erases the matches and lists the voided requests it skipped
without being able to verify the void (check them by hand). It cannot reach a customer that was erased before the backup and is
therefore not in the restored database. The command prints the **journal refs that matched no restored customer**
(`unmatched customer_ref <hex>`, HMACs, never ids): those are the erasures made before the newest backup. What a consumer service
does with them: a service restored from a backup **older** than customer-management's can still hold such a customer, and each
service's own restored database is the only place that can tell (its rows carry the customer id, whose HMAC with `ERASURE_REF_KEY`
is compared with the list). Until the per-service match exists (task `real-gdpr-erasure-consumer-ref-match`), **restore all services
from backups taken in the same window** (BACKUP_RESTORE.md) so that no service is older than the database that holds the ledger,
and check a consumer by hand when it is older: compute the ref of the ids it holds and compare. A consumer's tombstone ledger
(`erased_customers`) is itself restored to its backup time, so it adds nothing for the window after that backup. Then rotate the key.

## 7. Customer ids

A customer id is chosen by the caller on create (an id-less create derives a UUID from the message's
correlation id; the BFF's self-provisioning uses a random UUID). The ledger, the journal and the confirmations hold the
HMAC and the encrypted id, never the clear id, **because an id supplied by a caller could embed something identifying**. The rule for
callers (BFF, integrations, scripts that create customers): **a customer id must be opaque: a UUID or a random token,
never an e-mail address, a name, a phone number, a national id or anything derived from them**. The id is still in the
operational databases, the broker and the logs while the customer exists. The service does not
validate the content of an id (it cannot tell a pseudonym from a name), only its length (1 to 255, as the kit requires).
The Auth0 claim that carries the id to a token is the task `real-auth0-customer-id-claim`: it must carry the opaque id, never the e-mail.

## 8. party-management (the person)

The party is the **person**; a customer is that person's role (PERSONAL_DATA.md 3.2, 4.2 item 3). Three things an
operator must know. Service design: `services/party-management/docs/ARCHITECTURE.md` section 8.

### 8.1 A customer erasure starts the erasure of the person (when it was their last customer)

Decided by the owner on 2026-12-31. An erasure request (`cmd.customer.delete`, self-service `DELETE /api/customers/{id}`)
erases the **customer** from every service. When the person behind it (the party) has **no other active customer** (none that is not `Closed` or `Suspended`), the same
transaction queues `cmd.party.initiate_deletion` and the party deletion starts by itself: `DeletionPending`,
`evt.party.deletion_initiated`, customer-management answers, and `cmd.party.finalize_deletion` hard-erases the person
(every table, audit copies, outbox rows, attachment bytes, a confirmation). A person with **another active customer** keeps the
party (the party is erased when that customer is erased too, if it is the last); other customers that are only `Closed` or
`Suspended` do not keep it. A customer without a party starts nothing.
An erasure caused by a party deletion (the `evt.party.deleted` handler, the retry worker) never starts another one.

What the operator checks, and tells the data subject:

1. The answer to the data subject must wait for the **person's** confirmation, not only the customer's: party-management
   published `evt.privacy.customer.erased` with `service = party-management` and outcome `erased` (the person's `customer_ref`
   is the HMAC of the **party id**), and a `GET` of the party answers not found. customer-management logs a warning
   "erasure confirmation for a customer with no request" for it: expected, a party ref is not a customer ref. If the person
   had another active customer, no party deletion is due: say so, and that the person's data stays while that customer exists.
2. If the party is still there after the customer confirmations (the person had no other active customer), look for the command:
   `SELECT status, created_at FROM outbox_events WHERE routing_key = 'cmd.party.initiate_deletion'` in the customer
   database (PENDING for long: the relay or the broker binding `customer.events` to `tmf.party` is down; DEAD: see the
   outbox runbook), and for the dead letters in `party.dlq`. The party may also be `Active` again: customer-management
   cancelled the deletion because a customer exists (read `evt.party.deletion_initiated` handling in its log).
3. Starting it by hand (the command was lost, or the party must be erased without erasing a customer): as staff, BFF `DELETE /api/parties/{id}`, which sends
   `cmd.party.delete`. The pre-check refuses it while the party has an active customer (a customer that is not `Closed` or
   `Suspended`); erase or close those first. The party id of a customer is on the customer record **before** its erasure
   (it is not kept afterwards): look it up first, or ask the data subject's records. A refusal by customer-management sends
   `cmd.party.cancel_deletion` and the party is `Active` again: read the reason, fix it, retry.

### 8.2 The start-up sweep is an irreversible hard erase (first start after the deploy)

On start, the first party-management release with the erase (chart 0.5.0) **hard-erases every party that earlier releases
soft-deleted** (status `Deleted`, persons and organisations alike): every table, the attachment bytes, audit copies and
outbox rows, with a confirmation each. There is no undo and no soft-delete to fall back on: a restore from a backup is the
only way back. So, **before the deploy**:

1. Take a backup of the party-management database and check that it restores (BACKUP_RESTORE.md).
2. Record the count that the sweep will erase and keep it in the change record:

```sql
-- read-only, run before the deploy: what the first start will erase for good
SELECT count(*) AS soft_deleted_parties,
       count(*) FILTER (WHERE EXISTS (SELECT 1 FROM individuals i WHERE i.id = p.id)) AS persons,
       count(*) FILTER (WHERE EXISTS (SELECT 1 FROM organizations o WHERE o.id = p.id)) AS organisations
FROM parties p WHERE p.status = 'Deleted';
```

3. After the first start, the same query answers 0, the log shows one erase per party and the broker received that many
   `evt.privacy.customer.erased` from party-management. If the count was not what the owner expected, restore the backup
   **before** the sweep runs (do not deploy), because after it the rows are gone.
4. Review the list with the owner if a `Deleted` party was kept on purpose (for example under a legal hold): the sweep does
   not know about holds.

### 8.3 Attachments in an external store are deleted by the service (check it, do not delete by hand)

An attachment with `ref_type` `S3` (a URL or a key, no bytes in the database) is only a pointer: the object, for example the scan
of an identity document, lives in an external object store. The erase removes the row and, in the same transaction, queues the
object in the table `attachment_deletions` (one row per object, keyed by the erasure reference `customer_ref`, the HMAC of the party
id, never the id). A worker in every party-management replica deletes each queued object through the attachment storage port
(contract: `docs/interfaces/external/attachment-storage.md`), **by default, with no flag to turn it on**, every 30 seconds:

* A deletion that fails is retried with backoff (1 minute, doubling up to 1 hour) for as long as it fails; it is never dropped.
  Each failure is a warning in the party-management log (`external attachment object not deleted, will retry`, fields
  `customerRef`, `deletion`, `attempts`, `retryIn`, `error`; the reference is never logged).
* **The erase is not confirmed until the last object is deleted.** While an object is left, party-management sends no
  `evt.privacy.customer.erased` for the person, the completion ledger of customer-management stays pending and the 72 hour
  alert (`customer_erasures_overdue`) fires. Do not tell the data subject the erasure is complete before the confirmation arrives.
* The confirmation (outcome `erased`) carries `counts.external_attachments_deleted` (the objects deleted) and
  `counts.external_attachments_left` (0). Its table counts are not repeated (the erase transaction has no confirmation of its own
  when objects were queued). After it, the queue rows of the person are gone.
* A rerun of the erase while objects are pending does not confirm either.

What the operator does when the alert fires for party-management:

1. Find the pending objects (read-only; the references are not shown, only how many and how often they failed):

```sql
SELECT customer_ref, count(*) AS left, max(attempts) AS attempts, min(next_attempt_at) AS next_try
FROM attachment_deletions WHERE deleted_at IS NULL GROUP BY customer_ref;
```

   Compute `customer_ref` from the party id as in section 1 to find one person.
2. Read the warnings of the log for that `customerRef`. `no external attachment store is configured` means the service runs with
   a non-development `APP_ENV` (including unset) and no real adapter (the mock is refused unless `PARTY_MANAGEMENT_ATTACHMENT_STORE_ALLOW_MOCK=true`,
   which must not be set in production: the mock deletes nothing): a real adapter has to be deployed, and the worker then
   deletes the backlog by itself. Any other error is the provider's: fix the credential, the permission or the outage.
3. Nothing needs to be deleted or confirmed by hand. If the operator deletes an object at the provider on its own, the next
   attempt finds it gone and succeeds (the deletion is idempotent).
4. The queue row holds the reference (which can embed a file name, so it is personal data) only until the object is deleted, and is then
   nulled; the table is not audited and the reference is never logged, unlike the old manual step (a log line that the operator had to
   copy, removed). A versioned bucket must also lose the old versions (contract section 9).
