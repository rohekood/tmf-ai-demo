# Architecture: Billing and Invoicing Service

## Overview
Billing and Invoicing turns the **charges Rating recorded on a billing account into a customer
bill** (TMF678 `CustomerBill`; `docs/ANALYSIS.md` s.2.2, `docs/ANALYSIS_BROADBAND.md` s.1.1
Invoicing; owner answer D to Q1 on `gap-025-order-to-cash-scope`). This is the **first slice**: an
on-demand bill run per billing account and the read API of the bills. **Dunning is out of scope**
(docs), and so are bill documents (PDF) and bill delivery. The bill **knows how it was paid**: the checkout payment of an order is allocated to the bill of its first recurring period, and a later payment that names a bill reduces what the bill asks and moves its state (section 4a). Telling the customer a bill exists is not done here: the service publishes `evt.bill.issued` and Customer Engagement sends the notification (section 8).

```
POST billRun {billingAccount.id, period?} --> GET rating /appliedCustomerBillingRate?billingAccount.id=
                                          --> GET account-payment billingAccount?relatedParty.id= , payment?account.id=
                                          --> one transaction: lock account, allocate later payments, bills of the
                                              period?, ledger, insert bills and their checkout allocations
POST paymentAllocation {billingAccount.id} --> the same payment read and the allocation step alone
GET customerBill?billingAccount.id= | customerBill/{id}
```

Hexagonal like `services/rating` (`internal/core`, `internal/usecase`, `internal/adapter`),
PostgreSQL via GORM and golang-migrate. The service publishes one event, `evt.bill.issued`, through the
transactional outbox (section 8), and consumes two, `evt.order.management.termination.requested`
(section 9) and `evt.order.management.completed` (section 4a), and Account Payment's `evt.payment.refunded` (section 4a, "A voided or refunded bill payment"), from `q.billing.invoicing`. A bill run also reads the customer's
payments from Account Payment (section 2). The probes report the database, the broker connection and the consumer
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

## 2. Billing accounts and how a bill finds its payments (decision, `gap-025-invoicing-payment-allocation`)
Account Payment keeps **one billing account per customer** (`billing_accounts.customer_id` is unique)
and Rating names the account on a charge by the **customer id** (`billingAccount.id`). Bills are
keyed per billing account by that same id (`bills.billing_account_id`), so the bill of a charge's
account is the account of the charge with no lookup, and a closed account's charges are still billed
(Account Payment keeps closed accounts, and Rating decides which charges exist).

