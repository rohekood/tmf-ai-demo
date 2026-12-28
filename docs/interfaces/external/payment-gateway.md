# Payment gateway provider contract

Port: `services/account-payment/internal/core/ports/ports.go:73` (`Gateway`). Mock:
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
in two situations, both through `ports.Gateway`:

* **Capture** (`useCase.capture`, `services/account-payment/internal/usecase/usecase.go:160`),
  reached by two routes with one code path: the TMF676 `POST payment` REST call
  (`CapturePayment`, `services/account-payment/internal/usecase/usecase.go:132`) and the checkout saga's
  `cmd.payment.transaction.authorize` command (`AuthorizeSagaPayment`,
  `services/account-payment/internal/usecase/saga.go:25`), which captures with the saga id as the idempotency key.
  The answer is stored as a payment (`domain.NewPayment`, `services/account-payment/internal/core/domain/domain.go:276`)
  before anything is replied: `done` with the gateway's reference, or `declined` with the reason.
* **Void** (`voidUnderLock`, `services/account-payment/internal/usecase/saga.go:128`): the saga's
  compensation (`cmd.payment.void`, `VoidSagaPayment`, `services/account-payment/internal/usecase/saga.go:111`) gives back
  the capture of a saga that gave up. The call is `Void(reference)` with the reference the
  capture returned (`services/account-payment/internal/usecase/saga.go:140`).

The platform asks the gateway only after its own checks: a valid request
(`CaptureRequest.Validate`, `services/account-payment/internal/core/domain/domain.go:214`), an existing, active billing
account, and no stored payment for the key. A free cart (amount zero) never reaches the gateway.
The caller holds a database lock on (account, key) while it asks, so for one key the gateway sees
one call at a time per platform (`WithPaymentLock`, `services/account-payment/internal/core/ports/ports.go:41`).

This is not the checkout saga's RabbitMQ interface (`cmd.payment.*`, `evt.payment.*`): that is the
platform's own contract between order management and Account Payment. `ports.Gateway` is Account
Payment to the external system behind it.

## 2. Operations

Every call takes a `context.Context`. The adapter must honour its cancellation and deadline
(README, "Conventions").

### 2.1 Capture (`Gateway.Capture`, `services/account-payment/internal/core/ports/ports.go:80`)

Captures money for one payment. Idempotent on (account id, idempotency key) (section 3). One call
per distinct key in normal operation; a repeat only after a failed commit or a retry.

Request (`domain.CaptureRequest`, `services/account-payment/internal/core/domain/domain.go:191`), already validated:

| Field | Type | Required | Constraint |
|---|---|---|---|
| AccountID | string | yes | the billing account's UUID; with the key it identifies the capture |
| IdempotencyKey | string | yes | 1-255 visible ASCII characters, no blanks (`maxID`, `services/account-payment/internal/core/domain/domain.go:56`); for a saga payment the saga id |
| PaymentMethodID | string | yes | 1-100 visible ASCII characters (`maxMethodID`, `services/account-payment/internal/core/domain/domain.go:57`); the provider's token for the customer's method, never a card number: `Validate` refuses a value that reads as a card number (12 to 19 digits, dashes allowed, `paymenttoken.LooksLikeCardNumber`, `pkg/paymenttoken/paymenttoken.go`) as invalid |
| Currency | string | yes | ISO 4217 code, three upper-case letters (format checked, not looked up in the list) |
| AmountMinor | int64 | yes | the amount in the minor unit of the currency (cents), greater than 0 and at most 99,999,999,999 (`MaxAmountMinor`, `services/account-payment/internal/core/domain/domain.go:61`) |
| Name, Description | string | no | free text for the provider's statement or audit; limits in `Validate` |

The minor unit is cents, a fixed two decimals: the platform does not model currencies with 0 or 3
decimals. A provider whose currency uses another exponent must be converted by the adapter, or the
platform extended first (section 11).

Response (`domain.GatewayResult`, `services/account-payment/internal/core/domain/domain.go:245`):

| Field | Type | Meaning |
|---|---|---|
| Approved | bool | true when the money was captured, false for a refusal |
| Reference | string | the gateway's own id of the transaction; required when Approved; becomes the payment's `authorizationCode` and the saga's `transactionId`; the only handle for `Void` |
| DeclineReason | string | why a refusal; required when not Approved, empty when Approved; stored and sent to the saga as the decline reason |

A refusal is a **result**, not an error: `Approved: false` with a reason and a nil error. An error
means the gateway could not be asked or did not answer, and **nothing was captured**.

### 2.2 Void (`Gateway.Void`, `services/account-payment/internal/core/ports/ports.go:84`)

Gives back the money of an approved capture, named by its `Reference`. Called by the saga's
compensation only, and only for a payment that is `done`. Idempotent: voiding a reference twice
is not an error and gives back once. An error means the gateway did not answer and the capture may
still stand; the compensation command is retried.

