# Architecture: Billing and Invoicing Service

## Overview
Billing and Invoicing turns the **charges Rating recorded on a billing account into a customer
bill** (TMF678 `CustomerBill`; `docs/ANALYSIS.md` s.2.2, `docs/ANALYSIS_BROADBAND.md` s.1.1
Invoicing; owner answer D to Q1 on `gap-025-order-to-cash-scope`). This is the **first slice**: an
on-demand bill run per billing account and the read API of the bills. **Dunning is out of scope**
(docs), and so are payment allocation (beyond marking the first recurring period as paid at checkout, section 4a), bill documents (PDF) and bill delivery. Telling the customer a bill exists is not done here: the service publishes `evt.bill.issued` and Customer Engagement sends the notification (section 8).

```
POST billRun {billingAccount.id, period?} --> GET rating /appliedCustomerBillingRate?billingAccount.id=
                                          --> one transaction: lock account, bills of the period?, ledger, insert bills
GET customerBill?billingAccount.id= | customerBill/{id}
```

Hexagonal like `services/rating` (`internal/core`, `internal/usecase`, `internal/adapter`),
PostgreSQL via GORM and golang-migrate. The service publishes one event, `evt.bill.issued`, through the
transactional outbox (section 8), and consumes one, `evt.order.management.termination.requested` from
`q.billing.invoicing` (section 9). The probes report the database, the broker connection and the consumer
(`/healthz` liveness, `/readyz` and `/health` readiness): a broker outage makes the service not ready and
delays the event, it never makes a bill run wrong, because the termination is applied under the account's lock.

## 1. Where the charges come from (decision)
Rating publishes no event (its charge-created event is `gap-025-rating-charge-created-event`) and
exposes the charges over `GET /tmf-api/customerBillManagement/v4/appliedCustomerBillingRate?billingAccount.id=`.
A bill run is **pulled**: it reads that API (`RATING_URL`, paged 500 at a time, up to 100,000 charges per
account) when an operator asks for a bill, and bills the charges that are on no bill yet.
Rating answers a bearer token only (`gap-025-rating-api-auth`): the client (`internal/adapter/ratingclient`) presents the
OAuth2 client-credentials token of the service itself, scope `charge:read:any`, from `pkg/apiauth.ClientCredentials`
(`AUTH_TOKEN_URL`, `AUTH_AUDIENCE`, `RATING_CLIENT_ID`, `RATING_CLIENT_SECRET`; the token is cached until shortly before it
expires). A token that cannot be had fails the read as `chargesUnavailable` (`502`) before any request to Rating is sent, so nothing
is billed. The service does not start without the token URL and the client id.

* Rejected: implementing the event in Rating now. A bill run is not driven by a charge (a bill is
  made once per period, over all of its charges), so an event per charge only fills a second table
  here that the run would read; and it needs Rating's outbox, a relay and a new exchange, which is
  more than a small change to a service in review elsewhere. The follow-up stays open for when
  something needs to be told rather than to ask.
* Rejected: a shared database or reading Rating's tables (service boundaries).
* If Rating cannot be read (down, a non-200, a malformed page) the run fails with 502
  `chargesUnavailable` and **nothing is stored**: a bill is never built from a partial read.
* **Which charges are unbilled.** Rating's `isBilled` is never set (nothing tells Rating a bill
  exists), so this service keeps its own ledger: `bill_lines.charge_id` is unique, and a charge
  with a line is billed. A charge Rating marks `isBilled=true` is skipped too (someone else billed it).
  Writing the bill back to Rating is not done: the ledger here is the truth.

## 2. Billing accounts (decision)
Account Payment keeps **one billing account per customer** (`billing_accounts.customer_id` is unique)
and Rating names the account on a charge by the **customer id** (`billingAccount.id`). Bills are
keyed per billing account by that same id (`bills.billing_account_id`), so the bill of a charge's
account is the account of the charge with no lookup. The service does not call Account Payment:
the account is "the id Rating puts on the charge", not looked up, and a closed account's charges are
still billed (Account Payment keeps closed accounts, and Rating decides which charges exist).
Rejected: resolving Account Payment's own account uuid per run (a second runtime dependency, and an
account that predates the customer event would make a bill impossible).

