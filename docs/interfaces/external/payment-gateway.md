# Payment gateway provider contract

Port: `services/account-payment/internal/core/ports/ports.go:98` (`Gateway`). Mock:
`services/account-payment/internal/adapter/gateway/mock.go:42` (`Mock`).
Status: the mock is a test double, for test and staging only. Production runs a real provider's
adapter; `GATEWAY_PROVIDER` selects the adapter and the service refuses the mock when
`APP_ENV=production` (section 10).

Wherever this document gives a number (a timeout, an availability, a rate) it is a
**recommendation** for the provider agreement, not something the platform enforces or measures
today; the sections say so. What is a hard rule is stated as "must".

## 1. Purpose and caller

The payment gateway is the external system that moves money: it captures an amount from a
customer's payment method and gives it back. It is built, run and owned outside this repository
(a card acquirer, a PSP, or a bank). The port is the platform's only way to it.

The only caller is the Account Payment service (`services/account-payment`). It calls the gateway
in three situations, all through `ports.Gateway`:

* **Capture** (`useCase.capture`, `services/account-payment/internal/usecase/usecase.go:188`),
  reached by two routes with one code path: the TMF676 `POST payment` REST call
  (`CapturePayment`, `services/account-payment/internal/usecase/usecase.go:160`) and the checkout saga's
  `cmd.payment.transaction.authorize` command (`AuthorizeSagaPayment`,
  `services/account-payment/internal/usecase/saga.go:25`), which captures with the saga id as the idempotency key.
  The answer is stored as a payment (`domain.NewPayment`, `services/account-payment/internal/core/domain/domain.go:310`)
  before anything is replied: `done` with the gateway's reference, or `declined` with the reason.
* **Void** (`voidUnderLock`, `services/account-payment/internal/usecase/saga.go:128`): the saga's
  compensation (`cmd.payment.void`, `VoidSagaPayment`, `services/account-payment/internal/usecase/saga.go:111`) gives back
  the capture of a saga that gave up. The call is `Void(reference)` with the reference the
  capture returned (`services/account-payment/internal/usecase/saga.go:161`).
* **Refund** (`refund`, `services/account-payment/internal/usecase/saga.go`, reached by `CancelSagaPayment`): when a
  product order is cancelled (`evt.order.management.cancelled`), the captured payment of the order's saga is given
  back in full. The call is `Refund(RefundRequest)` with the reference the capture returned and a key of its own
  (section 2.3).

The platform asks the gateway only after its own checks: a valid request
(`CaptureRequest.Validate`, `services/account-payment/internal/core/domain/domain.go:230`), an existing, active billing
account, and no stored payment for the key. A free cart (amount zero) never reaches the gateway.
The caller holds a database lock on (account, key) while it asks, so for one key the gateway sees
one call at a time per platform (`WithPaymentLock`, `services/account-payment/internal/core/ports/ports.go:50`).

This is not the checkout saga's RabbitMQ interface (`cmd.payment.*`, `evt.payment.*`): that is the
platform's own contract between order management and Account Payment. `ports.Gateway` is Account
Payment to the external system behind it.

## 2. Operations

Every call takes a `context.Context`. The adapter must honour its cancellation and deadline
(README, "Conventions").

### 2.1 Capture (`Gateway.Capture`, `services/account-payment/internal/core/ports/ports.go:105`)

Captures money for one payment. Idempotent on (account id, idempotency key) (section 3). One call
per distinct key in normal operation; a repeat only after a failed commit or a retry.

Request (`domain.CaptureRequest`, `services/account-payment/internal/core/domain/domain.go:198`), already validated:

| Field | Type | Required | Constraint |
|---|---|---|---|
| AccountID | string | yes | the billing account's UUID; with the key it identifies the capture |
| IdempotencyKey | string | yes | 1-255 visible ASCII characters, no blanks (`maxID`, `services/account-payment/internal/core/domain/domain.go:59`); for a saga payment the saga id |
| PaymentMethodID | string | yes | 1-100 visible ASCII characters (`maxMethodID`, `services/account-payment/internal/core/domain/domain.go:60`); the provider's token for the customer's method, never a card number: `Validate` refuses a value that reads as a card number (12 to 19 digits, dashes allowed, `paymenttoken.LooksLikeCardNumber`, `pkg/paymenttoken/paymenttoken.go`) as invalid |
| Currency | string | yes | ISO 4217 code, three upper-case letters (format checked, not looked up in the list) |
| AmountMinor | int64 | yes | the amount in the minor unit of the currency (cents), greater than 0 and at most 99,999,999,999 (`MaxAmountMinor`, `services/account-payment/internal/core/domain/domain.go:64`) |
| OffSession | bool | no | true for a charge the customer is not present for (a bill collected later, section 2.4); false for a checkout |
| Name, Description | string | no | free text for the provider's statement or audit; limits in `Validate` |