For a card provider this is the **cancellation or reversal of an authorisation that has not
settled**, or a refund when the provider has already settled it. The platform does not know which:
the provider decides, and the adapter maps `Void` to whichever applies. The platform stores the
payment as `voided` either way.

### 2.3 Refund: not on the port

The port has **no refund**, on purpose, and this contract records it as a gap. Nothing in the
platform asks for one today. The use case is the board task `real-payment-refund-on-cancel` (refund
of a captured payment when an order is cancelled); the method is added with that task. The saga's compensation is a void (`cmd.payment.void`), there is no
TMF676 refund endpoint, and no credit-note flow reaches Account Payment. A port method with no
caller would be code no use case reaches, so the method is added with the use case that needs it
(a customer-service refund or a post-settlement cancellation), together with the mock and a case in
`gatewaycontract`. Until then a refund of settled money is done in the provider's own back office.

So that a provider can plan, this is the shape a refund will have (a proposal, not a promise):
`Refund(ctx, RefundRequest{PaymentReference, IdempotencyKey, AmountMinor, Currency, Reason})
(RefundResult{Reference, Refunded, DeclineReason}, error)`; it must be idempotent on its own key,
may be partial (the sum of refunds must not exceed the capture, the provider refuses beyond it with
a definite decline), and uses the same error classes as section 4.

Open questions that `real-payment-refund-on-cancel` must answer before the shape is final:

* **Refund versus void on cancel:** section 2.2 lets the provider decide whether a void of a settled
  capture is a refund. Does a cancelled order call `Void` or `Refund`, and who decides (the platform
  by the payment's state, or the provider)?
* **Partial refunds:** whether they are needed (a part of an order cancelled), and how the sum of
  refunds is tracked against the capture.
* **How a refund is recorded and published:** the payment's state and history (a refund row or a new
  status), and the event or response that tells the order and the customer.

## 3. Idempotency

The key is the pair (`AccountID`, `IdempotencyKey`). The adapter passes it to the provider as the
provider's idempotency key (for example a header), derived the same way on every call, so the
provider can recognise a repeat across replicas and restarts. The platform repeats a call with the
same pair when the first answer was lost: a failed commit after a capture
(the `Gateway` comment, `services/account-payment/internal/core/ports/ports.go:76-79`, states it), or a redelivered saga command.

* **Same pair, same request:** the provider returns the first answer (approved with the same
  reference, or the same refusal) and captures nothing more. A refusal is also remembered: asking
  again with the key does not try a second time.
* **Same pair, another request** (another amount, currency, method, name or description; the
  platform fingerprints them with `CaptureRequest.Hash`, `services/account-payment/internal/core/domain/domain.go:237`): the
  adapter returns an error that wraps `domain.ErrKeyReused` (section 4). It must not capture and
  must not return the first answer.
* **How long:** the provider must honour a key for at least the longest time a repeat can come.
  The platform's own record answers a repeat first (`GetPaymentByKey`), so the gateway is asked
  again only when that record is missing; a saga command can be redelivered until it reaches the
  dead-letter queue (section 5) and a void can follow a late timeout. **Recommendation:** at least
  24 hours. A repeat after the provider forgot the key is a second capture, so this is the number
  to get in writing.
* **Void** has no key of its own: the reference is the key.
* The key is the saga id for a checkout, so it is unique per order attempt and carries no personal
  data.

## 4. Errors and mapping

The port has two kinds of outcome and no more: a **result** (Approved true or false) and an
**error**. The use case decides what to do from that alone: a result is stored and replied, an
error stores nothing (`services/account-payment/internal/usecase/usecase.go:179`) and is retried
(section 5). `domain.ErrKeyReused` is the one error the platform tells apart, and it is definite.