## 3. The bill run
`POST /tmf-api/customerBillManagement/v4/billRun` with
`{"billingAccount":{"id":"<customer id>"},"period":"2026-12"}` (`period` is a calendar month in UTC;
it defaults to the current month; a month that has not begun is a 400). Not part of TMF678: it is
the on-demand operation of this service (TMF678's `customerBillOnDemand` makes one bill of one
account; a run here makes one bill per currency and reports held charges, so it has its own
resource). The body is strict: an unknown field is a 400.

* **Trigger (decision): on demand only, in this slice.** A periodic cycle needs to know which
  billing accounts have unbilled charges, and neither Rating's API (it lists per account) nor
  Account Payment's (per customer) enumerates them; a charge event would (the Rating follow-up).
  Follow-up `gap-025-invoicing-periodic-run`. Rejected: a timer that guesses accounts, or one that
  walks Account Payment's accounts (a new dependency for a cycle nobody asked for yet).
* **Which charges.** Unbilled charges rated **before the end of the period** go on the bill. A
  charge rated later waits for the bill of a later period; a late charge of an already billed period
  is therefore billed with the next period's run.
* **Idempotent per (billing account, period).** One transaction: take a per-account advisory lock
  (`pg_advisory_xact_lock`), then look for bills of the period. If there are any, the run returns
  them (`state: alreadyBilled`, 200) and bills **nothing**. Otherwise it bills the charges not in the
  ledger (`created`, 201, or `nothingToBill`, 200, when there are none and **no bill is made**). A
  bill needs at least one line.
* **A charge appears on exactly one bill, also across periods.** The lock serialises every run of an
  account, so a run of last month and one of this month, started together, cannot both pick a
  charge. The database still refuses a second bill of an (account, period, currency)
  (`bills_account_period_currency_key`) and a second line of a charge (`bill_lines_charge_key`) if the lock is ever bypassed; the
  run then fails whole. The race test (`cmd/server`, `TestRun_ConcurrentRunsBillEveryChargeOnce`)
  runs eight concurrent runs over two periods and checks both, and it fails with the lock removed.
* **One bill per currency.** A bill has one currency; charges in other currencies get their own bill
  of the same period (`bills` is unique per (account, period, currency)).
* **Credits are on the bill too.** The issued credit notes of the account made before the end of the period (section 9) are applied to
  the run's bills as **negative lines** of type `credit`, each on the bill of its currency after the charges; a currency with credits and
  no charges gets a bill of its own (the last bill of a customer who ended everything, with a negative balance). A run that finds only
  credits therefore makes a bill (`created`), where one that finds nothing makes none. Like a charge, a credit is on exactly one bill
  and the period's bills, once made, are not touched again: a credit issued after the period's bill waits for the next period's run.
* **State.** A new bill is `new` (TMF678 `CustomerBill.state`). Nothing moves it yet (payments are
  not allocated to bills): `amountDue` = `remainingAmount` = the gross less what checkout already
  collected (section 4a).

## 4. VAT and the one-time fee (owner decisions)
* **VAT is Rating's per-charge rate**, which Pricing took from the offering's catalog tax category.
  The service multiplies and rounds nothing: a line is a charge's net, tax and gross as Rating
  computed them (cents; the amounts must satisfy gross = net + tax, else the charge is held as
  `malformedCharge`). A bill's totals are the sums of its lines, so the tax of a bill is the sum of
  the per-line taxes (rounded per line, as Rating does), never recomputed from a bill-wide rate.
  `taxItem` groups the lines by rate (`taxCategory` VAT, `taxRate`, `taxAmount`, and an added
  `taxableAmount`).
* **An unknown rate is surfaced, never invented.** A charge whose `appliedTax` has no rate (absent or
  null; Rating refuses such an order today, so this is defence in depth against a later Rating) is
  **not billed**: it is in the run's `heldCharge` list with reason `taxRateUnknown` (a log warning too)
  and is reported by every run until Rating has a rate. A real 0% rate is a rate and is billed with no VAT.
  A charge that cannot be read at all is held as `malformedCharge`. A held charge never blocks the
  others. Rejected: billing it at 0% (an invoice with wrong VAT), and failing the whole run.
* **The one-time fee is a separate line**, with its own VAT; discounts and campaigns do not apply
  to it (Rating already left them out, and nothing here changes an amount). It is billed with the
  **first bill that follows it**: its charge is unbilled until then, like any charge, and it is a line
  of type `oneTime` next to the `recurring` ones.