The minor unit is cents, a fixed two decimals: the platform does not model currencies with 0 or 3
decimals. A provider whose currency uses another exponent must be converted by the adapter, or the
platform extended first (section 11).

Response (`domain.GatewayResult`, `services/account-payment/internal/core/domain/domain.go:273`):

| Field | Type | Meaning |
|---|---|---|
| Approved | bool | true when the money was captured, false for a refusal |
| Reference | string | the gateway's own id of the transaction; required when Approved; becomes the payment's `authorizationCode` and the saga's `transactionId`; the only handle for `Void` |
| DeclineReason | string | why a refusal; required when not Approved, empty when Approved; stored and sent to the saga as the decline reason |

A refusal is a **result**, not an error: `Approved: false` with a reason and a nil error. An error
means the gateway could not be asked or did not answer, and **nothing was captured**.

### 2.4 Off-session (merchant-initiated) captures (`CaptureRequest.OffSession`, `real-recurring-bill-collection`)

Each issued customer bill is charged without the customer present: Account Payment calls `Capture` with
`OffSession: true`, the payment method of the customer's latest captured payment, the key `bill-<billId>`
and `BillID` set. The provider must be able to do this, so the contract adds three requirements:

* **The method must be reusable.** `PaymentMethodID` is whatever the checkout stored. A single-use
  token (one that a capture consumes) is not enough: the adapter must either be given a reusable
  customer or payment-method id at checkout, or Account Payment must exchange the checkout token for one
  (a customer id plus a mandate: a card-on-file agreement with the customer's consent, or a SEPA debit
  mandate). Which the provider offers, and the consent text the customer must accept at checkout, is
  decided with the provider (`real-recurring-bill-collection-followups`); the mock accepts any token
  again.
* **Merchant-initiated flag.** The adapter must send the provider's indicator for a charge made on the
  customer's standing agreement (for cards: the stored-credential, merchant-initiated transaction
  marker with the reference of the first transaction), or the issuer will decline it more often.
* **Authentication that cannot happen.** If the issuer insists on authenticating the customer (SCA,
  3-D Secure) the charge is not captured: the adapter answers `Approved: false` with the decline reason
  `AuthenticationRequired` (a result, never an error), and Billing records the collection as failed
  with that reason. Asking the customer to authenticate is the dunning and method-update flow and is
  not built.

The idempotency rules of section 3 are what make a collection safe to repeat: the same bill always
carries the same key and amount, so a repeat after a lost answer must give the first result. `OffSession`
is part of the request fingerprint only when true, so earlier keys are unaffected.

### 2.2 Void (`Gateway.Void`, `services/account-payment/internal/core/ports/ports.go:109`)

Gives back the money of an approved capture, named by its `Reference`. Called by the saga's
compensation only, and only for a payment that is `done`. Idempotent: voiding a reference twice
is not an error and gives back once. An error means the gateway did not answer and the capture may
still stand; the compensation command is retried.

For a card provider this is the **cancellation or reversal of an authorisation that has not
settled**, or a refund when the provider has already settled it. The platform does not know which:
the provider decides, and the adapter maps `Void` to whichever applies. The platform stores the
payment as `voided` either way. A cancelled order does **not** call `Void` for its captured payment:
it calls `Refund` (section 2.3); `Void` stays the saga compensation's operation.

### 2.3 Refund (`Gateway.Refund`, `services/account-payment/internal/core/ports/ports.go`)

Gives money of a settled (or settling) capture back to the customer. Called when a product order is
cancelled, only for a payment that is `done`. Idempotent on its own key (section 3).

Request (`domain.RefundRequest`, `services/account-payment/internal/core/domain/domain.go`):

| Field | Type | Required | Constraint |
|---|---|---|---|
| AccountID | string | yes | the billing account's UUID; with the key it identifies the refund |
| IdempotencyKey | string | yes | the refund's own key, `refund-<payment id>` (`domain.RefundKeyFor`), derived from the payment's id so every repeat of one payment's refund carries the same key; never the capture's key |
| PaymentReference | string | yes | the gateway's reference of the capture (`Reference` of section 2.1) |
| Currency | string | yes | ISO 4217, that of the capture |
| AmountMinor | int64 | yes | greater than 0; the refunds of one capture must not sum to more than the capture |
| Reason | string | yes | a short code for the provider's records: `OrderCancelled` (`domain.RefundReasonOrderCancelled`) |

Response (`domain.RefundResult`):

| Field | Type | Meaning |
|---|---|---|
| Refunded | bool | true when the money is on its way back to the customer, false for a refusal |
| Reference | string | the gateway's own id of the refund; required when Refunded; stored as the payment's `refund_reference` and published in `evt.payment.refunded` |
| DeclineReason | string | why a refusal; required when not Refunded, empty when Refunded |

As for a capture, a refusal is a **result** (`Refunded: false`, a reason, a nil error) and an error
means the gateway could not be asked or did not answer: the refund may or may not have happened, and
asking again with the same key is safe (section 3).