Account Payment's TMF666 account and its payments use **the account's own uuid** instead, so the bill and its payments meet through
the customer, in two steps (`internal/adapter/paymentclient`, `ACCOUNT_PAYMENT_URL`):
1. `GET /tmf-api/accountManagement/v4/billingAccount?relatedParty.id=<customerId>` (the bill's `billingAccount.id`) gives the account's uuid;
2. `GET /tmf-api/paymentManagement/v4/payment?account.id=<uuid>` (paged 500 at a time, up to 100,000) lists its payments.

**Several accounts (decision, `gap-025-invoicing-payment-allocation-followups`).** Today a customer has exactly one account (the unique
`customer_id` is a database constraint, so the question has an answer: no). The client still reads **every** account the lookup lists (one
page of up to 500, each account's payments paged from offset 0) and returns all their payments together, instead of `limit=1`: if that
constraint is ever relaxed no account's payments are ignored (charges held for ever, later payments never allocated). Rejected: keeping
`limit=1` (silent loss), and failing when there are two (a billing outage for money that is in fact readable).

* **Pull, not events (decision).** The bill run reads the payments when it runs, as it reads the charges (section 1). Account Payment
  publishes no payment event and has no outbox (its `ARCHITECTURE.md` s.5 explains why), and a bill is made once per period, over all
  of its charges: a payment event per payment would only fill a second table the run would read. Rejected: a payment event from Account
  Payment (a new contract, an outbox there and a consumer here, for no consumer that needs to be told).
* **The failure modes.** (1) Account Payment cannot be read (down, a non-200, a malformed page or amount): a bill run and a payment
  allocation fail with `502 paymentsUnavailable` and **change nothing**: a run that cannot tell what was paid would either bill money
  already collected or call a bill paid on a guess. (2) The customer has **no account** (it predates the customer event, or the event
  was lost): it has no payments, which is an answer, not an outage. Nothing is then allocated and the run **holds back** the recurring
  charges of the customer's orders (`checkoutPaymentNotFound`, section 4a) instead of billing them as unpaid. (3) A payment on the
  account that names a bill which is not the customer's, or does not exist, or has another currency is **skipped and logged**
  (`skipped[]` of a payment allocation), never forced onto a bill.
* **Reverses an earlier decision.** The first slice did not call Account Payment ("rejected: resolving Account Payment's own account uuid
  per run: a second runtime dependency"). The dependency is the point of allocating a payment: a bill that is marked paid by a rule
  cannot tell money received from money assumed. The API has no authentication yet
  (`gap-025-account-payment-api-auth`): the client sends no credential and is cluster-internal, as that task's description says; when it
  lands the client presents a client-credentials token like the Rating client does (follow-up `gap-025-invoicing-account-payment-client-token`).

## 3. The bill run
`POST /tmf-api/customerBillManagement/v4/billRun` with
`{"billingAccount":{"id":"<customer id>"},"period":"2026-12"}` (`period` is a calendar month in UTC;
it defaults to the current month; a month that has not begun is a 400). Not part of TMF678: it is
the on-demand operation of this service (TMF678's `customerBillOnDemand` makes one bill of one
account; a run here makes one bill per currency and reports held charges, so it has its own
resource). The body is strict: an unknown field is a 400.

* **Trigger (decision): on demand, and periodically by the cycle of section 4d.** The request
  bills one account on demand; the cycle (`gap-025-invoicing-periodic-run`) makes the same run for
  every account this service knows, once a month, for the month that ended.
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
* **State.** A bill's TMF678 `CustomerBill.state` is `new`, `partiallyPaid` or `settled` by what was paid on it, and
  `amountDue` = `remainingAmount` = the gross less what checkout paid, less what later payments paid, less the credit carried in
  (section 4a). The run reads Account Payment and allocates the later payments of the account before it bills.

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
* **One fee per unit, charged on the first bill (owner, 2026-12-26).** The install fee is not taken at
  checkout. Pricing multiplies the offering's one-time price by the item's quantity into the charge's
  net, Rating records that as the item's one `oneTime` charge, and the first bill carries it as a line
  of its own and owes it in full (section 4a: only recurring lines are prepaid). Quantity 2 is a fee of
  two units on one line, with VAT on the whole. The collection (section 4b) then asks for what the bill
  still owes, which is that fee. `TestRun_TheFirstBillIsChargedItsInstallFeePerUnitOnce` proves it
  end to end with quantity 2.

## 4a. Payments and the bill (decision, `gap-025-invoicing-payment-allocation`)
* **What checkout pays.** The Order Capture saga charges the customer through Account Payment
  **before the order exists**: the cart's recurring gross only (the one-time fee is not part of it,
  `gap-008-onetime-fee-payment`), as a payment whose idempotency key (`correlatorId`) is the saga id. An order is `completed`, and
  `evt.order.management.completed {sagaId, orderId, customerId, ...}` published, only after the saga completed, which needs the payment
  authorised (a free cart has no payment row: its recurring charges are 0).
* **The link: order -> saga -> payment.** Rating's charges name the **order**, Account Payment's checkout payment names the **saga**, and the
  completed event is the only place that has both. The service consumes it (`HandleOrderCompleted`, bound to `q.billing.invoicing` for the key
  in `scripts/rabbitmq/definitions.json`, pinned by `cmd/server/topology_test.go`) and records `order_sagas(order_id, billing_account_id,
  saga_id)` (migration 000008, audited; the first saga of an order stands, a redelivery is a no-op). A body that is not JSON or lacks the
  saga, the order or the customer is dead-lettered; a database failure is retried. Rejected: Rating storing the saga id as a charge
  characteristic (a change to Rating and its stored charges for something only Billing needs), and matching payment and charge by amount and
  time (not a link).
* **What the bill does.** A bill run reads the account's payments (section 2) and `domain.Select` links them to the bill:
  * a **recurring** charge whose order has no recorded saga is **held back** (`heldCharge` reason `orderNotRecorded`: the completed event
    has not been consumed yet, or the order predates it), and one whose saga has no captured payment of that currency on the account is
    **held back** (`checkoutPaymentNotFound`). It is neither billed as unpaid (the customer may have paid it) nor called paid. The next run bills it once the
    link is known. The one-time fee needs no payment (it is not part of the checkout payment) and a free item (gross 0) was never charged.
    Only captured (`done`) payments that name no bill count: a declined, voided or refunded one is not money received.
  * the recurring lines of an order are **prepaid by that order's payment**, oldest line first: `prepaid` of a line is what the payment still
    has left, up to the line's gross, and the bill's `paidAtCheckoutAmount` is their sum. A charge of a **later period** (Rating records
    those once it has cycles, `gap-025-rating-usage`) finds the payment used up and is billed in full: the rule no longer depends on the
    charge's type. What a payment has left is its amount less what earlier bills took (`payment_allocations`, kind `checkout`), so an order
    whose charges reach two bills pays each once.
  * the **cent difference (decision)**. Checkout paid the cart's gross (Pricing rounds the VAT per rate over the cart), the charge's gross
    is rounded per line (Rating): they can differ by a few cents. **Within `domain.RoundingBound` the lines count as paid in full**: the bound
    is what rounding can explain, `(k+1)/2` cents for each VAT rate of `k` recurring lines of the order in the bill (each line is off by at most
    half a cent, the cart's rounding by half a cent), summed over the rates; it replaces the earlier "a cent per line", which let an order of many
    lines be written off by many cents. The difference is recorded on the allocation as `rounding` (positive: the payment was short and the bill
    wrote the cents off; negative: the payment was more and the cents stay with the payment, **not credited**).
    **The books reconcile (invariant).** `amount_minor` is always **what the allocation took off the bill** (the lines' gross in the rounding case),
    so the allocations of a bill add up to `bills.prepaid_minor`; the cents live in `rounding_minor` only. What the allocation used of its payment is
    `amount_minor - rounding_minor` (`Allocation.Consumed`): a payment a cent over is used up whole, so that cent never prepays the order's next bill.
    Migration 000009 moves the cents of allocations made earlier (`amount_minor += rounding_minor` on checkout rows). **The write-off is reported**:
    the bill run answer has `writtenOff[]` (`bill`, `payment`, `orderId`, `amount`: the positive roundings of the bills in the answer, a re-run
    included) and a run that makes a bill logs each at warn.
    **Beyond** that, the payment decides: a smaller one pays the oldest lines and leaves the rest due, a larger one pays every line and keeps
    the remainder for the order's other charges (a held one, a later bill). Rejected: trusting the charge and ignoring the payment (the old
    rule: no record of the cent), and crediting an overpayment of a cent as account credit (it would turn a rounding artefact into a
    balance that must be refunded on request).
  * the allocation is stored with the bill (`payment_allocations`, primary key payment and bill), so the bill shows the payment that paid it
    (`payment[]` of the API, section 5). Bills made before migration 000008 were prepaid by the old type rule and have no allocation: their amounts stand.
* **Later payments (decision).** A payment made after checkout pays the bill it **names**: Account Payment's payment carries the TMF676
  `paymentItem` `[{"item":{"id":"<customerBillId>","@referredType":"CustomerBill"}}]` (stored as `payments.bill_id`, migration 000006 there;
  part of the request fingerprint only when present, so stored payments still replay). Rejected: allocating any other captured payment of the
  account to the oldest open bill (a checkout payment whose order's completed event has not been consumed yet would be taken for a payment on
  account and would pay the wrong bill). The allocation happens in `AllocatePayments`, at the start of a bill run (under the account's lock) and on demand
  (`POST .../paymentAllocation`, scope `billrun:create:any`, section 5): every captured payment that names a bill of the account, in its
  currency, and is not allocated yet is allocated whole to that bill, **once per payment id** (unique index `payment_allocations_later_key`; the
  repository answers "already allocated" and changes nothing). The bill's `paid_minor` grows by it and `amountDue` = `remainingAmount` =
  `taxIncludedAmount` - `paidAtCheckoutAmount` - `paidAmount` - `carriedCreditAmount`. A payment above what the bill asks leaves a negative
  amount due: **account credit** like any other (section 9, owner decision 2026-12-28): carried to the next bill of the currency and refunded on request only.
  A payment that names no bill, a bill of another customer, or no bill that exists changes nothing.
  **A payment naming a bill whose credit was already carried on (decision, `...-followups`).** The bill's credit balance now sits on the later bill
  (`carried_to_bill_id`), which nothing offers for refund on the first. The repository therefore follows `carried_to_bill_id` to the end of the carry
  chain (under row locks, inside the account's lock) and allocates the payment to **that** bill: its `paid_minor` grows, so the money is part of the
  open bill's credit balance, carried on or refunded on request like the rest. The allocation row (and `allocated[]` of `paymentAllocation`) names the bill
  that holds the credit, not the one the payment named; the carried bill keeps its books as they were. Rejected: growing the carried bill's own
  `paid_minor` (its negative balance is already carried, so the extra credit would be unreachable, the very problem), and a new credit-balance record
  (a second mechanism beside the bill's amount due).
* **Lock order in `AllocatePayments` (decision, `gap-025-invoicing-allocation-lock-order`).** `LockAccount` is the first statement of the
  transaction; the only read before it is the payment list from Account Payment (over HTTP, not the database). Reads taken before the lock would
  **not** make the allocation write stale amounts: `AllocateToBill` re-reads the bill `FOR UPDATE` (READ COMMITTED sees what a bill run just committed),
  follows `carried_to_bill_id` to the end of the chain and writes `paid_minor` from that locked row, and the unique index on the payment makes the
  allocation once-only, so a carry committed in between cannot double-count credit or overpay a bill; `GetBill` before it only checks account and
  currency, which never change. What does break is the **lock order**: a bill run takes the account lock and then bill row locks (`CreateBills` marks
  the carried bills), so an allocation that wrote first would hold a bill's row lock while waiting for the account lock and deadlock with the run
  (PostgreSQL kills one of them, `40P01`). `TestAllocatePayments_TakesTheAccountLockBeforeAnyBillRowLock` fails with a deadlock when the lock is
  moved after the write; `..._WaitsForTheAccountLockHeldByABillRun` alone did not catch that. Rejected: relying on the row locks alone (the run
  reads `OpenCreditBalances` without a row lock, so the account lock is what keeps a balance from moving under it).
* **`CustomerBill.state` (decision).** `new` while nothing is paid (nothing at checkout, by a later payment or by carried credit),
  `partiallyPaid` while something is and something is still due, `settled` when nothing is due any more (a bill that owes the customer is settled too).
  It is stored (`bills.state`) and moved by the allocation in the same transaction, and set from what was paid when a bill is made (so a bill whose
  recurring lines were all paid at checkout is `settled` from the start, and a bill with a one-time fee still due is `partiallyPaid`). No other state
  (`onHold`, `validated`, `sent`) is used yet.
* **A voided or refunded bill payment (decision, `gap-025-invoicing-payment-reversal`).** Account Payment keeps a captured payment that was
  undone readable with status `voided` (the saga that took it was compensated) or `refunded` (its money was given back), and the payment list
  Billing already reads shows it; no event of Account Payment says it. **Billing reads the status it pulls** instead of consuming an event
  (none exists; a new one would be a second path to the same fact and could be lost, while the list is read at the start of every bill run and
  every `paymentAllocation` call). In `allocateLater`, under the account's lock, every payment that names a bill and is `voided` or `refunded`
  has its allocation reversed (`ReverseAllocation`, looked up by payment id **and billing account**, so another account's payment id is never touched), **once per payment id**: the allocation row stays (`reversed_at`, `reversed_status`,
  migration 000010) and the unique index keeps a reversed payment from ever being allocated again; a payment reversed before Billing allocated it
  has nothing to reverse and is never allocated (not `done`).
  * **The bill.** `paid_minor` falls by the allocation's amount, so `amountDue`/`remainingAmount` rise by it, and `state` is recomputed in the
    same transaction (`settled` -> `partiallyPaid` or `new`). The bill's `payment[]` lists the payments that pay it, so the reversed one drops
    out and `paidAmount` equals the sum of `payment[]`. A settled bill is **reopened in place**: it asks for the money again on the same bill
    (no new debit document), because the bill's books are what the payments say and nothing in the service closes a bill (there is no closed state or
    period lock: the states are `new`, `partiallyPaid`, `settled`).
  * **A carried credit chain is unwound consistently.** The allocation names the bill that held the money when it was allocated (the end of
    the carry chain then). If that bill's credit balance was carried on since, the credit it lost (`domain.CreditShrink`: the credit before less
    the credit after) is taken off the `carried_credit_minor` of the bill that took it over, then off that bill's carrier, and so on as far as
    the credit went (a bill whose credit is used up stops the walk), each bill's state recomputed, all under row locks taken in carry order (the
    order `AllocateToBill` takes them in). A later bill that was settled by credit that no longer exists asks for it again. Credit notes are
    untouched: they are charges in the bill's gross, not payments.
  * **Audited.** The change runs in the transaction manager's transaction, so the audit trigger on `payment_allocations` and `bills` records the
    acting user (`pkg/audituser`: the token subject, else `system.billing-invoicing`); each reversal also logs at warn, and the answer of
    `paymentAllocation` has `reversed[]` (`payment`, `bill`, `amount`, `status`).
  * **Not covered.** A refund of a **checkout** payment (it names no bill) is a whole-order matter and unchanged: the order's charges are then not
    billed (a bill already made keeps its prepaid amounts). A credit balance already **paid out** to the customer on request cannot be clawed back
    (`real-product-termination-credit-payout` is not built); when it is, it must consult the reversals.
* **Known limits.** (1) A reversal needs the bill run or `paymentAllocation` to read the list: a refund is taken off the bill at the next
  run or operator call, not the moment Account Payment refunds, and a refund of a checkout payment is not reversed on a bill already made.
  **Decision (`gap-025-invoicing-payment-reversal-trigger`): the refund notice triggers it.** The earlier decision (`...-followups`) kept it
  pull-based because no path refunded a bill-naming payment and the events named no account. Account Payment now has an authenticated operator
  refund of a bill payment (`services/account-payment/docs/ARCHITECTURE.md` s.3a) whose `evt.payment.refunded` carries `customerId` (Billing's
  billing account id; `billingAccountId` is Account Payment's own uuid and is not used here), and `HandlePaymentRefunded` (queue
  `q.billing.invoicing`, binding `ex.domain.order` -> `evt.payment.refunded`, pinned by `cmd/server/topology_test.go`) calls
  `AllocatePayments(customerId)`: the same reconciliation `paymentAllocation` does, so the reversal is noticed when the refund happens. No new
  use case or table: `AllocatePayments` is idempotent (a payment is reversed once per id) and takes the account's lock first, so a
  redelivery, two notices and a bill run racing the notice change nothing twice (proved against PostgreSQL through the broker:
  `TestRun_ARefundNoticeTakesThePaymentOffItsBillWithoutABillRun`). The notice also arrives for the refund of a cancelled order; the
  reconciliation then finds nothing of a bill payment to reverse and costs one read of Account Payment. A notice that is lost, or whose
  reconciliation fails after the retries (Account Payment down), is dead-lettered and the next bill run or `paymentAllocation` reverses it all
  the same. The periodic run (section 4d) reads every account's list when it bills the account. `evt.payment.voided` is not
  consumed: nothing voids a bill payment.
  (2) Pay by instalments of one line, several
  payments naming one bill and a payment naming several bills are not modelled: each payment pays one bill whole. (3) The allocation is
  triggered by a run or an operator call; the bill run of the cycle (section 4d) does it for every account each month, and the allocation publishes no
  event of its own (`evt.bill.issued` is about a new bill, and no consumer needs to be told a payment arrived). (4) With the opt-in `mock-billing` stand-in
  (`SAGA_PAYMENT_CONSUMER=false`) no checkout payment is in Account Payment, so a bill run holds the recurring charges (`checkoutPaymentNotFound`).
  (5) Orders completed before the completed event was consumed have no recorded saga. With `ORDER_MANAGEMENT_URL` set, a bill run
  backfills them (`gap-025-invoicing-order-saga-backfill`): for the order of each unbilled recurring charge with no row in `order_sagas`
  it reads the order from Order Management (`GET .../productOrder/{id}`, `internal/adapter/orderclient`; the order's `externalId` is its
  checkout saga, `relatedParty` role `customer` its customer) with Billing's own client-credentials token (scope `order:read:any`,
  `ORDER_MANAGEMENT_CLIENT_ID`/`_SECRET`), before the run's transaction (no request under the account's lock), at most 20 orders per run (more pending: the next run goes on in order-id order after the last order id looked up, so orders recorded between runs skip none; the cursor is per replica and in memory, lost on restart),
  and records it as the event would (`RecordOrder`, idempotent: the first saga stands, so a race with the event or another run changes
  nothing). Only an order that is `completed`, names the account's customer and has a saga is recorded; an unknown, uncompleted or
  foreign order, a failed lookup or a failed record is logged and leaves the order held (`orderNotRecorded`): a lookup never fails the
  run, and the next run tries again. Without `ORDER_MANAGEMENT_URL` there is no backfill and such orders stay held until recorded
  by hand. Rejected: a one-off replay of the old events (the broker keeps no history, and Order Management would have to re-publish,
  which every consumer sees), and a CLI/admin job (a second entry point to deploy; a bill run already knows exactly which orders are
  missing).

## 4b. Collecting a bill (decision, `real-recurring-bill-collection`)
A bill nobody charges is only a document, so each issued bill is charged through Account Payment, once.

* **A collection per bill.** `CreateBills` inserts a row of `bill_collections` (primary key `bill_id`: at
  most one collection per bill, ever) in the same transaction as the bill, state `pending`, due at the
  bill's date. Bills that existed before migration 000011 are backfilled as `skipped`
  (`predatesCollection`): history is never charged retroactively.
* **States.** `pending` (waiting, or waiting to retry), `collecting` (claimed by a worker, with a lease
  in `claimed_until`), `charged` (Account Payment took the money; not yet allocated), then the terminal
  `collected` (allocated, the bill is settled), `failed` (see below), `notDue` (nothing was owed when
  looked at: the bill was already paid or the amount is not positive) and `skipped` (nothing was charged and nothing will be, and it is **not a
  failure**: a bill that predates collection, or one the customer has not agreed to have charged automatically, see "Consent" below; the
  reason is in `failureReason`). A terminal state is
  never left: every update names the states it may move from (`state IN (...)`), so a late or
  duplicated writer changes nothing.
* **Off by default.** `BILL_COLLECTION_ENABLED` (chart `env.collectionEnabled`) is `false` unless set
  to `true`: off, the collection worker does not start, so nothing is charged, while bills still get
  their `pending` collection row (so turning it on later charges the bills that waited). The service
  logs at start whether collection is enabled. The reason is consent: an off-session charge of the
  card on file (a merchant-initiated transaction) needs the customer's agreement to it, with evidence of
  acceptance (PSD2/card-scheme rules). The consent is built (Account Payment's ARCHITECTURE.md section 3c,
  `real-bill-collection-consent`) and only a consented customer is charged, so switching collection on never
  charges the backlog or anyone who has not agreed; it stays off by default until the checkout asks for the
  consent (`real-bill-collection-consent-checkout`) and the owner approves the wording. A value that is not
  `true` or `false` stops the service at start.
* **Consent: no consent, no charge (`real-bill-collection-consent`).** The call to Account Payment carries
  `billIssuedAt` (the bill's date). Account Payment charges only when the customer agreed to recurring charges
  with the payment method on file **at least 10 s before that time (clock skew margin)** and has not withdrawn it (its ARCHITECTURE.md section
  3b); otherwise it answers 409 `noConsent`, `consentWithdrawn` or `consentAfterBill` and captures nothing. Billing
  records that as **`skipped` with that code as `failureReason`** (`CollectionResult.NotCharged`): no charge, visible
  on the bill's `collection`, never retried (a bill issued before the customer agreed is never charged
  automatically, and a withdrawal stops the charge of a bill already issued), and not logged as an error. It is
  decided by Account Payment, where the money moves, so no caller can skip it; Billing only needs the time.
  **Clocks**: the time sent is Billing's (`bills.bill_date`), Account Payment compares it with its own clock, and no clock
  synchronisation is assumed: a consent covers a bill only when given at least 10 s before `billIssuedAt` (Account Payment's
  ARCHITECTURE.md section 3c, "Two clocks"), so skew never charges a bill on a consent that postdates it. The reasons of a
  skipped collection (`predatesCollection`, `noConsent`, `consentWithdrawn`, `consentAfterBill`) are listed in the contract's `collection.failureReason`. Rejected: a
  new state `notConsented` (a second migration of the state check for the same meaning as `skipped`) and reading the consent in Billing
  too (two copies of the rule). A later re-queue of a skipped bill is an operator action (`real-recurring-bill-collection-followups`).
* **The worker.** When enabled, every replica runs a `CollectionWorker` (`BILL_COLLECTION_INTERVAL`, default 15s) that
  calls `Service.CollectDue`: it claims up to 20 due rows with `FOR UPDATE SKIP LOCKED` and a lease
  (2 minutes, longer than a charge takes), so two replicas never take the same row and a worker that dies
  mid-charge leaves a row that becomes claimable again when its lease ends. Polling the table instead
  of a queue needs no new exchange, queue or binding (nothing changes in `scripts/rabbitmq`), and a
  lost or redelivered message cannot matter because there is none. Rejected: a command message per
  bill (a new queue, its dead-letter chain and GitOps topology, for no gain over the table that must
  exist anyway to record the result).
* **What a pass does for a claimed row.** It reads the account's payments from Account Payment, locks the
  account, allocates the payments that name a bill (section 4a: a charge that succeeded earlier but was
  never recorded is found here) and computes what the bill still owes. **Every attempt, a retry too,
  starts from the books as they are now**, never from what an earlier attempt saw (a retry follows a
  backoff of up to an hour or a lease that ran out, and a manual payment, a credit or a carried-credit
  allocation can change what the bill owes meanwhile). First the account's payments are searched for
  one under the bill's key `bill-<billId>`: if there is one, an earlier attempt reached Account Payment
  and only its answer was lost, so it is **adopted** (captured: recorded and allocated; declined:
  recorded as `failed`) and the gateway is not asked again, whatever the bill owes now. Otherwise:
  nothing owed is `notDue` (no charge); any other amount is fixed on the row (re-fixed when it differs
  from the earlier attempt's) and charged. **The key is never changed for a changed amount**: a
  re-fixed amount is charged only after the search found no payment under the key, and the one case
  the search cannot see is a capture the gateway made when Account Payment crashed before storing it. A
  fresh key there would charge the bill twice with nothing to stop it; the same key makes the gateway
  and Account Payment refuse the different amount (`idempotencyKeyReused`, recorded as `failed` with
  `collectionRejected` for an operator), so the one case that cannot be proven fails closed. Then it calls Account Payment (`POST .../billCollection`,
  body `{customerId, bill:{id}, amount}`, the bill's currency) with the service's own client-credentials
  token (scope `payment:collect:any`, `ACCOUNT_PAYMENT_CLIENT_ID`/`_SECRET`, same `AUTH_TOKEN_URL`).
* **Exactly once, in layers.** (1) The row's primary key and its state-guarded updates. (2) The lease
  and `SKIP LOCKED`: one worker holds a row. (3) A retry first adopts the payment under the bill's key, and a changed amount is only ever charged when none exists. (4) Account Payment keys the charge
  `bill-<billId>` under its payment lock and stores the result, so asking again, after a lost answer, a
  crash after the money moved, a lease that ran out under a slow worker or a second replica, returns the
  first payment (`Idempotent-Replayed: true`) and never a second charge; the same key with another
  amount or currency is refused. (5) The gateway itself is keyed the same way (gateway contract section 3).
  Proved against PostgreSQL by concurrent claims that never share a row, by several replicas over many
  bills (`TestRun_ReplicasChargeEveryBillExactlyOnce`), by a lost answer
  (`TestRun_ALostAnswerIsRetriedAndTheBillIsStillChargedOnce` and, with a changed amount, `TestCollect_ACaptureWhoseAnswerWasLostIsSettledNeverChargedAgain`) and by a replica that dies mid-charge
  (`TestRun_ARestartInTheMiddleOfTheChargeDoesNotChargeTwice`).
* **Success.** The payment names the bill, so the same allocation as section 4a records it (`charged`,
  then `collected` once allocated, which `settle` repeats safely if it is interrupted), the bill's
  `paidAmount` and state move and `amountDue` goes to 0.
* **Failure is recorded on the bill.** A decline (`failureReason` is the gateway's reason, for example
  `InsufficientFunds`, or `declined`) and a definite refusal by Account Payment (`noPaymentMethod`: the
  account has no captured payment to take the method from; `unknownAccount`; `accountNotActive`;
  `collectionRejected` for a request it will never accept) end the collection as `failed`, with the
  reason, the attempt count and the time on the bill's `collection` object. The bill stays as it was
  and keeps asking for its money, and `amountDue` says so. A failure to reach Account Payment (a 5xx,
  a timeout, a token failure) is not an answer: the row goes back to `pending` with a doubling backoff
  (30s, cap 1h) and the attempt is counted; after 8 attempts it is `failed` with
  `collectionUnavailable`. The error text is kept on the row for operators and never shown in the API.
* **The bill's API** gets `collection` `{state, attempts, amount, payment, failureReason, lastUpdate}` (`failureReason` also carries the reason of a
  `skipped` collection: `predatesCollection`, `noConsent`, `consentWithdrawn`, `consentAfterBill`).
* **Method on file.** There is no stored mandate table. Account Payment takes the payment method of the
  account's latest captured payment (the checkout's), see its ARCHITECTURE.md section 3b and the gateway
  contract section 2.4. The customer's consent to later charges is Account Payment's (section 3c there). Retrying a declined bill (dunning),
  and updating the method are not built (`real-recurring-bill-collection-followups`).
* **No retry after a decline.** A declined bill is `failed` for good and is not charged again until a
  dunning policy is decided: asking a card again and again has a cost for the customer and the merchant,
  and the policy (when, how often, how the customer is told) is the owner's. Overdue bills are chased by section 4c, which reminds and never charges.

## 4c. Overdue bills: dunning (decision, `real-dunning-overdue-bills`)
An unpaid bill used to stay `new` for ever and nobody was told. Billing now notices a bill that is
past its due date, says so with events and, later, asks for the customer's service to be suspended.
It **charges nothing**: collection (section 4b) is the only thing that moves money and only under the
customer's consent. A bill the collection skipped for lack of consent (`noConsent`, `consentWithdrawn`,
`consentAfterBill`) is never charged automatically, so it is exactly a bill the customer has to pay
themselves, and dunning chases it like any other. A customer who paid late is refunded nothing (refunds
happen only on request, owner decision).