* Recurring charges: Rating records one recurring charge per order item (the price of one billing
  period) when the order completes and never again; billing the same subscription every month is a
  Rating matter (`gap-025-rating-usage` and recurring cycles), not this service's.

## 4a. Checkout payment and the bill (decision)
* **What checkout pays.** The Order Capture saga charges the customer through Account Payment
  **before the order exists**: the cart's recurring gross only (the one-time fee is not part of it,
  `gap-008-onetime-fee-payment`). An order is `completed`, and `evt.order.management.completed`
  published, only after the saga completed, which needs the payment authorised (an order started from
  an accepted quote runs the same payment step; a held order is paid when its review approves it).
* **What Rating records from it.** Every recurring charge Rating produces today is created at that
  event: one per order item, the first billing period. So **a recurring charge is exactly the first
  period checkout already collected**, and billing it again would ask the customer to pay it twice.
* **What the bill does.** The recurring lines stay on the bill (it is the invoice of the period, with
  its VAT) but are shown as **paid at checkout**: each line has `paidAtCheckoutAmount` (its whole
  gross; an addition to TMF678), the bill has `paidAtCheckoutAmount` (their sum), and
  `amountDue` = `remainingAmount` = `taxIncludedAmount` - `paidAtCheckoutAmount`. The one-time fee
  line is owed in full. Stored as `prepaid_minor` on `bills` and `bill_lines` (migration 000003,
  `prepaid <= gross`), set when the bill is made by `domain.PrepaidAtCheckout` (recurring: the gross;
  anything else: 0). Rejected: dropping the recurring lines from the bill (an invoice without the
  item the customer subscribed to, and a wrong VAT summary), and leaving `amountDue` = gross with a
  note (a bill for money already paid).
* **Known limits.** This is an attribution by rule, not an allocation of a payment record:
  * the checkout payment is the cart's gross (Pricing rounds the VAT per rate over the cart) and the
    charge's gross is rounded per line (Rating), so they can differ by a cent; the bill trusts the
    charge;
  * a free cart (payment 0) has recurring charges of 0, so nothing is wrongly marked;
  * if Rating ever records recurring charges of later periods (recurring cycles, usage), those are
    **not** prepaid and the rule must tell them apart (`gap-025-invoicing-payment-allocation`);
  * no payment is linked to the bill, a later payment against it is not recorded, and the bill's
    `state` does not move. Real allocation (checkout payment and later payments to a bill) needs the
    customer id (the bill's `billingAccount.id`) to Account Payment's account uuid mapping
    (`GET billingAccount?relatedParty.id=`; payments are listed by `payment?account.id=<uuid>`): follow-up
    `gap-025-invoicing-payment-allocation`.

## 5. API (bearer token, `gap-025-invoicing-api-auth`)
Every path but the probes (`GET /healthz`, `/readyz`, `/health`) needs a valid bearer JWT (`pkg/apiauth`, see
`docs/architecture/API_AUTH.md`); an unknown path is a `401` too. The service does not start without `AUTH_ISSUER_URL` and
`AUTH_AUDIENCE` (checked before the database is opened). The scope is checked before the query string, the id or the body is read.

| Scope | Allows |
| --- | --- |
| `bill:read` | a customer's own bills and credit notes: the token needs the customer claim, and the billing account is the one whose id is that customer id (section 2: one account per customer, `billingAccount.id` is the customer id, as in Rating) |
| `bill:read:any` | the bills and credit notes of every billing account (operators, a calling service) |
| `billrun:create:any` | the bill run: operators only, no customer variant. A bill run makes bills and publishes `evt.bill.issued`, which tells the customer, so grant it to named operators or the scheduler of `gap-025-invoicing-periodic-run`, never to a customer-facing credential |

Ownership: a customer lists its own account's records (the `billingAccount.id` filter may be left out), naming another account is
`403` whether or not it has records, an empty `billingAccount.id=` is `400` (never "everyone"). A bill or credit note by id of another
account answers the same `404` as an unknown id. An operator names the account (the use case refuses a missing one with `400`). A
missing scope (or a customer token without the customer claim) is `403` with `error="insufficient_scope"`. The audit user (the
`audit.logged_actions` rows of a bill run and the `X-User-ID` of its `evt.bill.issued`) is the token's subject, never a header the
caller sent; the termination consumer's writes keep the event's user. Nothing in the stack calls the API today (the BFF and the periodic
run, `gap-025-invoicing-periodic-run`, would use client-credentials tokens).

| Method and path | Answer |
| --- | --- |
| `POST .../customerBillManagement/v4/billRun` | `{billingAccount, period, state, customerBill[], heldCharge[], @type: "BillRun"}`; 201 when it created bills, 200 otherwise; 400 invalid body, account id (1-128 chars) or period; 502 `chargesUnavailable` |
| `GET .../customerBill?billingAccount.id=` (+ `offset`, `limit` 1-500, `X-Total-Count`) | the account's bills, newest first; 400 without an account id |
| `GET .../customerBill/{id}` | one bill; 404 otherwise |
| `GET .../creditNote?billingAccount.id=` (+ `offset`, `limit` 1-500, `X-Total-Count`) | the account's credit notes (section 9; not TMF678, which has none), newest first; 400 without an account id |
| `GET .../creditNote/{id}` | one credit note; 404 otherwise |

A `CustomerBill` has `id`, `href`, `billDate`, `category` `normal`, `state`, `billingPeriod`,
`amountDue`, `remainingAmount`, `taxExcludedAmount`, `taxIncludedAmount`, `paidAtCheckoutAmount`, `taxItem[]`,
`billingAccount` (`id`, `@referredType` BillingAccount) and `appliedCustomerBillingRate[]`: the lines,
each an `AppliedCustomerBillingRate` with the charge's id (Rating's), `type`, `description`,
`taxExcludedAmount`, `taxIncludedAmount`, `paidAtCheckoutAmount`, `appliedTax[]`, `isBilled: true`, a `bill` reference and the
`characteristic`s orderId, itemId, offeringId, quantity. Money is `{unit, value}` with the value a
decimal number with two fraction digits, never a float. A bill that carries credit lines can have negative totals and a negative
`amountDue` (a credit balance), shown with its sign; a `credit` line's `id` is its credit note's and its amounts are negative. A bill also shows `carriedCreditAmount`, `creditBalance`, `carriedFrom[]` and `carriedTo` (the account credit
carried between bills, section 9).