**Decisions (`real-payment-refund-on-cancel`).**

* **Refund versus void on cancel: the platform decides, by what it stored.** The platform captures
  at once (there is no separate authorisation to void; section 2.1 is a capture). A payment that is
  `done` was captured, and by the time an order is cancelled the capture may have settled, so it is
  **refunded** (`Refund`), never voided: a void of a settled capture is a provider's choice (section
  2.2) and the platform would not know whether money moved. A cancel that finds **nothing captured**
  (the cancel overtook the capture, a declined payment, a free cart) calls the gateway not at all:
  the saga's key is recorded as voided in the platform's own table, so a capture that arrives later is
  declined `SagaVoided` and no money is taken for a cancelled order. A payment the saga's own
  compensation already voided (`cmd.payment.void`) is left alone, and so is one already refunded: the
  compensation and the cancel never both give the money back. The caller cannot choose, so a provider
  never sees a `Void` and a `Refund` for one payment.
* **Whole-order, so full refunds (decision).** Order Management's cancel is whole-order
  (`cancelProductOrder` names an order, with no item or amount; `services/order-management/docs/ARCHITECTURE.md`
  s.1.5), so the platform always refunds the payment's full amount. The port still takes an amount and
  the sum rule above is part of the contract (the contract test checks a refund beyond the capture is
  refused), so a later partial cancel (a termination credit, an item cancel) needs no change to the
  port; what it would need is the platform to track the sum refunded per payment (today one
  `refunded` status means all of it). Rejected: refunding partially now (no caller can ask for it)
  and a refund ledger table (nothing to put in it).
* **How it is recorded and published.** The payment moves `done -> refunded` with `refunded_at` and
  `refund_reference` (one conditional UPDATE, so concurrent refunds change it once), after the gateway
  answered. Account Payment then publishes `evt.payment.refunded` (`docs/interfaces/billing.json`) on
  `ex.domain.order`; when nothing was refunded it publishes `evt.payment.voided` (`already_voided` or
  `not_authorized`). Like the saga's replies there is no outbox: the use case is idempotent, so a
  publish that fails is retried and the same answer is produced again.
* **A refusal is for an operator.** A definite refusal (the provider will not refund, for example the
  sum would exceed the capture) cannot be fixed by retrying: it is logged at Error and the event is
  dead-lettered (`q.account.payment.saga.dlq`), the payment stays `done`.

### 2.5 Erase a vaulted payment method (`DeletePaymentMethod`, proposed port method)

Depends on: owner decision 2026-12-28 (question 3 of `real-gdpr-erasure-contract`: an erasure sends
a delete request to every provider by default), `docs/architecture/PERSONAL_DATA.md` sections 3.14,
4.6 and 4.11, and the common rules in [README.md](README.md) "Erasure at the provider". Not in the
port yet: `Gateway` has `Capture`, `Void` and `Refund` only. The method to add is

```go
DeletePaymentMethod(ctx context.Context, req DeleteMethodRequest) (DeleteMethodResult, error)
```

Called by account-payment when it erases a customer's `payment_methods` (the consumer of
`evt.customer.deleted`, `q.account-payment.customer.erasure`), **never inside the erase transaction**:
the transaction writes one provider erasure task per distinct token and erases the token columns
(README rule 1); a worker sends the request afterwards. The tokens of a customer are the
`payment_methods.token` values and the `payments.payment_method_id` values (other than `erased`) that
the erase replaces; a token seen twice is one task.

| Request field | Type | Required | Meaning |
|---|---|---|---|
| `Token` | string, at most 255 characters | yes | the provider's opaque payment method token, the one the platform captured with (section 9) |
| `IdempotencyKey` | string | yes | `erasure-<customerRef>-payment-vault-<n>`, stable across retries; `customerRef` is the erasure HMAC, never the customer id |

| Result | Meaning |
|---|---|
| `Outcome` | `deleted`, `nothing_found` or `retained` (README rule 2) |

What the provider must do: delete the stored method for the token (the card or bank details it
vaults), detach it from any provider-side customer object, and **end every mandate or stored
credential built on it**, so no later off-session capture (section 2.4) can use it. If the token was
single-use and never stored, or is already gone, the answer is `nothing_found`. If the provider is
obliged to keep the method (an open dispute or chargeback, a legal hold) it answers `retained` with
a reason and the date it will delete; the platform then reports `retained` and does not ask again
before that date.

What the provider **keeps** and the platform cannot erase: its transaction records (settled captures,
refunds, disputes, settlement reports) for its own statutory period (card scheme rules, anti-money
laundering and tax record keeping). The length is not decided here: it is the figure to write into the
data processing agreement (the "retention at the provider is X" of the task
`real-gdpr-erasure-external-systems`), and until it is agreed the platform states only that the provider
retains its transaction records. The platform's own `payments` rows keep the gateway `Reference` (an
opaque id that has no card data) as the invoiced payment's record (`PERSONAL_DATA.md` section 4.7).