| Provider outcome | Port result | Class |
|---|---|---|
| captured | `GatewayResult{Approved: true, Reference}` | answer |
| card or method refused: insufficient funds, expired, do-not-honour, stolen, fraud rule, limit exceeded | `GatewayResult{Approved: false, DeclineReason}`, nil error | definite: recorded as `declined`, replied, never retried |
| authentication (SCA/3DS) needed or failed, or required but not provided | `Approved: false`, `DeclineReason: AuthenticationRequired` (section 2.1 and the next section) | definite for this attempt |
| the amount, currency or method id refused as invalid by the provider (4xx for a request the platform believes valid) | an error naming the status and the provider's error code, never the method id or amount | transient for the platform: retried; an operator fixes the cause (a contract or configuration error, not the customer's) |
| idempotency key reused with another request (409 or 422 from the provider) | an error wrapping `domain.ErrKeyReused` | definite: REST 422 `idempotencyKeyReused` (`services/account-payment/internal/adapter/handler/rest_handler.go:326`), saga decline `IdempotencyKeyReused` (`services/account-payment/internal/core/domain/saga.go:30`) |
| 401 or 403 (credential rejected or expired) | an error | transient: retried; alerts an operator |
| 429, 5xx, timeout, connection failure, cancelled context | an error (a cancelled context returns the context's error) | transient |
| 2xx with a body that is not an answer (no reference on an approval, unknown status) | an error | transient |
| void of a reference the provider does not know | an error | transient: it may be a lost capture, and an operator must look; the mock does not model it |
| void of a reference already voided | nil | answer |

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

* **Per call (recommendation):** the adapter enforces its own deadline of 10 seconds per `Capture`
  and 10 seconds per `Void`, below the 30-second message timeout the saga consumer sets
  (`services/account-payment/cmd/server/main.go:170`), because the same budget has to cover the database
  work and the retries below. A card network can need several seconds; do not set it below 5.
* **Who retries:** the adapter makes **no** retry of a capture on its own, except a retry of a
  connection failure that happened before the request was sent. The platform retries: a saga
  command that fails is redelivered with backoff (`DefaultMaxRetries` 3 and `DefaultRetryBackoff`
  500 ms, doubling, `pkg/rabbitmq/consumer.go:37`, `pkg/rabbitmq/consumer.go:40`), then dead-lettered
  (`q.account.payment.saga.dlq`, `scripts/rabbitmq/definitions.json`), and each retry repeats the
  capture with the same key, which is safe because of section 3. A REST capture answers 500 and the
  client retries with the same `Idempotency-Key`.
* **At the ceiling:** after the last retry the saga command is dead-lettered and the checkout's
  own timeout compensates with a void. The void is called only for payments the platform stored
  (`services/account-payment/internal/usecase/saga.go:140`), so a capture that timed out at the
  provider and was never stored is **not** voided by the platform. The provider's idempotency
  window and an operator's reconciliation close that gap (section 11).
* A circuit breaker in the adapter is recommended so that a down gateway does not hold every
  checkout for the full deadline; it is not part of the port.

## 6. Authentication and authorization

Authentication is between Account Payment and the gateway, service to service: the provider's API
key, an OAuth 2.0 client-credentials token or mutual TLS, whichever it offers. The credential comes
from configuration and the secret store (`docs/PRODUCTION_SECRETS.md`), is read at start, and
rotating it needs a restart or a reload the adapter documents. It is never logged. The credential
must be limited to capture and void (and refund when it exists), not to reading or listing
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
new decline reason is additive: the platform stores and forwards the code unchanged. A refund
(section 2.3) is an additive operation.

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
reference beside a customer id (README, "Conventions").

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
there is; any other value stops the start (`services/account-payment/cmd/server/gateway.go:23`). With
`APP_ENV=production` (or `prod`) the mock is refused too, unless `GATEWAY_ALLOW_MOCK=true` says it
is meant (a pilot that moves no real money), and then a warning is logged at every start. The BFF
has the same refusal for the hosted capture: `PAYMENT_CAPTURE_PROVIDER` unset or `mock` is the mock
capture (test tokens), refused under `APP_ENV=production` (or `prod`) unless
`PAYMENT_CAPTURE_ALLOW_MOCK=true`, and a real provider needs `PAYMENT_CAPTURE_PUBLISHABLE_KEY`
(`services/self-service/bff/internal/config/payment.go`). Name the same provider on both sides: a
token is only good at the provider that issued it. The
choice is made before the database or the broker is opened
(`services/account-payment/cmd/server/main.go:86`). A real adapter is one more case in `newGateway` and one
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
context's error once the context is done.

The mock stands in for the provider at the port, so the platform's own tests (the saga, the REST
API, the compose smoke) run without a provider. It does not model what makes a real provider hard
(section 11).

### Contract test

`services/account-payment/internal/core/ports/gatewaycontract/contract.go:30` (`Check`, and `Run` for a
`*testing.T`) is the test every adapter must pass. It is given the adapter and a `Fixture`
(`services/account-payment/internal/core/ports/gatewaycontract/contract.go:22`) of two requests the provider is known to answer:
one it approves and one it declines, each with a key it has not seen. It checks that:

1. an approvable request is approved with a non-empty reference and no decline reason;
2. the same key with the same request gives the first answer again;
3. the same key with another request is an error that wraps `domain.ErrKeyReused`;
4. a declinable request is an answer, not an error: not approved, with a reason, and a repeat
   gives the same answer;
5. voiding the approved reference twice is not an error;
6. `Capture` and `Void` fail with the context's error once the context is cancelled.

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
* **Refund** (section 2.3): not on the port, the mock or the contract test.
* **SCA/3DS (section 4):** the shop has no SCA step: a customer whose bank demands 3DS is declined
  and cannot authenticate. The mock never answers `AuthenticationRequired`, and there is no
  pending result or webhook endpoint for a provider that completes a capture later.
* **Timeouts, retries, circuit breaker (section 5):** none. The mock does not wait, fail or hang.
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