## 6. Data
`bills` (one per account, period and currency) and `bill_lines` (one per charge), amounts in cents,
`CHECK`s on gross = net + tax and on the rate range, both tables audited by the
audit trigger (migration 000002, the acting user from `pkg/audituser`, as in the other Postgres
services). Every write goes through `TransactionManager.Run` (`WriteTx`; a test scans for a write on
the bare connection). `credit_notes` (migration 000006, audited; section 9), `bills.carried_credit_minor` and `bills.carried_to_bill_id` (migration 000007: the credit balance a bill took over, and the bill that took over this bill's balance; section 9) and, on `bill_lines`, `credit_note_id` (a credit line has no `charge_id`; a
`bill_lines_shape` check ties the line type to its columns and its sign) and `terminated_items.credit_settled_at`. A bill's totals may be
negative and its prepaid amount may exceed its gross (credit lines outweigh the charges): the checks of non-negative totals and of
`prepaid <= gross` moved to the lines, where `prepaid <= gross` still holds for every charge line. `outbox_events` (migration 000004) is the transactional outbox; it is the one
table without the audit trigger, on purpose (transient relay bookkeeping, the bill it reports is
audited on its own table).

## 7. Operation
Environment: `DB_URL`, `RATING_URL` (an http(s) URL), `RABBITMQ_URL`, `AUTH_ISSUER_URL`, `AUTH_AUDIENCE`, `AUTH_TOKEN_URL` and `RATING_CLIENT_ID` (all required; `RATING_CLIENT_SECRET` is empty for the dev-auth issuer, which takes any client id with no secret; for dev-auth runs `AUTH_ISSUER_URL=http://token-issuer:9000/`, refused in Kubernetes or with `APP_ENV=production`; `CUSTOMER_ID_CLAIM_KEY` optional), `HTTP_PORT`
(default 8080), `BILLING_INVOICING_OUTBOX_RETENTION` (default 168h), the `DB_*` pool settings of
`pkg/dbpool`. Compose: service `billing-invoicing`, port
8103 (`BILLING_INVOICING_PORT`), database `tmf_billing_invoicing_db` (`scripts/db-init.sql`).
The consumer needs the queue `q.billing.invoicing` and its binding (`scripts/rabbitmq/definitions.json`). Helm chart: `gap-025-invoicing-chart` (the service needs a database, `RATING_URL`, `RABBITMQ_URL`, `AUTH_ISSUER_URL`, `AUTH_AUDIENCE`, `AUTH_TOKEN_URL`, `RATING_CLIENT_ID` and `RATING_CLIENT_SECRET`; the
broker topology of section 8, an exchange, a queue with its dead-letter chain and a binding, must be
provisioned in tmf-gitops too, as the queue is declared passively in production).