* **Idempotent.** Deleting a deleted token is `nothing_found`, a success. The same
  `IdempotencyKey` returns the first answer for as long as the provider honours keys (the recommendation
  of section 3, at least 24 hours); after that the repeat is answered by the token being gone.
* **Errors (section 4).** `404` or the provider's "no such payment method": `nothing_found`.
  `409` for a method in use by a pending capture or dispute: transient, retry (or `retained` if the
  provider says it will not delete). `401`/`403`: definite, the task stays pending and an operator fixes
  the credential. `429`, `5xx`, timeout: transient.
* **Timeout and retry.** The call is not on the checkout path and runs outside any database transaction:
  the adapter's deadline is 10 s like the other calls (`GATEWAY_TIMEOUT` is not reused: it is for calls
  inside the payment lock). The task worker retries as in README rule 3, with no ceiling.
* **Completion.** The last task for the customer publishes `evt.privacy.customer.erased` with
  `service: provider.payment-vault` (README rule 5); until then the erasure is pending and the 72 hour
  alert applies.
* **Personal data crossing:** the token only (and the idempotency key). Authorisation: the provider
  credential needs the permission to delete payment methods, nothing more (section 6).
* **Mock:** deletes the token from its in-process set and answers `deleted`, or `nothing_found` for a
  token it never captured with (section 10 lists the mock's tokens).

## 3. Idempotency

The key is the pair (`AccountID`, `IdempotencyKey`). The adapter passes it to the provider as the
provider's idempotency key (for example a header), derived the same way on every call, so the
provider can recognise a repeat across replicas and restarts. The platform repeats a call with the
same pair when the first answer was lost: a failed commit after a capture
(the `Gateway` comment, `services/account-payment/internal/core/ports/ports.go:94-98`, states it), or a redelivered saga command.

* **Same pair, same request:** the provider returns the first answer (approved with the same
  reference, or the same refusal) and captures nothing more. A refusal is also remembered: asking
  again with the key does not try a second time.
* **Same pair, another request** (another amount, currency, method, name or description; the
  platform fingerprints them with `CaptureRequest.Hash`, `services/account-payment/internal/core/domain/domain.go:258`): the
  adapter returns an error that wraps `domain.ErrKeyReused` (section 4). It must not capture and
  must not return the first answer.
* **How long:** the provider must honour a key for at least the longest time a repeat can come.
  The platform's own record answers a repeat first (`GetPaymentByKey`), so the gateway is asked
  again only when that record is missing; a saga command can be redelivered until it reaches the
  dead-letter queue (section 5) and a void can follow a late timeout. **Recommendation:** at least
  24 hours. A repeat after the provider forgot the key is a second capture, so this is the number
  to get in writing.
* **Refund:** the same rules with its own pair (`AccountID`, `refund-<payment id>`): the same request
  returns the first answer (a refusal included) and refunds nothing more; the same key with another
  request (another amount, currency, reference or reason, fingerprinted by `RefundRequest.Hash`) is an
  error wrapping `domain.ErrKeyReused`. The platform repeats a refund with the same key when its first
  answer was lost (the gateway answered, the commit of `refunded` failed) or the cancel event is
  redelivered while the payment is still `done`; once the payment is stored `refunded` the gateway is
  not asked again. Honour the key at least as long as a capture's (below).
* **Void** has no key of its own: the reference is the key.
* **Erasure of a method** (section 2.5) is idempotent by nature (a deleted token answers
  `nothing_found`) and also carries `IdempotencyKey`.
* The key is the saga id for a checkout, so it is unique per order attempt and carries no personal
  data.

## 4. Errors and mapping

The port has two kinds of outcome and no more: a **result** (Approved true or false) and an
**error**. The use case decides what to do from that alone: a result is stored and replied, an
error stores nothing (`services/account-payment/internal/usecase/usecase.go:213`) and is retried
(section 5). `domain.ErrKeyReused` is the one error the platform tells apart, and it is definite.

| Provider outcome | Port result | Class |
|---|---|---|
| captured | `GatewayResult{Approved: true, Reference}` | answer |
| card or method refused: insufficient funds, expired, do-not-honour, stolen, fraud rule, limit exceeded | `GatewayResult{Approved: false, DeclineReason}`, nil error | definite: recorded as `declined`, replied, never retried |
| authentication (SCA/3DS) needed or failed, or required but not provided | `Approved: false`, `DeclineReason: AuthenticationRequired` (section 2.1 and the next section) | definite for this attempt |
| the amount, currency or method id refused as invalid by the provider (4xx for a request the platform believes valid) | an error naming the status and the provider's error code, never the method id or amount | transient for the platform: retried; an operator fixes the cause (a contract or configuration error, not the customer's) |
| idempotency key reused with another request (409 or 422 from the provider) | an error wrapping `domain.ErrKeyReused` | definite: REST 422 `idempotencyKeyReused` (`services/account-payment/internal/adapter/handler/rest_handler.go:402-403`), saga decline `IdempotencyKeyReused` (`services/account-payment/internal/core/domain/saga.go:30`) |
| 401 or 403 (credential rejected or expired) | an error | transient: retried; alerts an operator |
| 429, 5xx, timeout, connection failure, cancelled context | an error (a cancelled context returns the context's error) | transient |
| 2xx with a body that is not an answer (no reference on an approval, unknown status) | an error | transient |
| void of a reference the provider does not know | an error | transient: it may be a lost capture, and an operator must look; the mock does not model it |
| void of a reference already voided | nil | answer |
| refund beyond what the capture took, or of a capture that was voided | `RefundResult{Refunded: false, DeclineReason}`, nil error | definite: logged at Error and dead-lettered for an operator, the payment stays `done`, never retried |
| refund of a reference the provider does not know | an error | transient: retried; an operator must look |
| refund with a key reused for another request (409 or 422) | an error wrapping `domain.ErrKeyReused` | definite for the platform's code: it never changes a refund's request for a payment, so this is a contract violation to alert on |
| 401 or 403, 429, 5xx, timeout, connection failure, cancelled context on a refund | an error | transient, as for a capture |

Decline reasons are the provider's codes, short and free of personal data; they are stored and
sent to the saga and the shop, so the adapter should map a provider's detailed code to a small
stable set. The mock's two (`AmountAboveThreshold`, `PaymentMethodDeclined`,
`services/account-payment/internal/core/domain/saga.go:32`) are examples, not the list. A refusal must never be
turned into an error and an outage never into a refusal: declining a customer for the provider's
outage loses a sale, and approving on a timeout captures nothing.