* **TMF678 has no overdue state.** `CustomerBill.state` takes the values that say what was paid (`new`,
  `partiallyPaid`, `settled`, ...), and lateness is expressed by `paymentDueDate` set against
  `remainingAmount`; suspension and dunning belong to no TMF678 operation (TMF666 has the account's
  `paymentStatus`, TMF670 the payment method; neither defines a dunning process). So `bills.state` is left
  to `BillState` and the overdue fact is a record of its own, `bill_dunning` (migration 000012), shown on the
  bill as `dunning` (an addition to TMF678). Rejected: a new `overdue` value in `state` (outside TMF678's
  values, and it would hide whether the bill was new or partially paid) and a boolean on `bills` (no place
  for the reminders and the suspension request).
* **The schedule is a placeholder.** The owner has not decided these numbers (task
  `real-dunning-schedule-owner-decision`); they are settings with marked defaults, validated at start
  (`domain.DunningPolicy`): `DUNNING_PAYMENT_TERMS_DAYS` (14: the due date, TMF678 `paymentDueDate`, is the
  bill date plus this; the bill shows it as `paymentDueDate`, from the same setting, so the customer sees the date
  that makes the bill overdue once the grace has passed), `DUNNING_GRACE_DAYS` (3: the bill is overdue this long after its due date; it also
  outlasts the collection worker's retries, so a bill still being charged is not chased),
  `DUNNING_REMINDER_DAYS` (`3,10`: days after the bill became overdue; `none` for no reminders),
  `DUNNING_SUSPEND_AFTER_DAYS` (30; `0` never asks for a suspension) and `DUNNING_SUSPEND_MIN_AMOUNT` (cents, 0:
  any amount). `DUNNING_ENABLED` (default `false`) starts the worker and `DUNNING_INTERVAL` (default 1h) is
  its period; an unparsable value stops the service at start. **Off by default**: on a database with old
  unpaid bills, turning it on makes them overdue at once (the schedule counts from the bill date) and asks to
  suspend those past the threshold, so review the backlog first; bills made before collection existed
  (`predatesCollection`) are never chased.
* **The record.** `bill_dunning`, one row per bill (primary key), state `overdue` or `resolved`, `overdue_at`
  (bill date + terms + grace, so reminders count from when it really became overdue, not from when a pass
  noticed), `reminders_sent`, `suspension_requested_at`, `resolved_at`. Audited like the other tables.
  Additive: the previous release ignores it.
* **The worker.** When enabled every replica runs a `DunningWorker`: `Service.DunningPass` works every open case by `DunningPolicy.Plan` (read a page of 200 at a time by bill id, so a backlog is never loaded whole), then records the unpaid bills past `terms + grace` (`NewOverdue`, at most one batch per pass, only bills with a `bill_collections` row: `CreateBills` inserts that row in the bill's own transaction and migration 000011 backfilled the old ones, so no issued bill lacks one; a bill recorded by a pass is first worked by the next). The plan: **resolve**
  an overdue bill that owes nothing any more (paid, credited), **reopen** a resolved one that owes money again
  (a payment Account Payment voided or refunded, section 4a), send the **reminder** that is due and ask for the
  **suspension** that is due. A reminder left due by a long pause is sent once, as the latest number, never
  three at once. Every step is one guarded write (`state = ... AND reminders_sent = n`, `suspension_requested_at
  IS NULL`, the primary key) together with its event in one transaction, so two replicas or two passes change
  and publish a step once. A bill that is paid is `resolved` and nothing more is sent.
* **Events** (transactional outbox, `ex.domain.billing`, contract `docs/interfaces/billing-invoicing.json`):
  `evt.bill.overdue` (also when a resolved bill becomes due again), `evt.bill.reminder` (`reminderNumber`),
  `evt.bill.suspension.requested` (the suspension hook) and `evt.bill.overdue.resolved` (carries
  `suspensionRequested` and `remainingOverdueBills`: the consumer lifts a suspension it made for this bill
  only when it is 0). The payload holds the opaque customer id, amounts and dates, no personal data. The
  routing keys are constants of the publisher adapter (`pkg/rabbitmq` is shared and not touched here).
* **Nothing consumes them yet, on purpose.** No queue is bound: the broker drops an unbound event and the
  record is the table and the bill's `dunning`, so nothing is lost that a consumer could not read from the
  API. The consumers are other services' work and need a queue, its dead-letter chain and gitops topology
  (`RABBITMQ_PASSIVE_DECLARE=true` in the apps): the reminder notification in Customer Engagement and the
  suspension in the service that owns the account status (`real-dunning-event-consumers`). The hook is the
  event, not a call into another service, so Billing does not depend on who suspends.
* **Rejected.** Charging again at each reminder (consent first, and asking a card again and again costs the
  customer); a separate overdue flag per bill in Rating or Account Payment (Billing owns the bill);
  publishing every reminder that a pause skipped; a due date column on `bills` (it would freeze today's
  placeholder terms into every bill before the owner decides them).

## 4d. The periodic bill run: the bill cycle (decision, `gap-025-invoicing-periodic-run`)
TMF678 bills a billing account once per **bill cycle**: a `CustomerBill` covers a `billingPeriod`
(`startDateTime`, `endDateTime`) and the `BillCycle` says when the bill of a period is made (its
billing date). This service bills by calendar month (section 3), so the cycle is the calendar month
and the bill of the month that ended is made from the **cycle day** of the next month on.

* **Enumeration (decision): the service's own records, no new dependency.** An account has charges
  only because an order completed for it, and the service records every completed order's saga
  (`order_sagas`, section 4a), every ended product (`terminated_items`) and every bill. The accounts
  of the cycle are those three sets united (`CycleAccounts`), minus the accounts that already have a
  cycle run for the period. Rejected: (1) a charge-created event from Rating
  (`gap-025-rating-charge-created-event`, never filed as a task): it needs Rating's outbox, a relay,
  an exchange, and a queue consumer gated for the GitOps topology, to tell this service what it
  already learns from the order event; (2) an enumeration endpoint on Rating: a new cross-service
  read with a scope of its own, for the same answer; (3) walking Account Payment's billing accounts:
  a new dependency, and an account with no order has no charge. Limit: an account whose order
  events were never consumed and that has no bill is not found; the on-demand request still bills
  it (the bill then makes the account known).
* **Schedule (decision): monthly, for the previous calendar month, from the cycle day, UTC.**
  `BILL_CYCLE_DAY` is 1 to 28 (every month has it), default **1**: the business value (which day
  customers are billed) is not settled by TMF678, which leaves it to the cycle specification, so it
  is configuration with a documented default and an owner question
  (`gap-025-invoicing-cycle-day-decision`). The financial year end plays no part. The worker
  (`BILL_CYCLE_ENABLED`, default **false**, like collection and dunning: the cycle makes bills that
  tell customers, so an operator turns it on once the day is decided) passes at start and every
  `BILL_CYCLE_INTERVAL` (default 1h): before the cycle day a pass does nothing; from it on it runs
  `RunBill(account, previous month)` for each account without a cycle run. The accounts are read in
  pages of 100 in id order.
* **Safe with several replicas and re-runs.** Every replica runs the worker. `RunBill` is already
  idempotent per account and period, serialised per account by the advisory lock, and a charge is on
  one bill only (unique `bill_lines.charge_id`), so two replicas on the same account make one bill and
  the second finds `alreadyBilled` or the charges billed. `bill_cycle_runs` (migration 000013,
  audited, primary key account and period, inserted `ON CONFLICT DO NOTHING`) records that an
  account's run for a period is done, whatever it found, so a pass asks Rating and Account Payment
  about an account once per period, not every hour. It is not what makes a run idempotent: a lost
  row costs one repeated, empty run.
* **One account failing does not stop the others.** A failed run (Rating or Account Payment down, a
  database error) is logged with the account, counted in the pass's result and left without a
  cycle run, so the next pass (within the interval) tries it again; the pass goes on with the next
  account. Only a failure to list the accounts fails a pass (logged, tried again at the next tick).
* **A run with a charge held for a transient reason is not recorded.** A cycle row means the account
  is done for the period. If the run holds a charge as `orderNotRecorded` or `checkoutPaymentNotFound`
  (the order's completed event or the payment is still to arrive), the run is left without a row
  (counted as `deferred`), so a later pass bills the charge once it is known. Charges held for good
  (`taxRateUnknown`, `malformedCharge`, `productTerminated`) do not keep the account in the cycle.
* **Unchanged rules.** The one-time fee goes on the first bill, held charges stay held, credits are
  applied: it is the same `RunBill`. A bill the cycle makes waits for its collection like any other:
  nothing is charged before the customer's consent (section 4b); a bill made before the consent
  is not charged automatically.
* **Not done: writing the billed state back to Rating (`isBilled`).** The ledger here is the truth
  (section 1) and the cycle reads it; a write-back needs a PATCH on Rating's charge and a scope for
  it. Follow-up `gap-025-rating-is-billed-write-back`.

## 5. API (bearer token, `gap-025-invoicing-api-auth`)
Every path but a GET of the probes (`/healthz`, `/readyz`, `/health`; any other method on them, such as `POST /healthz`, is a 401) needs a valid bearer JWT (`pkg/apiauth`, see
`docs/architecture/API_AUTH.md`); an unknown path is a `401` too. The service does not start without `AUTH_ISSUER_URL` and
`AUTH_AUDIENCE` (checked before the database is opened). The scope is checked before the query string, the id or the body is read.

| Scope | Allows |
| --- | --- |
| `bill:read` | a customer's own bills and credit notes: the token needs the customer claim, and the billing account is the one whose id is that customer id (section 2: one account per customer, `billingAccount.id` is the customer id, as in Rating) |
| `bill:read:any` | the bills and credit notes of every billing account (operators, a calling service) |
| `billrun:create:any` | the bill run and the payment allocation: operators only, no customer variant. A token that also carries the customer claim is refused `403`, so the subject relayed on `evt.bill.issued` is never a customer. A bill run makes bills and publishes `evt.bill.issued`, which tells the customer, and an allocation changes what a bill asks, so grant it to named operators or the scheduler of `gap-025-invoicing-periodic-run`, never to a customer-facing credential |

Ownership: a customer lists its own account's records (the `billingAccount.id` filter may be left out), naming another account is
`403` whether or not it has records, an empty `billingAccount.id=` is `400` (never "everyone"). A bill or credit note by id of another
account answers the same `404` as an unknown id. An operator names the account (the use case refuses a missing one with `400`). A
missing scope (or a customer token without the customer claim) is `403` with `error="insufficient_scope"`. The audit user (the
`audit.logged_actions` rows of a bill run and the `X-User-ID` of its `evt.bill.issued`) is the token's subject, never a header the
caller sent; the termination consumer's writes keep the event's user. Nothing in the stack calls the API today (the BFF and the periodic
run, `gap-025-invoicing-periodic-run`, would use client-credentials tokens).

| Method and path | Answer |
| --- | --- |
| `POST .../customerBillManagement/v4/billRun` | `{billingAccount, period, state, customerBill[], heldCharge[], writtenOff[], @type: "BillRun"}`; 201 when it created bills, 200 otherwise; 400 invalid body, account id (1-128 chars) or period; 502 `chargesUnavailable` or `paymentsUnavailable` |
| `POST .../customerBillManagement/v4/paymentAllocation` | body `{"billingAccount":{"id":"<customer id>"}}`: `{billingAccount, allocated[{payment, bill, amount}], skipped[{paymentId, reason}], @type: "PaymentAllocation"}` (200; `reason` is `billNotFound`, `billOfAnotherAccount` or `currencyMismatch`); 400 invalid body or account id; 502 `paymentsUnavailable` |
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
carried between bills, section 9), `paidAmount` (what later payments paid) and `payment[]` (TMF678 `CustomerBill.payment`: each payment allocated to the
bill, with its `id`, `href` into Account Payment, `kind` `checkout` or `bill`, `orderId` for a checkout one, `allocatedAmount`, `roundingAmount` and
`allocatedAt`; section 4a). `state` is `new`, `partiallyPaid` or `settled`. `collection` (section 4b) says how the charge went: `state`, `attempts`, `amount` (what was asked, once asked), `payment` (reference to the captured payment), `failureReason` and `lastUpdate`.

## 6. Data
`bills` (one per account, period and currency) and `bill_lines` (one per charge), amounts in cents,
`CHECK`s on gross = net + tax and on the rate range, both tables audited by the
audit trigger (migration 000002, the acting user from `pkg/audituser`, as in the other Postgres
services). Every write goes through `TransactionManager.Run` (`WriteTx`; a test scans for a write on
the bare connection). `credit_notes` (migration 000006, audited; section 9), `bills.carried_credit_minor` and `bills.carried_to_bill_id` (migration 000007: the credit balance a bill took over, and the bill that took over this bill's balance; section 9) and, on `bill_lines`, `credit_note_id` (a credit line has no `charge_id`; a
`bill_lines_shape` check ties the line type to its columns and its sign) and `terminated_items.credit_settled_at`. A bill's totals may be
negative and its prepaid amount may exceed its gross (credit lines outweigh the charges): the checks of non-negative totals and of
`prepaid <= gross` moved to the lines, where `prepaid <= gross` still holds for every charge line. `order_sagas` (migration 000008, audited: the checkout saga that paid for an order), `payment_allocations` (migration 000008, audited:
a payment applied to a bill; primary key payment and bill, a unique index on the payment for later payments; section 4a) and `bills.paid_minor`
(what later payments paid; `amountDue` subtracts it). `bill_collections` (migration 000011, audited: one row per bill, the state machine of section 4b, `amount_minor` fixed before each charge (and re-fixed on a retry when the amount due changed and nothing was captured), `claimed_until` the lease; `CHECK`s tie a charged row to its amount and payment and a failed one to its reason). The down file of 000011 is `-- LOSSY:` (it drops `bill_collections`, the record of which bills were charged and how it went; the payments stay in Account Payment and the allocations here): rolling back past 000011 needs a backup first (docs/architecture/MIGRATIONS.md s.4). Migration 000011 is tested from version 10 with bills in place (each gets a `skipped` / `predatesCollection` row). `bill_dunning` (migration 000012, audited: one row per overdue bill, section 4c; the down file is `-- LOSSY:` and both files start with `SET LOCAL lock_timeout = '5s'`). `bill_cycle_runs` (migration 000013, audited: one row per account and period whose cycle run is done, section 4d; the down file is `-- LOSSY:` and both files start with `SET LOCAL lock_timeout = '5s'`). `outbox_events` (migration 000004) is the transactional outbox; it is the one
table without the audit trigger, on purpose (transient relay bookkeeping, the bill it reports is
audited on its own table).

## 7. Operation
Environment: optional `ORDER_MANAGEMENT_URL` (an http(s) URL: with it a bill run backfills the saga of orders completed before they were recorded, section 4a; `ORDER_MANAGEMENT_CLIENT_ID` is then required, with `AUTH_TOKEN_URL` and `AUTH_AUDIENCE`, and `ORDER_MANAGEMENT_CLIENT_SECRET` may be empty with the dev-auth issuer; the application needs the `order:read:any` scope only); `ACCOUNT_PAYMENT_CLIENT_ID` (required; `ACCOUNT_PAYMENT_CLIENT_SECRET` may be empty with the dev-auth issuer) is the credential the collection worker charges bills with (section 4b) and `BILL_COLLECTION_ENABLED` (default `false`: the worker does not start and nothing is charged until it is `true`, section 4b) and `BILL_COLLECTION_INTERVAL` (default 15s) how often each replica looks for bills to charge; `DUNNING_ENABLED` (default `false`) and the `DUNNING_*` schedule of section 4c; `BILL_CYCLE_ENABLED` (default `false`), `BILL_CYCLE_DAY` (1 to 28, default 1) and `BILL_CYCLE_INTERVAL` (default 1h) of the periodic bill run, section 4d; `DB_URL`, `RATING_URL` and `ACCOUNT_PAYMENT_URL` (http(s) URLs; the base URL of Account Payment, section 2), `RABBITMQ_URL`, `AUTH_ISSUER_URL`, `AUTH_AUDIENCE`, `AUTH_TOKEN_URL` and `RATING_CLIENT_ID` (all required; `RATING_CLIENT_SECRET` is empty for the dev-auth issuer, which takes any client id with no secret; for dev-auth runs `AUTH_ISSUER_URL=http://token-issuer:9000/`, refused in Kubernetes or with `APP_ENV=production`; `CUSTOMER_ID_CLAIM_KEY` optional), `HTTP_PORT`
(default 8080), `BILLING_INVOICING_OUTBOX_RETENTION` (default 168h), the `DB_*` pool settings of
`pkg/dbpool`. Compose: service `billing-invoicing`, port
8103 (`BILLING_INVOICING_PORT`), database `tmf_billing_invoicing_db` (`scripts/db-init.sql`).
The consumer needs the queue `q.billing.invoicing` and its three bindings, `evt.order.management.termination.requested`, `evt.order.management.completed` and `evt.payment.refunded` (`scripts/rabbitmq/definitions.json`). Helm chart: `gap-025-invoicing-chart` (the service needs a database, `RATING_URL`, `ACCOUNT_PAYMENT_URL`, `RABBITMQ_URL`, `AUTH_ISSUER_URL`, `AUTH_AUDIENCE`, `AUTH_TOKEN_URL`, `RATING_CLIENT_ID` and `RATING_CLIENT_SECRET`; the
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
    credits to such a bill and the tests exercise it with charges rated by a stand-in Rating). Bill runs are on demand or by the cycle (sections 3 and 4d), so
    the "next bill" is whenever one is run. The payout of a credit balance on request or account closure
    (`real-product-termination-credit-payout`), and telling the customer the balance (Customer Engagement ignores `creditBalance`), are not built.
* **Today no charge is held.** Rating books the first period at the order (it has no billing cycles yet), so a termination, which only
  happens after the sale, finds nothing rated at or after its date: the first-period charge is still invoiced (paid at checkout, amount due 0)
  and the hold is the guard for the periodic charges Rating will book (`gap-025-rating-usage` and recurring cycles). The behaviour is covered by the
  unit, repository and broker-level tests and by a smoke that rates a later charge.
* **Errors.** A payload that is not JSON, or an event without customer or date, with no delete item, or one that names no order item, is
  dead-lettered (`rabbitmq.Permanent`); a database failure is retried.