## 8. Events published: `evt.bill.issued` (decision)
Customers were not told about new bills. The service now publishes one event per bill it makes;
Customer Engagement turns it into a notification (its `ARCHITECTURE.md` section 2).

* **Name and exchange.** `evt.bill.issued` (`rabbitmq.EvtBillIssued`), on the new topic exchange
  `ex.domain.billing`, declared in `scripts/rabbitmq/definitions.json` with the consumer's queue
  `q.customer.engagement.bills` (and its dead-letter chain). The name follows `evt.<entity>.<verb>`
  as `evt.quote.accepted` does. Contract: `docs/interfaces/billing-invoicing.json`.
* **Transactional outbox.** `RunBill` records the event with the bills in the same transaction
  (`ports.EventPublisher`, adapter `internal/adapter/publisher`, written on the transaction of the
  context like every other write), so a bill is never made unannounced and a rolled-back run
  announces nothing. A relay (`internal/adapter/worker`, the pattern of `services/appointment`:
  `FOR UPDATE SKIP LOCKED` batches, retry with backoff, `DEAD` after 8 failures reported at error
  level) publishes the rows at-least-once, and `pkg/outbox`'s pruner deletes the `PUBLISHED` rows
  older than `BILLING_INVOICING_OUTBOX_RETENTION` (default 168h). Only `X-User-ID` and
  `X-Correlation-ID` are stored with a row, never a credential.
* **When.** Once per bill, in the run that makes it (`state: created`). A re-run of a billed period
  (`alreadyBilled`) and a run with nothing to bill record nothing: the bill is the unit, so the
  consumer's idempotency key is `billId`.
* **Payload.** `billId`, `billingAccountId`, `customerId` (the same value, section 2), `period`,
  `currency`, `gross`, `amountDue` and `creditBalance` as decimal strings with two fraction digits (never floats),
  `billDate`. The consumers read non-negative amounts, so a bill with a negative total or amount due publishes `0.00` for it and what it
  owes the customer as `creditBalance` (the negated amount due, `0.00` otherwise). No personal data and **no due date**: the service has no payment terms, so none is
  invented (a due date needs them first).
* **Failure.** A broker outage leaves the rows `PENDING`/`FAILED` and the relay catches up; the
  bill run does not wait for the broker. A failure to write the outbox row fails the run (nothing is
  stored, the caller retries; a re-run bills the same charges).
* Rejected: publishing from the HTTP handler after the commit (a crash between the commit and the
  publish would lose the event for ever), and one event per bill run (a notification is per bill,
  and a run can make several, one per currency).
* **Known limit.** The bills made before this change (and any made while the relay is `DEAD`) are
  not announced; there is no backfill, as no customer asked to be told late about an old bill.

## 9. Ended products: `evt.order.management.termination.requested` (`real-product-termination-order`)
A customer ended a product (`services/order-management/docs/ARCHITECTURE.md` s.1.7). **Billing stops** for it:
* **The event** (queue `q.billing.invoicing` on `ex.domain.order`, dead letters `q.billing.invoicing.dlx` -> `.dlq`, pinned by
  `cmd/server/topology_test.go`; consumer wired with `rabbitmq.Supervise` like the other services, `RABBITMQ_URL` now also used to
  consume) carries the customer, the termination date and, per delete item, the order item the product was sold with
  (`originalOrderId`, `originalItemId`). The use case `ProductsTerminated` records them in `terminated_items(billing_account_id,
  order_id, item_key, terminated_at, termination_order_id)` (migration `000005`, audited, primary key on the first three so a redelivery,
  or a second end of the same item, keeps the first date), under the account's advisory lock so it takes turns with a bill run.
  The billing account is the customer id, as everywhere in this service (section 2).
* **The bill run** (`RunBill`) reads the account's terminated items and `domain.Select` **holds back** every charge of an ended item that
  Rating rated **at or after** the termination date: it is not billed and is reported in the run's `heldCharge` with reason
  `productTerminated` (like `taxRateUnknown`). Rating's item key is the item id, or `#<position>` when the item had no id; the termination
  names the item as Product Inventory does (id or position), so both forms match.