The error text must not carry the payment method id, the amount or the customer; the use case
wraps it as `payment gateway: ...`.

### SCA and 3-D Secure (asynchronous)

**Today the shop has no SCA step.** It has a hosted-capture slot (the checkout page's payment
step, behind `captureProviders`, which today holds the mock capture only) that hands the page a
provider token, but no challenge screen: the capture does not authenticate the method for the
order. The token travels UI -> BFF -> saga -> `Capture` as an opaque, validated value (section 9),
not as given: a missing or malformed one is refused before the gateway. A customer whose bank
demands 3-D Secure is declined with `AuthenticationRequired` (once a real adapter exists to say
so) and has no way to authenticate: the order is not placed and a retry with a method captured
the same way hits the same demand. Step 1 below is the target design, not what runs; building it
is a gap (section 11).

Strong customer authentication (PSD2) is an interaction with the customer's bank that cannot happen
inside a port call. The contract therefore splits it from the capture:

1. **Before the capture, in the shop (target; not built).** The customer's method is authenticated where the customer
   is: the provider's client-side component runs the challenge and gives the platform a
   `PaymentMethodID` (the saga command's `paymentMethodToken`) that is already authenticated for
   the order, or exempt. The platform never sees the challenge or the card.
2. **The capture is synchronous and final for the attempt.** `Capture` answers approved or declined
   within its timeout. If the provider answers that authentication is still required (a
   `requires_action` state), the adapter must **not** wait for it: it returns
   `Approved: false` with `DeclineReason: AuthenticationRequired`. The saga takes its decline path,
   the order is not placed. Retrying after authentication needs the shop's SCA step (step 1),
   which is not built: it is the target design in section 11.
3. **A provider that completes a capture later** (a pending status, a webhook) is not supported by
   the port: there is no pending result and no inbound endpoint. The adapter must resolve to a
   definite answer inside the timeout, or return an error. Section 11 records the gap.

## 5. Timeouts and retries

* **Per call (recommendation):** the adapter enforces its own deadline of 10 seconds per `Capture`,
  10 seconds per `Void` and 10 seconds per `Refund`, below the 30-second message timeout the saga consumer sets
  (`services/account-payment/cmd/server/main.go:275`), because the same budget has to cover the database
  work and the retries below. A card network can need several seconds; do not set it below 5.
* **Per call (enforced by the platform):** every `Capture`, `Void` and `Refund` runs inside the payment
  lock's database transaction (an advisory lock and a connection held for the duration of the call), so the
  use case bounds each call with a context deadline, `GATEWAY_TIMEOUT` (a Go duration, default 10 s, refused
  at 30 s or more or when not positive; `usecase.WithGatewayTimeout`, `cmd/server/gateway.go`). A call cut
  off by it is the context's `DeadlineExceeded` wrapped as `payment gateway: ...`: nothing is stored, the
  transaction rolls back, and the message or REST client retries with the same key (safe, section 3). An
  adapter must honour the context it is given (section 2).
* **Who retries:** the adapter makes **no** retry of a capture on its own, except a retry of a
  connection failure that happened before the request was sent. The platform retries: a saga
  command that fails is redelivered with backoff (`DefaultMaxRetries` 3 and `DefaultRetryBackoff`
  500 ms, doubling, `pkg/rabbitmq/consumer.go:37`, `pkg/rabbitmq/consumer.go:40`), then dead-lettered
  (`q.account.payment.saga.dlq`, `scripts/rabbitmq/definitions.json`), and each retry repeats the
  capture with the same key, which is safe because of section 3. A REST capture answers 500 and the
  client retries with the same `Idempotency-Key`.
* **At the ceiling:** after the last retry the saga command is dead-lettered and the checkout's
  own timeout compensates with a void. The void is called only for payments the platform stored
  (`services/account-payment/internal/usecase/saga.go:161`), so a capture that timed out at the
  provider and was never stored is **not** voided by the platform. The provider's idempotency
  window and an operator's reconciliation close that gap (section 11).
* A circuit breaker in the adapter is recommended so that a down gateway does not hold every
  checkout for the full deadline; it is not part of the port.

## 6. Authentication and authorization

Authentication is between Account Payment and the gateway, service to service: the provider's API
key, an OAuth 2.0 client-credentials token or mutual TLS, whichever it offers. The credential comes
from configuration and the secret store (`docs/PRODUCTION_SECRETS.md`), is read at start, and
rotating it needs a restart or a reload the adapter documents. It is never logged. The credential
must be limited to capture, void and refund, not to reading or listing
transactions. Separate credentials for test and production, and the production one only in the
production secret store. The mock has no credential.

## 7. Service levels and limits

What the platform wants from the gateway (recommendations for the provider agreement, not measured
here):

* availability of 99.9% for `Capture`: without it no order is paid, and the checkout fails;
* latency of p95 below 3 seconds and p99 below 8 seconds per `Capture`, `Void` below 3 seconds p95;
* throughput of 5 captures per second sustained, 20 per second burst (one capture per placed
  order, one void per abandoned one; peak depends on campaigns);
* payload: a request is a few hundred bytes, an answer under 4 KB;
* a rate limit, if the provider has one, answers 429 with `Retry-After`; the adapter treats it as
  transient and the saga command is redelivered after its backoff.

## 8. Versioning

The contract is version 1. Changes are additive: a new optional response field (a settlement date,
a network code, a finer decline category) or a new optional request field. A provider adds a field
first; the platform ignores fields it does not know. Removing or renaming a field, or changing its
meaning, is a new major version, announced at least 6 months ahead (recommendation), with both
versions served in parallel for the notice period. The provider's API version is part of its
endpoint path or a header the adapter pins in configuration; it is never negotiated per call. A
new decline reason is additive: the platform stores and forwards the code unchanged. `Refund` (section
2.3) was added to version 1 as an additive operation.

## 9. Personal data

A payment method token, an amount, a currency and the free-text name and description cross the
boundary. The token is the provider's own opaque id from its hosted capture, issued to the
customer's browser: it never was card data, but it is sensitive, so no log line carries it whole
(`paymenttoken.Mask` shows its first and last characters, the mock gateway logs it that way) and
the BFF's debug console masks it. The platform sends **no card number, name, address or contact**; the customer's identity
is the provider's own, tied to the token. The description is built by the checkout and must not
carry a name or e-mail (the adapter should send only an order reference). The provider holds the
card data and is the PCI DSS scope; the platform stays out of it. What the platform keeps of the token: the saga holds it in
`saga_instances.payment_method_token` only until the payment command is built (it is cleared then,
on compensation, and by the repository whenever the saga is terminal, and the audit trigger leaves
the column out); the payment command's outbox row carries it too, so the token stays in the PUBLISHED
`cmd.payment.transaction.authorize` row until `POCV_OUTBOX_RETENTION` expires (default 168h; the pocv outbox pruner
deletes PUBLISHED rows older than that; follow-up `real-payment-method-tokenization-followups`); and
account-payment stores it as the payment's `payment_method_id`, which a refund or a void needs, with the
gateway reference and the decline reason. The platform logs no token whole, amount per customer or
reference beside a customer id (README, "Conventions"). **Erasure:** at a customer's erasure the
platform erases every one of these copies and asks the provider to delete the vaulted method behind
the token (section 2.5); the PUBLISHED outbox row that still carries a token expires by the retention
above and the erase scrubs the unpublished ones (`PERSONAL_DATA.md` section 4).

### How the token is captured and carried

The checkout page loads `GET /api/payment/config` (provider and publishable key, from the BFF's
`PAYMENT_CAPTURE_PROVIDER` and `PAYMENT_CAPTURE_PUBLISHABLE_KEY`) and renders that provider's hosted
capture (`services/self-service/ui/src/features/ordering/payment/providers.ts`). The card is typed
into the provider's component, never into the shop's: no card number reaches the page's state, the
BFF or a service. The page gets a token and sends it as `paymentDetails.token`; the BFF checks it
(422 `PAYMENT_METHOD_REQUIRED` or `PAYMENT_METHOD_INVALID`) and sends `paymentMethodToken` in the
checkout command; pocv's handler dead-letters a malformed one, and the saga's PAYMENT step sends
the token as the payment command's `paymentMethodToken`, or fails the step as not attempted with
`PaymentMethodMissing` or `PaymentMethodInvalid` (nothing is captured, the inventory is released).
A free cart needs and sends no token. There is no constant fallback anywhere.

## 10. Test double and contract test

### Adapter selection

`GATEWAY_PROVIDER` names the adapter. Unset or `mock` it is the in-process mock, the only adapter
there is; any other value stops the start (`services/account-payment/cmd/server/gateway.go:25`). With
`APP_ENV=production` (or `prod`) the mock is refused too, unless `GATEWAY_ALLOW_MOCK=true` says it
is meant (a pilot that moves no real money), and then a warning is logged at every start. The BFF
has the same refusal for the hosted capture: `PAYMENT_CAPTURE_PROVIDER` unset or `mock` is the mock
capture (test tokens), refused under `APP_ENV=production` (or `prod`) unless
`PAYMENT_CAPTURE_ALLOW_MOCK=true`, and a real provider needs `PAYMENT_CAPTURE_PUBLISHABLE_KEY`
(`services/self-service/bff/internal/config/payment.go`). Name the same provider on both sides: a
token is only good at the provider that issued it. The
choice is made before the database or the broker is opened
(`services/account-payment/cmd/server/main.go:130`). A real adapter is one more case in `newGateway` and one
more constructor; `docker-compose.yml` forwards `APP_ENV`, `GATEWAY_PROVIDER` and
`GATEWAY_ALLOW_MOCK` to the service, and so does the Helm chart (`releases/charts/account-payment`:
values `env.appEnv`, `env.gatewayProvider`, `env.gatewayAllowMock`, each empty by default and then
not set in the pod). A cluster deployment gets the production refusal by setting `env.appEnv` to
`production`; the tmf-gitops values that do so are on hold.

### The mock

The mock (`services/account-payment/internal/adapter/gateway/mock.go:42`) is deterministic, in-process and
has no network. It approves amounts up to 1000.00 (`DeclineAboveMinor`,
`services/account-payment/internal/adapter/gateway/mock.go:22`) and declines above with `AmountAboveThreshold`; it
always declines the method `pm-declined` (`DecliningMethod`, `services/account-payment/internal/adapter/gateway/mock.go:25`)
with `PaymentMethodDeclined`, so a decline can be provoked with a small amount. The reference is
`mock-` plus 16 hex characters of a hash of the account and key. It honours the idempotency key in
memory (a repeat gets the remembered answer, another request is `ErrKeyMismatch`,
`services/account-payment/internal/adapter/gateway/mock.go:31`), remembers a voided reference, and fails with the
context's error once the context is done. Its `Refund` honours the refund's own key the same way
(`mock-refund-` plus 16 hex characters of a hash of the account and key), refuses with
`RefundExceedsCapture` a refund that would take the refunds of a capture above it and with
`CaptureVoided` a refund of a voided capture (both results), and returns an error for a reference it
never captured; it supports partial refunds, so the sum rule is exercised.

The mock stands in for the provider at the port, so the platform's own tests (the saga, the REST
API, the compose smoke) run without a provider. It does not model what makes a real provider hard
(section 11).