* **Pro-rata credit (owner decision 2026-12-28; `real-product-termination-refund-policy`).** The charges rated before the termination
  date are the period the customer started and, for the recurring charge, **already paid at checkout** (section 4a): they stay on their
  bill with the prepaid amount, and the **unused days of that period are credited on the next bill** by a **credit note**
  (`domain.CreditNote`, table `credit_notes`, `GET .../creditNote`). Rejected: voiding the unbilled prepaid charge (the customer paid at
  checkout, so voiding it would keep money with no VAT invoice behind it).
  * **When (the trigger and the safety net).** `ProductsTerminated` records the ended items and, in the same transaction, settles their
    credit from the account's charges, which it reads from Rating first. `RunBill` settles every termination still unsettled before it
    applies credits. So the credit exists as soon as the event is handled, and a termination whose charge Rating had not booked yet (a
    termination right after the sale) or that arrived while Rating was down (the termination is recorded all the same: a retry loop ending
    in the dead-letter queue would lose the hold above) is credited by the next bill run. `terminated_items.credit_settled_at` says a
    termination was decided (a note made, or nothing to credit) and is never looked at again.
  * **Which termination reasons (decision).** All of them. The event carries no reason (Order Management accepts a termination from the
    customer, or from an operator for the customer, and the sale is over), so every termination credits. A termination that must not
    credit (for non-payment, say) needs a reason in the event first; nothing today produces one.
  * **Which charge.** The item's **recurring** charge rated before the termination date. The one-time install fee is not credited (it is
    not a period of service) and a charge rated at or after the termination date is held, never invoiced, and so never credited: it can
    only happen when Rating books the charge after the termination was accepted, and then the prepaid money has no invoice line to credit
    (known limit, follow-up `real-product-termination-credit-followups`).
  * **The period (decision).** Rating records no billing period (it has no billing cycles) and every recurring price of the catalog is
    monthly, so the credited period is the **calendar month from the UTC date the charge was rated**, `[start, end)`: 2026-12-10 to
    2027-01-10, ending on the last day of a shorter month (31 Jan to 28 Feb), `domain.ChargePeriod`. It is the first period, which is the only
    one Rating books today; a later recurring cycle charge gets its own period by the same rule.
  * **The day count (decision).** Actual days of that period (28 to 31): `daysInPeriod = end - start`. The customer **used** the days from the
    start through the **day of the termination, in full** (a started day is a used day, nothing is credited for part of a day), and the
    rest, `unusedDays`, are credited (`domain.UnusedDays`); ended on the last day, or after the period, nothing is unused, so there is no
    credit note. Rejected: counting hours (a credit that changes with the minute of the click), and a flat 30-day month (a credit that
    does not add up to the price over the period).
  * **Rounding (decision).** Whole minor units (cents), **half up**, in exact integer math (`math/big`, no float): `net = round(chargeNet x
    unused / days)`, `tax = round(net x rate)` (as Rating rounds its VAT, half a cent up), `gross = net + tax`, so the note is a valid
    invoice amount (gross = net + tax) at its own rounding. The tax never exceeds the charge's tax. Rejected: `round(chargeGross x ...)`
    split afterwards (net and VAT of the note would not follow the rate to the cent). Amounts that round to nothing make no note.
  * **The timezone (decision).** UTC everywhere: the period start, the termination day and the day count are UTC calendar dates (a UTC day
    is exactly 24 hours: no daylight saving), as the bill periods are. The termination instant is the event's `terminationDate` (the
    moment the order was accepted).
  * **VAT (decision).** Reversed at **the rate of the credited charge** (`credit_notes.tax_rate` is copied from the charge, and is the rate of
    the credit line and of its `taxItem` group), never today's catalog rate; with the VAT-from-catalog decision (section 4) this is the rate
    the catalog gave when the product was sold. A 0% charge credits no VAT. The VAT summary of the bill is therefore net of the reversal
    per rate.
  * **Idempotency (decision).** One note per credited charge: `credit_notes.charge_id` is unique and the insert is `ON CONFLICT DO NOTHING`,
    under the account's lock, so a redelivered event, a second replica, a bill run racing the event and a second termination of the same
    item (the first date stands, section 9) all credit once. A note is applied once: its line is unique on `credit_note_id` and the update
    to `applied` is conditional on `issued`, so a run that is retried or raced makes a second bill that is refused whole.
  * **The link.** A note names the credited charge (`originalCharge`, Rating's id), and `originalBill` is the bill whose line carries that
    charge (read from the ledger, absent while the charge is on no bill yet); `appliedBill` is the bill that carries the credit line.
  * **Applied to the next bill.** See section 3: a negative `credit` line on the next bill the account gets, per currency. If that bill
    also has charges the credit reduces what is due; if the credits are worth more than the bill asks (`amountDue` negative: the first
    period was paid at checkout) the customer is owed the difference.
  * **A credit larger than the bill: kept as account credit (owner decision 2026-12-28).** When the credits are worth more than what a bill
    asks (the customer ended their last product, or the first period was paid at checkout), the bill's `amountDue` is negative and the
    difference is a **credit balance on the customer's account**: `creditBalance` on the bill (API) and in `evt.bill.issued`. It is **not
    refunded to the card by default**; it offsets future bills and is refunded only when the customer asks or leaves (account closure),
    which is `real-product-termination-credit-payout` (not built). Rejected: refunding to the original payment method automatically (the
    worker's recommendation, declined by the owner).
    * **Carried forward.** `domain.ApplyBalances`: the next bill run of a later period takes over, whole, the credit balance of every earlier
      bill of the account and currency that no bill has taken over yet (`OpenCreditBalances`: `period_end <= period start`, `amountDue < 0`,
      `carried_to_bill_id IS NULL`), as `carriedCredit` on the new bill, taken off its `amountDue` (migration `000007`: `bills.carried_credit_minor`,
      `bills.carried_to_bill_id`). It is money, not a charge: no line, no VAT effect (the VAT was reversed by the credit note's line). A
      balance larger than the new bill leaves that bill with a negative `amountDue`, which is carried on by the run after it: **a balance is
      never lost**. A run never makes a bill only to carry a balance (nothing to bill, nothing carried: it stays open on its bill, visible).
    * **Idempotent.** A balance is marked taken over by a conditional update (`carried_to_bill_id IS NULL`, one row or the run rolls back whole)
      in the transaction of the bill that takes it, under the account's lock, so a retried or raced run offsets one bill only, and the period's
      unique key keeps a re-run from making a second bill. A re-run of a billed period changes nothing.
    * **Visible through the API.** `customerBill` shows `carriedCreditAmount`, `creditBalance` (what that bill owes the customer, `0.00` when it
      asks money), `carriedFrom[]` (the bills whose balance it took over) and `carriedTo` (the bill that took over its balance, absent while the
      balance is open); `amountDue`/`remainingAmount` already include the carried credit and are negative for a balance.
  * **What works end to end today, and what is white-box.** Works with the real broker, database and HTTP (`cmd/server` tests): the
    termination event makes the note, a redelivery changes nothing, a Rating outage still records the termination and the bill run
    settles the credit, the run applies the credit as a negative line with the reversed VAT, a credit-only run makes the final bill with a
    negative balance, `evt.bill.issued` carries the balance. **White-box:** Rating books one recurring charge per order item when the order
    completes and has no cycles, so a customer with a product that has no other charge gets the credit on a bill of its own, and there is
    no "next period's bill with charges" in the platform yet (it comes with `gap-025-rating-usage` and recurring cycles; the code applies
    credits to such a bill and the tests exercise it with charges rated by a stand-in Rating). Bill runs are on demand (section 3), so
    the "next bill" is whenever one is run. The payout of a credit balance on request or account closure
    (`real-product-termination-credit-payout`), and telling the customer the balance (Customer Engagement ignores `creditBalance`), are not built.
* **Today no charge is held.** Rating books the first period at the order (it has no billing cycles yet), so a termination, which only
  happens after the sale, finds nothing rated at or after its date: the first-period charge is still invoiced (paid at checkout, amount due 0)
  and the hold is the guard for the periodic charges Rating will book (`gap-025-rating-usage` and recurring cycles). The behaviour is covered by the
  unit, repository and broker-level tests and by a smoke that rates a later charge.
* **Errors.** A payload that is not JSON, or an event without customer or date, with no delete item, or one that names no order item, is
  dead-lettered (`rabbitmq.Permanent`); a database failure is retried.