### Contract test

`services/account-payment/internal/core/ports/gatewaycontract/contract.go:33` (`Check`, and `Run` for a
`*testing.T`) is the test every adapter must pass. It is given the adapter and a `Fixture`
(`services/account-payment/internal/core/ports/gatewaycontract/contract.go:22`) of two requests the provider is known to answer:
one it approves and one it declines, and a third approvable request for the refund checks, each with a key it has not seen. It checks that:

1. an approvable request is approved with a non-empty reference and no decline reason;
2. the same key with the same request gives the first answer again;
3. the same key with another request is an error that wraps `domain.ErrKeyReused`;
4. a declinable request is an answer, not an error: not approved, with a reason, and a repeat
   gives the same answer;
5. voiding the approved reference twice is not an error;
6. `Capture`, `Void` and `Refund` fail with the context's error once the context is cancelled;
7. a captured payment is refunded in full with a non-empty refund reference and no decline reason;
8. the same refund key with the same request gives the first answer again;
9. the same refund key with another request is an error that wraps `domain.ErrKeyReused`;
10. a further refund that takes the refunds above the capture is an answer, not an error: not refunded,
    with a reason.

11. a request with `OffSession` set (the fixture's `OffSession` request, which the provider must approve) is
    approved with a reference like any capture, and a repeat gives the same answer; an adapter that cannot take an
    off-session charge fails here (section 2.4).

The mock passes it (`services/account-payment/internal/adapter/gateway/mock_test.go`). A real
adapter's tests call `gatewaycontract.Run` with the provider's sandbox and a fixture of test
credentials and test payment methods the sandbox approves and declines (each run needs fresh
keys); staging runs the same test against the sandbox. The test does not cover timeouts, retries,
authentication, SCA or rate limits (section 11); the adapter's own tests do.

### The mock-billing binary

`services/pocv/cmd/mock-billing` is **not** an implementation of this port and is not selected by
`GATEWAY_PROVIDER`. It is a second test double one level up: a RabbitMQ-only stand-in for the whole
saga payment provider (commands in, events out, keyed by saga id, `declineThreshold` 1000 in
`services/pocv/cmd/mock-billing/main.go:24`) that replaces Account Payment's saga consumer, and with it the gateway,
for those commands (`SAGA_PAYMENT_CONSUMER=false`, the compose profile `mock-billing`). The
cluster still runs it, because the chart keeps `sagaPayment.enabled=false` until the topology is
in gitops (`gap-025-account-payment-saga-cluster-enable`). Two consequences: this contract and the
production refusal protect only a deployment where Account Payment answers the saga, and while the
cluster runs mock-billing, the cluster's payments are as unreal as the mock gateway's. When that
task retires mock-billing in the cluster, payments go through `ports.Gateway` and the refusal
applies.

## 11. Not implemented by the current mock

* **`DeletePaymentMethod` (section 2.5):** not in the port, the mock or any adapter, and the provider
  erasure task table, worker and the `provider.payment-vault` confirmation do not exist. Until they do,
  an erased customer's vaulted method stays at the provider.
* **Payment method capture (hosted fields):** the checkout page has the slot and the mock capture
  (test tokens, `tok_mock_*`, and `pm-declined` for the declining card) and the token is carried and
  validated end to end, but there is no capture for a real provider (`captureProviders` holds
  `mock` only), and the mock capture says "Test mode" on the page. Writing a provider's capture
  is the work that follows an agreed provider. The mock capture's tokens are shaped like a
  provider's, so the mock gateway and the e2e tests accept them.
* **A quote handed over to the saga carries no payment method** (the quote flow has no capture): a
  quote with something to pay now fails at the PAYMENT step with `PaymentMethodMissing`.
* **No external gateway:** there is no adapter that calls a provider. `GATEWAY_PROVIDER` accepts
  only `mock`. Writing the adapter is the work that follows an agreed provider API.
* **Off-session captures (section 2.4):** the mock takes any token again and never answers
  `AuthenticationRequired`; the consent of the customer to later charges is recorded and enforced by Account Payment before
  any off-session capture (`real-bill-collection-consent`: no consent for the method on file that predates the bill, no capture; the checkout that
  asks for it is `real-bill-collection-consent-checkout`), but there is still no provider mandate and no exchange of the single-use token for a
  reusable one. A real adapter needs both before bills are charged for real.
* **Partial refunds** (section 2.3): the port and the mock support them, but no caller asks for one
  (a cancel is whole-order) and the platform does not track the sum refunded per payment.
* **SCA/3DS (section 4):** the shop has no SCA step: a customer whose bank demands 3DS is declined
  and cannot authenticate. The mock never answers `AuthenticationRequired`, and there is no
  pending result or webhook endpoint for a provider that completes a capture later.
* **Retries and circuit breaker (section 5):** none. The per-call deadline is enforced by the platform
  (`GATEWAY_TIMEOUT`), but the mock does not wait, fail or hang, so the deadline is only exercised by
  the use case's tests with a gateway that never answers.
* **A capture that timed out and was never stored** is not voided by the platform (section 5);
  reconciliation against the provider's settlement report does not exist.
* **Authentication and rate-limit handling (sections 6 and 7):** none.
* **Provider error mapping (section 4):** the mock returns no 4xx, 5xx or auth errors; only
  `ErrKeyMismatch`. A void of an unknown reference succeeds in the mock.
* **Idempotency across replicas and restarts (section 3):** the mock's memory is per process and
  never pruned; a real provider's is durable and has a window.
* **Currencies with other than two decimals** are not modelled (section 2.1); the mock treats every
  currency alike.
* **Decline reasons:** only two exist; a real provider has dozens, to be mapped to a stable set.
* **Settlement and chargebacks:** the mock has none; a void is a void.
* **The mock ships in the service image:** it is compiled into the production binary and only the
  start-up refusal (section 10) keeps it out of production. Limiting mock images to test and
  staging is `gap-028-mock-images-ci`.
* **tmf-gitops does not set `env.appEnv`, `env.gatewayProvider` or `env.gatewayAllowMock` yet:**
  the chart forwards them, but the gitops values leave them empty, so a cluster deployment runs the
  mock with no refusal until gitops sets `env.appEnv` (tmf-gitops is on hold).
